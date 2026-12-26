/*
 * QuackFS low-level libfuse3 shim.
 *
 * - All libfuse3 callbacks stay in C. Data/control callbacks that need domain work enqueue a
 *   descriptor into a fixed slot ring and return immediately (deferred reply).
 * - Blood workers drain slots via qfs_recv and reply through qfs_reply_* helpers.
 * - Fixed receiver threads read/process /dev/fuse without blocking on workers; a per-slot
 *   interrupt latch carries FUSE_INTERRUPT without touching the data ring.
 * - C owns inode/name/Directory-handle state and all request buffers for their full lifetime.
 */
#define _GNU_SOURCE
#define FUSE_USE_VERSION 31
#include <fuse_lowlevel.h>

#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#define QFS_NAME_MAX 256u
#define QFS_MAX_SLOTS 64u
#define QFS_MAX_INODES 1024u
#define QFS_MAX_DIR_HANDLES 16u
#define QFS_MAX_DIR_ENTRIES 1024u
#define QFS_MAX_WRITE (1u << 20)
#define QFS_MAX_READERS 8u
#define QFS_ROOT_INO 1u

enum {
    QFS_OP_LOOKUP = 1,
    QFS_OP_GETATTR = 2,
    QFS_OP_SETATTR = 3,
    QFS_OP_READDIR = 4,
    QFS_OP_CREATE = 5,
    QFS_OP_UNLINK = 6,
    QFS_OP_OPEN = 7,
    QFS_OP_READ = 8,
    QFS_OP_WRITE = 9,
    QFS_OP_FSYNC = 10,
};

enum {
    QFS_SLOT_FREE = 0,
    QFS_SLOT_SETUP = 1,
    QFS_SLOT_ENQUEUED = 2,
    QFS_SLOT_DISPATCHED = 3,
    QFS_SLOT_REPLYING = 4,
};

/* Mirrors @repr(C) Desc in bindings.blood. Field order is the ABI. */
typedef struct {
    uint64_t id;
    uint64_t op;
    uint64_t ino;
    uint64_t dir_fh;
    uint64_t flags;
    uint64_t offset;
    uint64_t size;
    uint64_t mode;
    uint64_t name_len;
    uint8_t name[QFS_NAME_MAX];
} qfs_desc;

_Static_assert(offsetof(qfs_desc, id) == 0, "qfs_desc.id offset");
_Static_assert(offsetof(qfs_desc, op) == 8, "qfs_desc.op offset");
_Static_assert(offsetof(qfs_desc, ino) == 16, "qfs_desc.ino offset");
_Static_assert(offsetof(qfs_desc, dir_fh) == 24, "qfs_desc.dir_fh offset");
_Static_assert(offsetof(qfs_desc, flags) == 32, "qfs_desc.flags offset");
_Static_assert(offsetof(qfs_desc, offset) == 40, "qfs_desc.offset offset");
_Static_assert(offsetof(qfs_desc, size) == 48, "qfs_desc.size offset");
_Static_assert(offsetof(qfs_desc, mode) == 56, "qfs_desc.mode offset");
_Static_assert(offsetof(qfs_desc, name_len) == 64, "qfs_desc.name_len offset");
_Static_assert(offsetof(qfs_desc, name) == 72, "qfs_desc.name offset");
_Static_assert(sizeof(qfs_desc) == 328, "qfs_desc size");

typedef struct {
    int used;
    uint64_t ino;
    uint64_t nlookup;
    size_t len;
    char name[QFS_NAME_MAX];
} qfs_inode;

typedef struct {
    int used;
    int cache_valid;
    size_t count;
    char names[QFS_MAX_DIR_ENTRIES][QFS_NAME_MAX];
} qfs_dir_handle;

typedef struct {
    int state;
    _Atomic uint64_t intr_word; /* (generation << 1) | interrupted */
    fuse_req_t req;
    uint64_t op;
    uint64_t ino;
    uint64_t dir_fh;
    uint64_t flags;
    uint64_t offset;
    uint64_t size;
    uint64_t mode;
    size_t name_len;
    char name[QFS_NAME_MAX];
    uint8_t *write_data;
    size_t write_len;
    struct fuse_file_info fi;
    int has_fi;
} qfs_slot;

typedef struct {
    int capacity;
    int readers;
    qfs_slot slots[QFS_MAX_SLOTS];
    qfs_inode inodes[QFS_MAX_INODES];
    uint64_t next_ino;
    qfs_dir_handle dirs[QFS_MAX_DIR_HANDLES];

    pthread_mutex_t lock;
    pthread_cond_t work;
    int stop;
    int accepting;

    uint64_t next_generation;
    _Atomic uint64_t enqueued;
    uint64_t inflight;
    uint64_t max_inflight;
    uint64_t completed;
    uint64_t double_reply;
    _Atomic uint64_t interrupts;
    _Atomic uint64_t rejected;

    struct fuse_session *se;
    pthread_t coord_tid;
    pthread_t readers_tid[QFS_MAX_READERS];
    int reader_count;
    int coord_started;
    int started_ok;

    sigset_t saved_mask;
    struct sigaction saved_usr1;
} qfs_ctx;

static qfs_ctx *g_ctx = NULL;

static void *qfs_coord_thread(void *arg);
static void *qfs_reader_thread(void *arg);
static void qfs_usr1_noop(int sig) { (void)sig; }

static void qfs_log(const char *msg) {
    fprintf(stderr, "quackfs: %s\n", msg);
    fflush(stderr);
}

static int qfs_should_stop(qfs_ctx *ctx) {
    pthread_mutex_lock(&ctx->lock);
    int v = ctx->stop;
    pthread_mutex_unlock(&ctx->lock);
    return v;
}

static void qfs_set_stop(qfs_ctx *ctx) {
    pthread_mutex_lock(&ctx->lock);
    if (!ctx->stop) {
        ctx->stop = 1;
        ctx->accepting = 0;
    }
    pthread_cond_broadcast(&ctx->work);
    pthread_mutex_unlock(&ctx->lock);
}

/* ---- inode table ---- */

/* Returns 0 on exhaustion. */
static uint64_t inode_intern_locked(qfs_ctx *ctx, const char *name, size_t len, int *found_existing) {
    *found_existing = 0;
    if (len == 0 || len >= QFS_NAME_MAX) {
        return 0;
    }
    for (size_t i = 0; i < QFS_MAX_INODES; i++) {
        qfs_inode *e = &ctx->inodes[i];
        if (e->used && e->len == len && memcmp(e->name, name, len) == 0) {
            *found_existing = 1;
            return e->ino;
        }
    }
    for (int pass = 0; pass < 2; pass++) {
        for (size_t i = 0; i < QFS_MAX_INODES; i++) {
            qfs_inode *e = &ctx->inodes[i];
            if (!e->used) {
                if (ctx->next_ino == 0 || ctx->next_ino == UINT64_MAX) {
                    return 0;
                }
                e->used = 1;
                e->ino = ctx->next_ino++;
                e->nlookup = 0;
                e->len = len;
                memcpy(e->name, name, len);
                e->name[len] = '\0';
                return e->ino;
            }
        }
        if (pass == 0) {
            /* Drop readdir-only placeholders that the kernel never looked up. */
            for (size_t i = 0; i < QFS_MAX_INODES; i++) {
                qfs_inode *e = &ctx->inodes[i];
                if (e->used && e->nlookup == 0) {
                    e->used = 0;
                    e->len = 0;
                    e->name[0] = '\0';
                }
            }
        }
    }
    return 0;
}

static uint64_t inode_add_lookup(qfs_ctx *ctx, const char *name, size_t len) {
    pthread_mutex_lock(&ctx->lock);
    int found = 0;
    uint64_t ino = inode_intern_locked(ctx, name, len, &found);
    if (ino != 0) {
        for (size_t i = 0; i < QFS_MAX_INODES; i++) {
            if (ctx->inodes[i].used && ctx->inodes[i].ino == ino) {
                ctx->inodes[i].nlookup++;
                break;
            }
        }
    }
    pthread_mutex_unlock(&ctx->lock);
    return ino;
}

static void inode_forget_one_locked(qfs_ctx *ctx, uint64_t ino, uint64_t nlookup) {
    if (ino <= QFS_ROOT_INO) {
        return;
    }
    for (size_t i = 0; i < QFS_MAX_INODES; i++) {
        qfs_inode *e = &ctx->inodes[i];
        if (!e->used || e->ino != ino) {
            continue;
        }
        if (nlookup >= e->nlookup) {
            e->used = 0;
            e->len = 0;
            e->nlookup = 0;
            e->name[0] = '\0';
        } else {
            e->nlookup -= nlookup;
        }
        return;
    }
}

static int inode_name_copy(qfs_ctx *ctx, uint64_t ino, char out[QFS_NAME_MAX], size_t *out_len) {
    if (ino == QFS_ROOT_INO) {
        out[0] = '\0';
        *out_len = 0;
        return 1;
    }
    pthread_mutex_lock(&ctx->lock);
    for (size_t i = 0; i < QFS_MAX_INODES; i++) {
        qfs_inode *e = &ctx->inodes[i];
        if (e->used && e->ino == ino) {
            if (e->len >= QFS_NAME_MAX) {
                pthread_mutex_unlock(&ctx->lock);
                return 0;
            }
            memcpy(out, e->name, e->len);
            out[e->len] = '\0';
            *out_len = e->len;
            pthread_mutex_unlock(&ctx->lock);
            return 1;
        }
    }
    pthread_mutex_unlock(&ctx->lock);
    return 0;
}

/* ---- time/stat helpers ---- */

static struct timespec ns_to_timespec(int64_t ns) {
    struct timespec ts;
    ts.tv_sec = (time_t)(ns / 1000000000LL);
    ts.tv_nsec = (long)(ns % 1000000000LL);
    if (ts.tv_nsec < 0) {
        ts.tv_sec -= 1;
        ts.tv_nsec += 1000000000L;
    }
    return ts;
}

static double ns_to_double(uint64_t ns) {
    return (double)ns / 1000000000.0;
}

/* kind: 0 = dir, 1 = file */
static void fill_stat(struct stat *st, uint64_t kind, uint64_t mode, uint64_t size,
                      int64_t atime_ns, int64_t mtime_ns, int64_t ctime_ns, uint64_t nlink) {
    memset(st, 0, sizeof(*st));
    st->st_mode = (mode_t)((kind == 0 ? S_IFDIR : S_IFREG) | (mode & 07777u));
    st->st_size = (off_t)size;
    st->st_nlink = (nlink_t)(nlink == 0 ? 1 : nlink);
    st->st_uid = getuid();
    st->st_gid = getgid();
    struct timespec a = ns_to_timespec(atime_ns);
    struct timespec m = ns_to_timespec(mtime_ns);
    struct timespec c = ns_to_timespec(ctime_ns);
#if defined(__APPLE__)
    st->st_atimespec = a;
    st->st_mtimespec = m;
    st->st_ctimespec = c;
#else
    st->st_atim = a;
    st->st_mtim = m;
    st->st_ctim = c;
#endif
}

/* ---- slot enqueue / interrupt ---- */

static void qfs_interrupt_cb(fuse_req_t req, void *data) {
    (void)req;
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL) {
        return;
    }
    uintptr_t token = (uintptr_t)data;
    uint64_t id = (uint64_t)(token & 0xffu);
    uint64_t gen = (uint64_t)(token >> 8);
    if (id >= (uint64_t)ctx->capacity || gen == 0u) {
        return;
    }
    qfs_slot *s = &ctx->slots[id];
    /* Latch only while this exact request still owns the slot; a late
       interrupt callback can never poison a recycled slot. */
    uint64_t old = atomic_load_explicit(&s->intr_word, memory_order_acquire);
    while ((old >> 1) == gen) {
        if ((old & 1u) != 0u) {
            return;
        }
        if (atomic_compare_exchange_weak_explicit(
                &s->intr_word, &old, old | 1u,
                memory_order_release, memory_order_acquire)) {
            atomic_fetch_add_explicit(&ctx->interrupts, 1u, memory_order_relaxed);
            return;
        }
    }
}

static int enqueue_request(qfs_ctx *ctx, fuse_req_t req, uint64_t op, uint64_t ino,
                           uint64_t dir_fh, uint64_t flags, uint64_t offset, uint64_t size,
                           uint64_t mode, const char *name, size_t name_len,
                           const uint8_t *write_data, size_t write_len,
                           const struct fuse_file_info *fi) {
    if (name_len >= QFS_NAME_MAX) {
        return -ENAMETOOLONG;
    }
    if (write_len > QFS_MAX_WRITE) {
        return -EINVAL;
    }
    pthread_mutex_lock(&ctx->lock);
    if (ctx->stop || !ctx->accepting) {
        pthread_mutex_unlock(&ctx->lock);
        return -EAGAIN;
    }
    qfs_slot *s = NULL;
    for (int i = 0; i < ctx->capacity; i++) {
        if (ctx->slots[i].state == QFS_SLOT_FREE) {
            uint8_t *copy = NULL;
            if (write_len > 0) {
                copy = (uint8_t *)malloc(write_len);
                if (copy == NULL) {
                    pthread_mutex_unlock(&ctx->lock);
                    return -ENOMEM;
                }
            }
            s = &ctx->slots[i];
            s->state = QFS_SLOT_SETUP;
            s->req = req;
            s->op = op;
            s->ino = ino;
            s->dir_fh = dir_fh;
            s->flags = flags;
            s->offset = offset;
            s->size = size;
            s->mode = mode;
            s->name_len = name_len;
            if (name_len > 0) {
                memcpy(s->name, name, name_len);
            }
            s->name[name_len] = '\0';
            s->write_data = copy;
            s->write_len = write_len;
            ctx->next_generation++;
            if (ctx->next_generation == 0u) {
                ctx->next_generation = 1u;
            }
            atomic_store_explicit(&s->intr_word, ctx->next_generation << 1, memory_order_release);
            if (fi != NULL) {
                s->fi = *fi;
                s->has_fi = 1;
            } else {
                memset(&s->fi, 0, sizeof(s->fi));
                s->has_fi = 0;
            }
            ctx->inflight++;
            if (ctx->inflight > ctx->max_inflight) {
                ctx->max_inflight = ctx->inflight;
            }
            break;
        }
    }
    if (s == NULL) {
        atomic_fetch_add_explicit(&ctx->rejected, 1u, memory_order_relaxed);
        pthread_mutex_unlock(&ctx->lock);
        return -EAGAIN;
    }
    pthread_mutex_unlock(&ctx->lock);
    if (write_len > 0) {
        memcpy(s->write_data, write_data, write_len);
    }

    /* Register before publishing; the latch is atomic and the slot stays SETUP. */
    uint64_t gen = atomic_load_explicit(&s->intr_word, memory_order_acquire) >> 1;
    uintptr_t token = (uintptr_t)((gen << 8) | (uint64_t)(s - ctx->slots));
    fuse_req_interrupt_func(req, qfs_interrupt_cb, (void *)token);

    pthread_mutex_lock(&ctx->lock);
    if (s->state == QFS_SLOT_SETUP) {
        s->state = QFS_SLOT_ENQUEUED;
        atomic_fetch_add_explicit(&ctx->enqueued, 1u, memory_order_relaxed);
        pthread_cond_broadcast(&ctx->work);
    }
    pthread_mutex_unlock(&ctx->lock);
    return 0;
}

static void* slot_id_ptr(qfs_ctx *ctx, qfs_slot *s) {
    (void)ctx;
    return s;
}

/* ---- libfuse callbacks ---- */

static void op_init(void *userdata, struct fuse_conn_info *conn) {
    (void)userdata;
    /* Match bazil's write segmentation, which defines captured Candidate chunks. */
    if (conn->max_write > 128u * 1024u) {
        conn->max_write = 128u * 1024u;
    }
}

static void op_destroy(void *userdata) {
    (void)userdata;
}

static void op_lookup(fuse_req_t req, fuse_ino_t parent, const char *name) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (parent != QFS_ROOT_INO || name == NULL) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    size_t nlen = strlen(name);
    int rc = enqueue_request(ctx, req, QFS_OP_LOOKUP, 0, 0, 0, 0, 0, 0, name, nlen, NULL, 0, NULL);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_getattr(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    (void)fi;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    char name[QFS_NAME_MAX];
    size_t nlen = 0;
    if (!inode_name_copy(ctx, (uint64_t)ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    int rc = enqueue_request(ctx, req, QFS_OP_GETATTR, (uint64_t)ino, 0, 0, 0, 0, 0, name, nlen, NULL, 0, NULL);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_setattr(fuse_req_t req, fuse_ino_t ino, struct stat *attr, int to_set,
                       struct fuse_file_info *fi) {
    (void)fi;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (ino == QFS_ROOT_INO) {
        /* Root directory attr-only setattr is a successful no-op in bazil; re-fetch attrs. */
        int rc = enqueue_request(ctx, req, QFS_OP_GETATTR, (uint64_t)ino, 0, 0, 0, 0, 0, "", 0, NULL, 0, NULL);
        if (rc != 0) {
            fuse_reply_err(req, -rc);
        }
        return;
    }
    char name[QFS_NAME_MAX];
    size_t nlen = 0;
    if (!inode_name_copy(ctx, (uint64_t)ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    int has_size = ((to_set & FUSE_SET_ATTR_SIZE) != 0) ? 1 : 0;
    uint64_t size = (has_size && attr != NULL) ? (uint64_t)attr->st_size : 0u;
    int rc = enqueue_request(ctx, req, QFS_OP_SETATTR, (uint64_t)ino, 0, (uint64_t)has_size, 0, size, 0, name, nlen, NULL, 0, NULL);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_open(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (ino == QFS_ROOT_INO) {
        fuse_reply_err(req, EISDIR);
        return;
    }
    char name[QFS_NAME_MAX];
    size_t nlen = 0;
    if (!inode_name_copy(ctx, (uint64_t)ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    int rc = enqueue_request(ctx, req, QFS_OP_OPEN, (uint64_t)ino, 0, 0, 0, 0, 0, name, nlen, NULL, 0, fi);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_read(fuse_req_t req, fuse_ino_t ino, size_t size, off_t off,
                    struct fuse_file_info *fi) {
    (void)fi;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (ino == QFS_ROOT_INO) {
        fuse_reply_err(req, EISDIR);
        return;
    }
    char name[QFS_NAME_MAX];
    size_t nlen = 0;
    if (!inode_name_copy(ctx, (uint64_t)ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    int rc = enqueue_request(ctx, req, QFS_OP_READ, (uint64_t)ino, 0, 0, (uint64_t)off,
                             (uint64_t)size, 0, name, nlen, NULL, 0, NULL);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_write(fuse_req_t req, fuse_ino_t ino, const char *buf, size_t size,
                     off_t off, struct fuse_file_info *fi) {
    (void)fi;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (ino == QFS_ROOT_INO) {
        fuse_reply_err(req, EISDIR);
        return;
    }
    char name[QFS_NAME_MAX];
    size_t nlen = 0;
    if (!inode_name_copy(ctx, (uint64_t)ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    int rc = enqueue_request(ctx, req, QFS_OP_WRITE, (uint64_t)ino, 0, 0, (uint64_t)off,
                             (uint64_t)size, 0, name, nlen, (const uint8_t *)buf, size, NULL);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_create(fuse_req_t req, fuse_ino_t parent, const char *name, mode_t mode,
                      struct fuse_file_info *fi) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (parent != QFS_ROOT_INO || name == NULL) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    size_t nlen = strlen(name);
    int rc = enqueue_request(ctx, req, QFS_OP_CREATE, 0, 0, 0, 0, 0, (uint64_t)mode, name, nlen, NULL, 0, fi);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_unlink(fuse_req_t req, fuse_ino_t parent, const char *name) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (parent != QFS_ROOT_INO || name == NULL) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    size_t nlen = strlen(name);
    int rc = enqueue_request(ctx, req, QFS_OP_UNLINK, 0, 0, 0, 0, 0, 0, name, nlen, NULL, 0, NULL);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_release(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    (void)ino;
    (void)fi;
    fuse_reply_err(req, 0);
}

static void op_fsync(fuse_req_t req, fuse_ino_t ino, int datasync, struct fuse_file_info *fi) {
    (void)datasync;
    (void)fi;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    char name[QFS_NAME_MAX];
    size_t nlen = 0;
    if (!inode_name_copy(ctx, (uint64_t)ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    int rc = enqueue_request(ctx, req, QFS_OP_FSYNC, (uint64_t)ino, 0, 0, 0, 0, 0,
                             name, nlen, NULL, 0, NULL);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

static void op_poll(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi,
                    struct fuse_pollhandle *ph) {
    (void)ino;
    (void)fi;
    if (ph != NULL) {
        fuse_pollhandle_destroy(ph);
    }
    fuse_reply_err(req, ENOSYS);
}

static void op_forget(fuse_req_t req, fuse_ino_t ino, uint64_t nlookup) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx != NULL) {
        pthread_mutex_lock(&ctx->lock);
        inode_forget_one_locked(ctx, (uint64_t)ino, nlookup);
        pthread_mutex_unlock(&ctx->lock);
    }
    fuse_reply_none(req);
}

static void op_forget_multi(fuse_req_t req, size_t count, struct fuse_forget_data *forgets) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx != NULL && forgets != NULL) {
        pthread_mutex_lock(&ctx->lock);
        for (size_t i = 0; i < count; i++) {
            inode_forget_one_locked(ctx, (uint64_t)forgets[i].ino, forgets[i].nlookup);
        }
        pthread_mutex_unlock(&ctx->lock);
    }
    fuse_reply_none(req);
}

static void op_opendir(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (ino != QFS_ROOT_INO) {
        fuse_reply_err(req, ENOTDIR);
        return;
    }
    pthread_mutex_lock(&ctx->lock);
    int found = 0;
    for (size_t i = 0; i < QFS_MAX_DIR_HANDLES; i++) {
        if (!ctx->dirs[i].used) {
            ctx->dirs[i].used = 1;
            ctx->dirs[i].cache_valid = 0;
            ctx->dirs[i].count = 0;
            fi->fh = (uint64_t)(i + 1u);
            found = 1;
            break;
        }
    }
    pthread_mutex_unlock(&ctx->lock);
    if (!found) {
        fuse_reply_err(req, ENOMEM);
        return;
    }
    fuse_reply_open(req, fi);
}

static qfs_dir_handle *dir_handle_locked(qfs_ctx *ctx, uint64_t fh) {
    if (fh == 0u || fh > QFS_MAX_DIR_HANDLES) {
        return NULL;
    }
    qfs_dir_handle *h = &ctx->dirs[fh - 1u];
    return h->used ? h : NULL;
}

static void op_releasedir(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    (void)ino;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx != NULL && fi != NULL) {
        pthread_mutex_lock(&ctx->lock);
        qfs_dir_handle *h = dir_handle_locked(ctx, fi->fh);
        if (h != NULL) {
            h->used = 0;
            h->cache_valid = 0;
            h->count = 0;
        }
        pthread_mutex_unlock(&ctx->lock);
    }
    fuse_reply_err(req, 0);
}

/* Build a directory buffer from cached names starting at index off.
   Caller holds ctx->lock; returns malloc'd buffer (or NULL on ENOMEM). */
static char *build_dir_buf_locked(qfs_ctx *ctx, fuse_req_t req, qfs_dir_handle *h,
                                  size_t size, uint64_t off, size_t *out_used) {
    *out_used = 0;
    size_t cap = size > 0 ? size : 1u;
    char *buf = (char *)calloc(1u, cap);
    if (buf == NULL) {
        return NULL;
    }
    size_t used = 0;
    size_t i = 0;
    if (off > 0u && off <= (uint64_t)h->count) {
        i = (size_t)off;
    } else if (off > (uint64_t)h->count) {
        i = h->count;
    }
    while (i < h->count) {
        struct stat st;
        int64_t zero = 0;
        fill_stat(&st, 1u, 0644u, 0u, zero, zero, zero, 1u);
        int found_existing = 0;
        uint64_t child_ino = inode_intern_locked(ctx, h->names[i], strlen(h->names[i]), &found_existing);
        st.st_ino = (ino_t)(child_ino == 0u ? 1u : child_ino);
        off_t next_off = (off_t)(i + 1u);
        size_t need = fuse_add_direntry(req, NULL, 0, h->names[i], &st, next_off);
        if (used + need > size) {
            break;
        }
        fuse_add_direntry(req, buf + used, size - used, h->names[i], &st, next_off);
        used += need;
        i++;
    }
    *out_used = used;
    return buf;
}

static void op_readdir(fuse_req_t req, fuse_ino_t ino, size_t size, off_t off,
                       struct fuse_file_info *fi) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (ino != QFS_ROOT_INO) {
        fuse_reply_err(req, ENOTDIR);
        return;
    }
    uint64_t fh = (fi != NULL) ? fi->fh : 0u;
    if (off > 0) {
        pthread_mutex_lock(&ctx->lock);
        qfs_dir_handle *h = dir_handle_locked(ctx, fh);
        if (h != NULL && h->cache_valid) {
            size_t used = 0;
            char *buf = build_dir_buf_locked(ctx, req, h, size, (uint64_t)off, &used);
            pthread_mutex_unlock(&ctx->lock);
            if (buf == NULL) {
                fuse_reply_err(req, ENOMEM);
                return;
            }
            fuse_reply_buf(req, buf, used);
            free(buf);
            return;
        }
        pthread_mutex_unlock(&ctx->lock);
    }
    int rc = enqueue_request(ctx, req, QFS_OP_READDIR, (uint64_t)ino, fh, 0, (uint64_t)off,
                             (uint64_t)size, 0, "", 0, NULL, 0, NULL);
    if (rc != 0) {
        fuse_reply_err(req, -rc);
    }
}

/* ---- Blood-facing ABI ---- */

int32_t qfs_start(const char *mountpoint, int64_t capacity, int64_t readers, const char *subtype) {
    if (mountpoint == NULL || capacity < 1 || capacity > (int64_t)QFS_MAX_SLOTS) {
        return 2;
    }
    if (readers < 1 || readers > (int64_t)QFS_MAX_READERS) {
        readers = 2;
    }
    qfs_ctx *ctx = (qfs_ctx *)calloc(1u, sizeof(qfs_ctx));
    if (ctx == NULL) {
        return 2;
    }
    ctx->capacity = (int)capacity;
    ctx->readers = (int)readers;
    ctx->next_ino = 2u;
    ctx->accepting = 1;
    pthread_mutex_init(&ctx->lock, NULL);
    pthread_cond_init(&ctx->work, NULL);
    g_ctx = ctx;

    char options[512];
    options[0] = '\0';
    if (subtype != NULL && subtype[0] != '\0') {
        if (strlen(subtype) > 200u) {
            g_ctx = NULL;
            pthread_mutex_destroy(&ctx->lock);
            pthread_cond_destroy(&ctx->work);
            free(ctx);
            return 2;
        }
        snprintf(options, sizeof(options), "fsname=quackfs,subtype=%s", subtype);
    } else {
        snprintf(options, sizeof(options), "fsname=quackfs");
    }
    char *argv[] = {
        (char *)"quackfs",
        (char *)"-f",
        (char *)"-o",
        options,
        (char *)mountpoint,
        NULL,
    };
    struct fuse_args args = FUSE_ARGS_INIT(5, argv);
    struct fuse_cmdline_opts opts;
    memset(&opts, 0, sizeof(opts));
    int rc = 2;
    struct fuse_session *se = NULL;

    if (fuse_parse_cmdline(&args, &opts) != 0) {
        qfs_log("fuse_parse_cmdline failed");
        goto out_args;
    }
    const char *mp = opts.mountpoint != NULL ? opts.mountpoint : mountpoint;

    struct fuse_lowlevel_ops ops;
    memset(&ops, 0, sizeof(ops));
    ops.init = op_init;
    ops.destroy = op_destroy;
    ops.lookup = op_lookup;
    ops.forget = op_forget;
    ops.forget_multi = op_forget_multi;
    ops.getattr = op_getattr;
    ops.setattr = op_setattr;
    ops.readdir = op_readdir;
    ops.create = op_create;
    ops.unlink = op_unlink;
    ops.open = op_open;
    ops.read = op_read;
    ops.write = op_write;
    ops.release = op_release;
    ops.fsync = op_fsync;
    ops.poll = op_poll;
    ops.opendir = op_opendir;
    ops.releasedir = op_releasedir;

    se = fuse_session_new(&args, &ops, sizeof(ops), ctx);
    if (se == NULL) {
        qfs_log("fuse_session_new failed");
        goto out_args;
    }
    if (fuse_session_mount(se, mp) != 0) {
        qfs_log("fuse_session_mount failed");
        goto out_destroy;
    }
    if (fuse_set_signal_handlers(se) != 0) {
        qfs_log("fuse_set_signal_handlers failed");
        fuse_session_unmount(se);
        goto out_destroy;
    }

    /* Save and update thread state before any worker threads start. */
    sigset_t blk;
    sigemptyset(&blk);
    sigaddset(&blk, SIGINT);
    sigaddset(&blk, SIGTERM);
    pthread_sigmask(SIG_BLOCK, &blk, &ctx->saved_mask);
    struct sigaction su;
    memset(&su, 0, sizeof(su));
    su.sa_handler = qfs_usr1_noop;
    sigemptyset(&su.sa_mask);
    su.sa_flags = 0;
    sigaction(SIGUSR1, &su, &ctx->saved_usr1);

    ctx->se = se;
    ctx->reader_count = (int)readers;
    ctx->coord_started = 1;
    if (pthread_create(&ctx->coord_tid, NULL, qfs_coord_thread, ctx) != 0) {
        qfs_log("failed to start fuse coordinator");
        ctx->coord_started = 0;
        fuse_remove_signal_handlers(se);
        fuse_session_unmount(se);
        sigaction(SIGUSR1, &ctx->saved_usr1, NULL);
        pthread_sigmask(SIG_SETMASK, &ctx->saved_mask, NULL);
        goto out_destroy;
    }
    ctx->started_ok = 1;
    rc = 0;
    goto out_args;

out_destroy:
    if (se != NULL) {
        fuse_session_destroy(se);
    }
out_args:
    free(opts.mountpoint);
    fuse_opt_free_args(&args);
    if (rc != 0) {
        g_ctx = NULL;
        pthread_mutex_destroy(&ctx->lock);
        pthread_cond_destroy(&ctx->work);
        free(ctx);
    }
    return rc;
}

static void *qfs_reader_thread(void *arg) {
    qfs_ctx *ctx = (qfs_ctx *)arg;
    struct fuse_buf buf;
    memset(&buf, 0, sizeof(buf));
    while (!qfs_should_stop(ctx) && !fuse_session_exited(ctx->se)) {
        int res = fuse_session_receive_buf(ctx->se, &buf);
        if (res == -EINTR || res == -EAGAIN) {
            if (qfs_should_stop(ctx) || fuse_session_exited(ctx->se)) {
                break;
            }
            continue;
        }
        if (res <= 0) {
            if (!qfs_should_stop(ctx) && !fuse_session_exited(ctx->se)) {
                fuse_session_exit(ctx->se);
            }
            break;
        }
        if (qfs_should_stop(ctx)) {
            break;
        }
        fuse_session_process_buf(ctx->se, &buf);
    }
    free(buf.mem);
    return NULL;
}

static void *qfs_coord_thread(void *arg) {
    qfs_ctx *ctx = (qfs_ctx *)arg;
    sigset_t unblk;
    sigemptyset(&unblk);
    sigaddset(&unblk, SIGINT);
    sigaddset(&unblk, SIGTERM);
    pthread_sigmask(SIG_UNBLOCK, &unblk, NULL);

    for (int i = 0; i < ctx->reader_count; i++) {
        if (pthread_create(&ctx->readers_tid[i], NULL, qfs_reader_thread, ctx) != 0) {
            ctx->reader_count = i;
            break;
        }
    }
    while (!qfs_should_stop(ctx) && !fuse_session_exited(ctx->se)) {
        struct timespec ts = { 0, 10 * 1000000L };
        nanosleep(&ts, NULL);
    }
    qfs_set_stop(ctx);
    for (int i = 0; i < ctx->reader_count; i++) {
        pthread_kill(ctx->readers_tid[i], SIGUSR1);
    }
    for (int i = 0; i < ctx->reader_count; i++) {
        pthread_join(ctx->readers_tid[i], NULL);
    }
    return NULL;
}

/* Block for one worker descriptor. Returns 1 descriptor, 0 stop. */
int32_t qfs_recv(qfs_desc *out) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL || out == NULL) {
        return 0;
    }
    pthread_mutex_lock(&ctx->lock);
    for (;;) {
        for (int i = 0; i < ctx->capacity; i++) {
            qfs_slot *s = &ctx->slots[i];
            if (s->state == QFS_SLOT_ENQUEUED) {
                s->state = QFS_SLOT_DISPATCHED;
                memset(out, 0, sizeof(*out));
                out->id = (uint64_t)i;
                out->op = s->op;
                out->ino = s->ino;
                out->dir_fh = s->dir_fh;
                out->flags = s->flags;
                out->offset = s->offset;
                out->size = s->size;
                out->mode = s->mode;
                out->name_len = (uint64_t)s->name_len;
                if (s->name_len > 0) {
                    memcpy(out->name, s->name, s->name_len);
                }
                pthread_mutex_unlock(&ctx->lock);
                return 1;
            }
        }
        if (ctx->stop) {
            pthread_mutex_unlock(&ctx->lock);
            return 0;
        }
        struct timespec ts;
        clock_gettime(CLOCK_REALTIME, &ts);
        ts.tv_nsec += 10 * 1000000L;
        if (ts.tv_nsec >= 1000000000L) {
            ts.tv_sec++;
            ts.tv_nsec -= 1000000000L;
        }
        pthread_cond_timedwait(&ctx->work, &ctx->lock, &ts);
    }
}

int32_t qfs_interrupted(uint64_t id) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL || id >= (uint64_t)ctx->capacity) {
        return 0;
    }
    return (int32_t)(atomic_load_explicit(&ctx->slots[id].intr_word, memory_order_acquire) & 1u);
}

int32_t qfs_stopping(void) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL) {
        return 1;
    }
    return qfs_should_stop(ctx);
}

int32_t qfs_write_data(uint64_t id, uint8_t *out, size_t cap) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL || out == NULL || id >= (uint64_t)ctx->capacity) {
        return -1;
    }
    pthread_mutex_lock(&ctx->lock);
    qfs_slot *s = &ctx->slots[id];
    if (s->state != QFS_SLOT_DISPATCHED || s->write_data == NULL) {
        pthread_mutex_unlock(&ctx->lock);
        return s->write_len == 0 ? 0 : -1;
    }
    size_t n = s->write_len < cap ? s->write_len : cap;
    memcpy(out, s->write_data, n);
    pthread_mutex_unlock(&ctx->lock);
    return (int32_t)n;
}

/* Claim a dispatched slot for exactly one reply. Unregisters the interrupt hook. */
static qfs_slot *begin_reply(uint64_t id, fuse_req_t *req_out) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL) {
        return NULL;
    }
    pthread_mutex_lock(&ctx->lock);
    if (id >= (uint64_t)ctx->capacity) {
        pthread_mutex_unlock(&ctx->lock);
        return NULL;
    }
    qfs_slot *s = &ctx->slots[id];
    if (s->state != QFS_SLOT_DISPATCHED) {
        ctx->double_reply++;
        pthread_mutex_unlock(&ctx->lock);
        return NULL;
    }
    s->state = QFS_SLOT_REPLYING;
    *req_out = s->req;
    pthread_mutex_unlock(&ctx->lock);
    if (*req_out != NULL) {
        fuse_req_interrupt_func(*req_out, NULL, NULL);
    }
    return s;
}

static void end_reply(qfs_ctx *ctx, qfs_slot *s) {
    if (s->write_data != NULL) {
        free(s->write_data);
        s->write_data = NULL;
        s->write_len = 0;
    }
    atomic_store_explicit(&s->intr_word, 0u, memory_order_release);
    pthread_mutex_lock(&ctx->lock);
    s->req = NULL;
    s->state = QFS_SLOT_FREE;
    if (ctx->inflight > 0) {
        ctx->inflight--;
    }
    ctx->completed++;
    pthread_mutex_unlock(&ctx->lock);
}

int32_t qfs_reply_err(uint64_t id, int32_t err) {
    fuse_req_t req = NULL;
    qfs_slot *s = begin_reply(id, &req);
    if (s == NULL) {
        return 1;
    }
    int r = fuse_reply_err(req, err);
    end_reply(g_ctx, s);
    return r;
}

int32_t qfs_reply_attr(uint64_t id, uint64_t kind, uint64_t mode, uint64_t size,
                       int64_t atime_ns, int64_t mtime_ns, int64_t ctime_ns,
                       uint64_t attr_timeout_ns, uint64_t nlink) {
    fuse_req_t req = NULL;
    qfs_slot *s = begin_reply(id, &req);
    if (s == NULL) {
        return 1;
    }
    struct stat st;
    fill_stat(&st, kind, mode, size, atime_ns, mtime_ns, ctime_ns, nlink);
    st.st_ino = (ino_t)s->ino;
    int r = fuse_reply_attr(req, &st, ns_to_double(attr_timeout_ns));
    end_reply(g_ctx, s);
    return r;
}

int32_t qfs_reply_entry(uint64_t id, uint64_t kind, uint64_t mode, uint64_t size,
                        int64_t atime_ns, int64_t mtime_ns, int64_t ctime_ns,
                        uint64_t attr_timeout_ns, uint64_t entry_timeout_ns, uint64_t nlink) {
    fuse_req_t req = NULL;
    qfs_slot *s = begin_reply(id, &req);
    if (s == NULL) {
        return 1;
    }
    uint64_t ino = inode_add_lookup(g_ctx, s->name, s->name_len);
    if (ino == 0) {
        int r = fuse_reply_err(req, ENOSPC);
        end_reply(g_ctx, s);
        return r;
    }
    struct fuse_entry_param e;
    memset(&e, 0, sizeof(e));
    e.ino = (fuse_ino_t)ino;
    e.generation = 0;
    fill_stat(&e.attr, kind, mode, size, atime_ns, mtime_ns, ctime_ns, nlink);
    e.attr.st_ino = (ino_t)ino;
    e.attr_timeout = ns_to_double(attr_timeout_ns);
    e.entry_timeout = ns_to_double(entry_timeout_ns);
    int r = fuse_reply_entry(req, &e);
    if (r != 0) {
        pthread_mutex_lock(&g_ctx->lock);
        inode_forget_one_locked(g_ctx, ino, 1u);
        pthread_mutex_unlock(&g_ctx->lock);
    }
    end_reply(g_ctx, s);
    return r;
}

int32_t qfs_reply_creat(uint64_t id, uint64_t mode, uint64_t size,
                        int64_t atime_ns, int64_t mtime_ns, int64_t ctime_ns,
                        uint64_t attr_timeout_ns, uint64_t entry_timeout_ns,
                        uint64_t nlink, uint64_t direct_io) {
    fuse_req_t req = NULL;
    qfs_slot *s = begin_reply(id, &req);
    if (s == NULL) {
        return 1;
    }
    uint64_t ino = inode_add_lookup(g_ctx, s->name, s->name_len);
    if (ino == 0) {
        int r = fuse_reply_err(req, ENOSPC);
        end_reply(g_ctx, s);
        return r;
    }
    struct fuse_entry_param e;
    memset(&e, 0, sizeof(e));
    e.ino = (fuse_ino_t)ino;
    e.generation = 0;
    fill_stat(&e.attr, 1u, mode, size, atime_ns, mtime_ns, ctime_ns, nlink);
    e.attr.st_ino = (ino_t)ino;
    e.attr_timeout = ns_to_double(attr_timeout_ns);
    e.entry_timeout = ns_to_double(entry_timeout_ns);
    struct fuse_file_info fi;
    if (s->has_fi) {
        fi = s->fi;
    } else {
        memset(&fi, 0, sizeof(fi));
    }
    fi.fh = ino;
    if (direct_io) {
        fi.direct_io = 1;
    }
    int r = fuse_reply_create(req, &e, &fi);
    if (r != 0) {
        pthread_mutex_lock(&g_ctx->lock);
        inode_forget_one_locked(g_ctx, ino, 1u);
        pthread_mutex_unlock(&g_ctx->lock);
    }
    end_reply(g_ctx, s);
    return r;
}

int32_t qfs_reply_open(uint64_t id, uint64_t direct_io) {
    fuse_req_t req = NULL;
    qfs_slot *s = begin_reply(id, &req);
    if (s == NULL) {
        return 1;
    }
    struct fuse_file_info fi;
    if (s->has_fi) {
        fi = s->fi;
    } else {
        memset(&fi, 0, sizeof(fi));
    }
    fi.fh = s->ino;
    if (direct_io) {
        fi.direct_io = 1;
    }
    int r = fuse_reply_open(req, &fi);
    end_reply(g_ctx, s);
    return r;
}

int32_t qfs_reply_buf(uint64_t id, const uint8_t *buf, size_t size) {
    fuse_req_t req = NULL;
    qfs_slot *s = begin_reply(id, &req);
    if (s == NULL) {
        return 1;
    }
    size_t n = size;
    if (s->op == QFS_OP_READ && n > (size_t)s->size) {
        n = (size_t)s->size;
    }
    int r = fuse_reply_buf(req, (const char *)buf, n);
    end_reply(g_ctx, s);
    return r;
}

int32_t qfs_reply_write(uint64_t id, uint64_t written) {
    fuse_req_t req = NULL;
    qfs_slot *s = begin_reply(id, &req);
    if (s == NULL) {
        return 1;
    }
    int r = fuse_reply_write(req, (size_t)written);
    end_reply(g_ctx, s);
    return r;
}

/* ---- directory listing helpers (C-side cache + fuse_add_direntry) ---- */

int32_t qfs_dir_reset(uint64_t id) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL || id >= (uint64_t)ctx->capacity) {
        return -1;
    }
    pthread_mutex_lock(&ctx->lock);
    qfs_slot *s = &ctx->slots[id];
    if (s->state != QFS_SLOT_DISPATCHED || s->op != QFS_OP_READDIR) {
        pthread_mutex_unlock(&ctx->lock);
        return -1;
    }
    qfs_dir_handle *h = dir_handle_locked(ctx, s->dir_fh);
    if (h == NULL) {
        pthread_mutex_unlock(&ctx->lock);
        return -1;
    }
    h->cache_valid = 0;
    h->count = 0;
    pthread_mutex_unlock(&ctx->lock);
    return 0;
}

int32_t qfs_dir_add(uint64_t id, const uint8_t *name, size_t name_len) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL || id >= (uint64_t)ctx->capacity || name == NULL) {
        return -1;
    }
    if (name_len == 0 || name_len >= QFS_NAME_MAX) {
        return -EINVAL;
    }
    pthread_mutex_lock(&ctx->lock);
    qfs_slot *s = &ctx->slots[id];
    if (s->state != QFS_SLOT_DISPATCHED || s->op != QFS_OP_READDIR) {
        pthread_mutex_unlock(&ctx->lock);
        return -1;
    }
    qfs_dir_handle *h = dir_handle_locked(ctx, s->dir_fh);
    if (h == NULL) {
        pthread_mutex_unlock(&ctx->lock);
        return -1;
    }
    if (h->count >= QFS_MAX_DIR_ENTRIES) {
        pthread_mutex_unlock(&ctx->lock);
        return -ENOSPC;
    }
    memcpy(h->names[h->count], name, name_len);
    h->names[h->count][name_len] = '\0';
    h->count++;
    pthread_mutex_unlock(&ctx->lock);
    return 0;
}

int32_t qfs_dir_done(uint64_t id) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL) {
        return -1;
    }
    fuse_req_t req = NULL;
    qfs_slot *s = begin_reply(id, &req);
    if (s == NULL) {
        return -1;
    }
    if (s->op != QFS_OP_READDIR) {
        fuse_reply_err(req, EIO);
        end_reply(ctx, s);
        return -1;
    }
    pthread_mutex_lock(&ctx->lock);
    qfs_dir_handle *h = dir_handle_locked(ctx, s->dir_fh);
    if (h == NULL) {
        pthread_mutex_unlock(&ctx->lock);
        fuse_reply_err(req, EBADF);
        end_reply(ctx, s);
        return -1;
    }
    h->cache_valid = 1;
    size_t used = 0;
    char *buf = build_dir_buf_locked(ctx, req, h, (size_t)s->size, s->offset, &used);
    pthread_mutex_unlock(&ctx->lock);
    if (buf == NULL) {
        fuse_reply_err(req, ENOMEM);
        end_reply(ctx, s);
        return -1;
    }
    int r = fuse_reply_buf(req, buf, used);
    free(buf);
    end_reply(ctx, s);
    return r == 0 ? 0 : -1;
}

int32_t qfs_finish(void) {
    qfs_ctx *ctx = g_ctx;
    if (ctx == NULL) {
        return 0;
    }
    qfs_set_stop(ctx);
    if (ctx->coord_started) {
        pthread_join(ctx->coord_tid, NULL);
        ctx->coord_started = 0;
    }
    if (ctx->se != NULL) {
        fuse_remove_signal_handlers(ctx->se);
        fuse_session_unmount(ctx->se);
        fuse_session_destroy(ctx->se);
        ctx->se = NULL;
    }
    sigaction(SIGUSR1, &ctx->saved_usr1, NULL);
    pthread_sigmask(SIG_SETMASK, &ctx->saved_mask, NULL);

    for (int i = 0; i < ctx->capacity; i++) {
        qfs_slot *s = &ctx->slots[i];
        if (s->write_data != NULL) {
            free(s->write_data);
            s->write_data = NULL;
        }
        if (s->req != NULL) {
            fuse_req_interrupt_func(s->req, NULL, NULL);
            fuse_reply_err(s->req, EINTR);
            s->req = NULL;
        }
        s->state = QFS_SLOT_FREE;
    }
    pthread_mutex_destroy(&ctx->lock);
    pthread_cond_destroy(&ctx->work);
    free(ctx);
    g_ctx = NULL;
    return 0;
}
