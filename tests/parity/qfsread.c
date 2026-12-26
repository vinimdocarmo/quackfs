/*
 * Tiny C FUSE client for the #67 integration spike (THROWAWAY).
 *
 * Reads `path` at `offset` for `len` bytes with `pread`. Installs SIGINT with
 * sigaction flags=0 (no SA_RESTART) so an interrupting signal makes `pread`
 * return EINTR, and records the exact client-visible errno. Prints line markers
 * the driver uses to schedule the signal only after the backend starts the op.
 *
 * usage: qfsread <path> <offset> <len> [delay_ms]
 *   delay_ms < 0 : wait for an external signal (driver sends SIGINT)
 *   delay_ms >=0 : self-schedule SIGINT after delay_ms (child kills parent)
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

static volatile sig_atomic_t g_sig = 0;
static void on_sig(int s) { g_sig = s; }

static double ms_since(struct timespec t0, struct timespec t1) {
    return (t1.tv_sec - t0.tv_sec) * 1000.0 + (t1.tv_nsec - t0.tv_nsec) / 1e6;
}

int main(int argc, char **argv) {
    if (argc < 4) { fprintf(stderr, "usage: qfsread <path> <offset> <len> [delay_ms]\n"); return 2; }
    const char *path = argv[1];
    long off = atol(argv[2]);
    long len = atol(argv[3]);
    long delay_ms = argc > 4 ? atol(argv[4]) : -1;

    struct sigaction sa;
    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = on_sig;
    sa.sa_flags = 0; /* no SA_RESTART: let pread return EINTR */
    sigemptyset(&sa.sa_mask);
    sigaction(SIGINT, &sa, NULL);

    pid_t self = getpid();
    if (delay_ms >= 0) {
        pid_t c = fork();
        if (c == 0) {
            struct timespec ts = { delay_ms / 1000, (long)(delay_ms % 1000) * 1000000L };
            nanosleep(&ts, NULL);
            kill(self, SIGINT);
            _exit(0);
        }
    }

    int fd = open(path, O_RDONLY);
    if (fd < 0) { printf("CLIENT open-err errno=%d path=%s\n", errno, path); fflush(stdout); return 3; }
    printf("CLIENT open-ok pid=%d\n", (int)self); fflush(stdout);

    char *buf = malloc((size_t)len);
    struct timespec t0, t1;
    printf("CLIENT pread-start off=%ld len=%ld\n", off, len); fflush(stdout);
    clock_gettime(CLOCK_MONOTONIC, &t0);
    ssize_t n = pread(fd, buf, (size_t)len, (off_t)off);
    int e = errno;
    clock_gettime(CLOCK_MONOTONIC, &t1);
    double ms = ms_since(t0, t1);
    if (n < 0) {
        printf("CLIENT pread-err errno=%d eintr=%d sig=%d ms=%.1f\n",
               e, e == EINTR ? 1 : 0, (int)g_sig, ms);
    } else {
        printf("CLIENT pread-ok n=%ld sig=%d ms=%.1f data=", (long)n, (int)g_sig, ms);
        for (ssize_t i = 0; i < n; i++) {
            unsigned char ch = (unsigned char)buf[i];
            if (ch >= 32 && ch < 127) fputc(ch, stdout);
            else printf("\\x%02x", ch);
        }
        printf("\n");
    }
    fflush(stdout);
    close(fd);
    free(buf);
    return n < 0 ? 1 : 0;
}
