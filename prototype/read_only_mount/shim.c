/*
 * Throwaway libfuse3 low-level C shim for the Blood read-only time-travel
 * mount prototype (wayfinder #82).
 *
 * libfuse owns struct fuse_lowlevel_ops, struct fuse_file_info, struct stat,
 * and all replies. Blood passes a flat table of function pointers plus an
 * opaque userdata word. Every callback runs on a libfuse worker thread and
 * this shim protects its small inode table with a pthread mutex.
 */
#include <errno.h>
#include <fuse_lowlevel.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#define QFS_MAX_INODES 1024
#define QFS_NAME_MAX 256
#define QFS_MAX_THREADS 128

/* Layout mirrors @repr(C) structs in bindings.blood. All fields are u64. */
typedef struct {
    uint64_t size;
    uint64_t mode;
    uint64_t attr_timeout_ns;
    uint64_t entry_timeout_ns;
    uint64_t nlink;
} qfs_entry_out;

typedef struct {
    uint64_t size;
    uint64_t mode;
    uint64_t attr_timeout_ns;
    uint64_t nlink;
} qfs_attr_out;

typedef struct {
    uint64_t direct_io;
} qfs_open_out;

typedef struct {
    uint64_t len;
} qfs_read_out;

typedef struct {
    uint64_t present;
    uint64_t mode;
    uint64_t name_len;
    uint64_t reserved;
} qfs_dir_entry_out;

typedef struct {
    uint64_t lookup;
    uint64_t getattr;
    uint64_t open;
    uint64_t read;
    uint64_t readdir;
    uint64_t poll;
} qfs_callbacks;

typedef uint64_t (*qfs_lookup_fn)(uint64_t, const uint8_t *, size_t, qfs_entry_out *);
typedef uint64_t (*qfs_getattr_fn)(uint64_t, const uint8_t *, size_t, qfs_attr_out *);
typedef uint64_t (*qfs_open_fn)(uint64_t, const uint8_t *, size_t, qfs_open_out *);
typedef uint64_t (*qfs_read_fn)(uint64_t, const uint8_t *, size_t, uint64_t, uint8_t *, size_t, qfs_read_out *);
typedef uint64_t (*qfs_readdir_fn)(uint64_t, uint64_t, qfs_dir_entry_out *, uint8_t *, size_t);
typedef uint64_t (*qfs_poll_fn)(uint64_t);

typedef struct {
    uint8_t used;
    uint64_t ino;
    uint64_t nlookup;
    size_t len;
    char name[QFS_NAME_MAX];
} qfs_inode;

typedef struct {
    qfs_callbacks cb;
    uint64_t userdata;
    pthread_mutex_t lock;
    qfs_inode inodes[QFS_MAX_INODES];
    uint64_t next_ino;
    pthread_t threads[QFS_MAX_THREADS];
    size_t thread_count;
    uint64_t callbacks_seen;
} qfs_ctx;

/* Present in the Blood runtime for native exported calls. Weak so the shim
 * still links in builds where the executable does not export it. */
extern int64_t blood_last_trap_code(void) __attribute__((weak));

static int trap_failed(void) {
    if (blood_last_trap_code == NULL) {
        return 0;
    }
    return blood_last_trap_code() != 0;
}

static void touch_thread(qfs_ctx *ctx) {
    pthread_t self = pthread_self();
    pthread_mutex_lock(&ctx->lock);
    ctx->callbacks_seen++;
    int known = 0;
    for (size_t i = 0; i < ctx->thread_count; i++) {
        if (pthread_equal(ctx->threads[i], self)) {
            known = 1;
            break;
        }
    }
    if (!known && ctx->thread_count < QFS_MAX_THREADS) {
        ctx->threads[ctx->thread_count++] = self;
    }
    pthread_mutex_unlock(&ctx->lock);
}

static uint64_t inode_for(qfs_ctx *ctx, const char *name, size_t len) {
    if (len == 0 || len >= QFS_NAME_MAX) {
        return 0;
    }
    pthread_mutex_lock(&ctx->lock);
    for (size_t i = 0; i < QFS_MAX_INODES; i++) {
        qfs_inode *e = &ctx->inodes[i];
        if (e->used && e->len == len && memcmp(e->name, name, len) == 0) {
            uint64_t ino = e->ino;
            pthread_mutex_unlock(&ctx->lock);
            return ino;
        }
    }
    for (size_t i = 0; i < QFS_MAX_INODES; i++) {
        qfs_inode *e = &ctx->inodes[i];
        if (!e->used) {
            e->used = 1;
            e->ino = ctx->next_ino++;
            e->nlookup = 0;
            e->len = len;
            memcpy(e->name, name, len);
            e->name[len] = '\0';
            uint64_t ino = e->ino;
            pthread_mutex_unlock(&ctx->lock);
            return ino;
        }
    }
    pthread_mutex_unlock(&ctx->lock);
    return 0;
}

static uint64_t inode_lookup_add(qfs_ctx *ctx, uint64_t ino, int64_t delta, int *found) {
    pthread_mutex_lock(&ctx->lock);
    *found = 0;
    for (size_t i = 0; i < QFS_MAX_INODES; i++) {
        qfs_inode *e = &ctx->inodes[i];
        if (e->used && e->ino == ino) {
            if (delta > 0) {
                e->nlookup += (uint64_t)delta;
            } else if (e->nlookup >= (uint64_t)(-delta)) {
                e->nlookup -= (uint64_t)(-delta);
            } else {
                e->nlookup = 0;
            }
            *found = 1;
            break;
        }
    }
    pthread_mutex_unlock(&ctx->lock);
    return ino;
}

static int inode_name(qfs_ctx *ctx, uint64_t ino, char *out, size_t *out_len) {
    pthread_mutex_lock(&ctx->lock);
    for (size_t i = 0; i < QFS_MAX_INODES; i++) {
        qfs_inode *e = &ctx->inodes[i];
        if (e->used && e->ino == ino) {
            if (e->len > *out_len) {
                pthread_mutex_unlock(&ctx->lock);
                return 0;
            }
            memcpy(out, e->name, e->len);
            *out_len = e->len;
            pthread_mutex_unlock(&ctx->lock);
            return 1;
        }
    }
    pthread_mutex_unlock(&ctx->lock);
    return 0;
}

static void fill_stat(struct stat *st, uint64_t mode, uint64_t size, uint64_t nlink) {
    memset(st, 0, sizeof(*st));
    st->st_ino = 0;
    st->st_mode = (mode_t)mode;
    st->st_size = (off_t)size;
    st->st_nlink = (nlink_t)(nlink == 0 ? 1 : nlink);
    st->st_uid = (uid_t)getuid();
    st->st_gid = (gid_t)getgid();
    time_t now = time(NULL);
    st->st_atime = now;
    st->st_mtime = now;
    st->st_ctime = now;
}

static void op_lookup(fuse_req_t req, fuse_ino_t parent, const char *name) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (parent != 1 || ctx == NULL || ctx->cb.lookup == 0) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    touch_thread(ctx);
    size_t nlen = strlen(name);
    qfs_entry_out out;
    memset(&out, 0, sizeof(out));
    qfs_lookup_fn fn;
    if (ctx->cb.lookup) { fn = (qfs_lookup_fn)(uintptr_t)ctx->cb.lookup; } else { fn = NULL; }
    int32_t status = fn ? fn(ctx->userdata, (const uint8_t *)name, nlen, &out) : EIO;
    if (trap_failed()) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (status != 0) {
        fuse_reply_err(req, status);
        return;
    }
    uint64_t ino = inode_for(ctx, name, nlen);
    if (ino == 0) {
        fuse_reply_err(req, ENOSPC);
        return;
    }
    int found = 0;
    inode_lookup_add(ctx, ino, 1, &found);
    struct fuse_entry_param e;
    memset(&e, 0, sizeof(e));
    e.ino = ino;
    e.generation = 0;
    fill_stat(&e.attr, out.mode, out.size, out.nlink);
    e.attr.st_ino = ino;
    e.attr_timeout = (double)out.attr_timeout_ns / 1000000000.0;
    e.entry_timeout = (double)out.entry_timeout_ns / 1000000000.0;
    fuse_reply_entry(req, &e);
}

static void op_getattr(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    (void)fi;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    touch_thread(ctx);
    struct stat st;
    if (ino == 1) {
        fill_stat(&st, S_IFDIR | 0755, 0, 2);
        st.st_ino = 1;
        fuse_reply_attr(req, &st, 1.0);
        return;
    }
    char name[QFS_NAME_MAX];
    size_t nlen = sizeof(name);
    if (!inode_name(ctx, ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    qfs_attr_out out;
    memset(&out, 0, sizeof(out));
    qfs_getattr_fn fn = (qfs_getattr_fn)(uintptr_t)ctx->cb.getattr;
    int32_t status = fn ? fn(ctx->userdata, (const uint8_t *)name, nlen, &out) : EIO;
    if (trap_failed()) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (status != 0) {
        fuse_reply_err(req, status);
        return;
    }
    fill_stat(&st, out.mode, out.size, out.nlink);
    st.st_ino = ino;
    fuse_reply_attr(req, &st, (double)out.attr_timeout_ns / 1000000000.0);
}

static void op_open(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL || ino == 1) {
        fuse_reply_err(req, ino == 1 ? EISDIR : EIO);
        return;
    }
    touch_thread(ctx);
    char name[QFS_NAME_MAX];
    size_t nlen = sizeof(name);
    if (!inode_name(ctx, ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    qfs_open_out out;
    memset(&out, 0, sizeof(out));
    qfs_open_fn fn = (qfs_open_fn)(uintptr_t)ctx->cb.open;
    int32_t status = fn ? fn(ctx->userdata, (const uint8_t *)name, nlen, &out) : EIO;
    if (trap_failed()) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (status != 0) {
        fuse_reply_err(req, status);
        return;
    }
    fi->fh = ino;
    if (out.direct_io != 0) {
        fi->direct_io = 1;
    }
    fuse_reply_open(req, fi);
}

static void op_read(fuse_req_t req, fuse_ino_t ino, size_t size, off_t off, struct fuse_file_info *fi) {
    (void)fi;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    if (ino == 1) {
        fuse_reply_err(req, EISDIR);
        return;
    }
    touch_thread(ctx);
    char name[QFS_NAME_MAX];
    size_t nlen = sizeof(name);
    if (!inode_name(ctx, ino, name, &nlen)) {
        fuse_reply_err(req, ENOENT);
        return;
    }
    uint8_t *buf = NULL;
    if (size > 0) {
        buf = (uint8_t *)malloc(size);
        if (buf == NULL) {
            fuse_reply_err(req, ENOMEM);
            return;
        }
        memset(buf, 0, size);
    }
    qfs_read_out out;
    memset(&out, 0, sizeof(out));
    qfs_read_fn fn = (qfs_read_fn)(uintptr_t)ctx->cb.read;
    int32_t status = fn ? fn(ctx->userdata, (const uint8_t *)name, nlen, (uint64_t)off, buf, size, &out) : EIO;
    if (trap_failed()) {
        free(buf);
        fuse_reply_err(req, EIO);
        return;
    }
    if (status != 0) {
        free(buf);
        fuse_reply_err(req, status);
        return;
    }
    if (out.len > size) {
        out.len = size;
    }
    fuse_reply_buf(req, (const char *)buf, (size_t)out.len);
    free(buf);
}

static void op_opendir(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    if (ino != 1) {
        fuse_reply_err(req, ENOTDIR);
        return;
    }
    fi->fh = ino;
    fuse_reply_open(req, fi);
}

static void op_readdir(fuse_req_t req, fuse_ino_t ino, size_t size, off_t off,
                       struct fuse_file_info *fi) {
    (void)fi;
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL || ino != 1) {
        fuse_reply_err(req, ino == 1 ? EIO : ENOTDIR);
        return;
    }
    touch_thread(ctx);
    char *buf = (char *)calloc(1, size > 0 ? size : 1);
    if (buf == NULL) {
        fuse_reply_err(req, ENOMEM);
        return;
    }
    size_t used = 0;
    uint64_t idx = (uint64_t)off;
    for (;;) {
        char name[QFS_NAME_MAX];
        memset(name, 0, sizeof(name));
        qfs_dir_entry_out out;
        memset(&out, 0, sizeof(out));
        qfs_readdir_fn fn = (qfs_readdir_fn)(uintptr_t)ctx->cb.readdir;
        int32_t status = fn ? fn(ctx->userdata, idx, &out, (uint8_t *)name, sizeof(name)) : EIO;
        if (trap_failed()) {
            free(buf);
            fuse_reply_err(req, EIO);
            return;
        }
        if (status != 0) {
            free(buf);
            fuse_reply_err(req, status);
            return;
        }
        if (out.present == 0) {
            break;
        }
        if (out.name_len == 0 || out.name_len >= sizeof(name)) {
            free(buf);
            fuse_reply_err(req, EIO);
            return;
        }
        name[out.name_len] = '\0';
        uint64_t child = inode_for(ctx, name, out.name_len);
        if (child == 0) {
            free(buf);
            fuse_reply_err(req, ENOSPC);
            return;
        }
        struct stat st;
        fill_stat(&st, out.mode, 0, 1);
        st.st_ino = child;
        size_t need = fuse_add_direntry(req, NULL, 0, name, &st, (off_t)(idx + 1));
        if (used + need > size) {
            break;
        }
        fuse_add_direntry(req, buf + used, size - used, name, &st, (off_t)(idx + 1));
        used += need;
        idx++;
    }
    fuse_reply_buf(req, buf, used);
    free(buf);
}

static void op_release(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    (void)ino;
    (void)fi;
    fuse_reply_err(req, 0);
}

static void op_releasedir(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    (void)ino;
    (void)fi;
    fuse_reply_err(req, 0);
}

static void op_fsync(fuse_req_t req, fuse_ino_t ino, int datasync, struct fuse_file_info *fi) {
    (void)ino;
    (void)datasync;
    (void)fi;
    fuse_reply_err(req, 0);
}

static void op_forget(fuse_req_t req, fuse_ino_t ino, uint64_t nlookup) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx != NULL) {
        int found = 0;
        inode_lookup_add(ctx, ino, -(int64_t)nlookup, &found);
    }
    fuse_reply_none(req);
}

static void op_forget_multi(fuse_req_t req, size_t count, struct fuse_forget_data *forgets) {
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx != NULL) {
        for (size_t i = 0; i < count; i++) {
            int found = 0;
            inode_lookup_add(ctx, forgets[i].ino, -(int64_t)forgets[i].nlookup, &found);
        }
    }
    fuse_reply_none(req);
}

static void op_poll(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi,
                    struct fuse_pollhandle *ph) {
    (void)ino;
    (void)fi;
    if (ph != NULL) {
        fuse_pollhandle_destroy(ph);
    }
    qfs_ctx *ctx = (qfs_ctx *)fuse_req_userdata(req);
    if (ctx == NULL) {
        fuse_reply_err(req, EIO);
        return;
    }
    touch_thread(ctx);
    qfs_poll_fn fn = (qfs_poll_fn)(uintptr_t)ctx->cb.poll;
    int32_t status = fn ? fn(ctx->userdata) : ENOSYS;
    if (trap_failed()) {
        fuse_reply_err(req, EIO);
        return;
    }
    fuse_reply_err(req, status == 0 ? ENOSYS : status);
}

static void op_ro_write(fuse_req_t req, fuse_ino_t ino, const char *buf, size_t size,
                        off_t off, struct fuse_file_info *fi) {
    (void)ino;
    (void)buf;
    (void)size;
    (void)off;
    (void)fi;
    fuse_reply_err(req, EROFS);
}

static void op_ro_create(fuse_req_t req, fuse_ino_t parent, const char *name,
                         mode_t mode, struct fuse_file_info *fi) {
    (void)parent;
    (void)name;
    (void)mode;
    (void)fi;
    fuse_reply_err(req, EROFS);
}

static void op_ro_unlink(fuse_req_t req, fuse_ino_t parent, const char *name) {
    (void)parent;
    (void)name;
    fuse_reply_err(req, EROFS);
}

static void op_ro_setattr(fuse_req_t req, fuse_ino_t ino, struct stat *attr,
                          int to_set, struct fuse_file_info *fi) {
    (void)ino;
    (void)attr;
    (void)to_set;
    (void)fi;
    fuse_reply_err(req, EROFS);
}

int32_t qfs_serve(const char *mountpoint, const qfs_callbacks *callbacks, uint64_t userdata) {
    if (mountpoint == NULL || callbacks == NULL) {
        return 2;
    }
    qfs_ctx *ctx = (qfs_ctx *)calloc(1, sizeof(qfs_ctx));
    if (ctx == NULL) {
        return 2;
    }
    ctx->cb = *callbacks;
    ctx->userdata = userdata;
    ctx->next_ino = 2;
    if (pthread_mutex_init(&ctx->lock, NULL) != 0) {
        free(ctx);
        return 2;
    }

    char *argv[] = {
        (char *)"quackfs",
        (char *)"-f",
        (char *)"-o",
        (char *)"ro,fsname=quackfs",
        (char *)mountpoint,
        NULL,
    };
    struct fuse_args args = FUSE_ARGS_INIT(5, argv);
    struct fuse_cmdline_opts opts;
    memset(&opts, 0, sizeof(opts));
    int32_t rc = 1;
    struct fuse_session *se = NULL;

    if (fuse_parse_cmdline(&args, &opts) != 0) {
        fprintf(stderr, "qfs_proto: fuse_parse_cmdline failed\n");
        goto out_free_args;
    }
    const char *mp = opts.mountpoint != NULL ? opts.mountpoint : mountpoint;

    struct fuse_lowlevel_ops ops;
    memset(&ops, 0, sizeof(ops));
    ops.lookup = op_lookup;
    ops.forget = op_forget;
    ops.forget_multi = op_forget_multi;
    ops.getattr = op_getattr;
    ops.setattr = op_ro_setattr;
    ops.open = op_open;
    ops.read = op_read;
    ops.write = op_ro_write;
    ops.release = op_release;
    ops.fsync = op_fsync;
    ops.opendir = op_opendir;
    ops.readdir = op_readdir;
    ops.releasedir = op_releasedir;
    ops.create = op_ro_create;
    ops.unlink = op_ro_unlink;
    ops.poll = op_poll;

    se = fuse_session_new(&args, &ops, sizeof(ops), ctx);
    if (se == NULL) {
        fprintf(stderr, "qfs_proto: fuse_session_new failed\n");
        goto out_free_args;
    }
    if (fuse_session_mount(se, mp) != 0) {
        fprintf(stderr, "qfs_proto: fuse_session_mount failed\n");
        goto out_destroy;
    }
    if (fuse_set_signal_handlers(se) != 0) {
        fprintf(stderr, "qfs_proto: fuse_set_signal_handlers failed\n");
        fuse_session_unmount(se);
        goto out_destroy;
    }
    int loop_rc = fuse_session_loop_mt(se, 0);
    fuse_remove_signal_handlers(se);
    fuse_session_unmount(se);
    if (loop_rc < 0) {
        fprintf(stderr, "qfs_proto: fuse_session_loop_mt failed: %d\n", loop_rc);
        rc = 1;
    } else {
        rc = 0;
    }
    fprintf(stderr,
            "qfs_proto: served %llu callbacks from %zu libfuse thread(s)\n",
            (unsigned long long)ctx->callbacks_seen, ctx->thread_count);

out_destroy:
    fuse_session_destroy(se);
out_free_args:
    free(opts.mountpoint);
    fuse_opt_free_args(&args);
    pthread_mutex_destroy(&ctx->lock);
    free(ctx);
    return rc;
}
