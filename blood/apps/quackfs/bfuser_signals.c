#include <signal.h>
#include <stddef.h>

static volatile sig_atomic_t stopping;
static const int signals[] = { SIGINT, SIGTERM };
static struct sigaction saved[2];
static int installed[2];

static void stop(int signal)
{
    (void)signal;
    stopping = 1;
}

void qfs_bf_signals_restore(void)
{
    for (unsigned i = 0; i < 2; i++) {
        if (installed[i]) {
            sigaction(signals[i], &saved[i], NULL);
            installed[i] = 0;
        }
    }
}

int qfs_bf_signals_install(void)
{
    struct sigaction action = { .sa_handler = stop };
    sigemptyset(&action.sa_mask);
    stopping = 0;
    for (unsigned i = 0; i < 2; i++) {
        if (sigaction(signals[i], NULL, &saved[i]) < 0 ||
            (saved[i].sa_handler != SIG_IGN &&
             sigaction(signals[i], &action, NULL) < 0)) {
            qfs_bf_signals_restore();
            return -1;
        }
        installed[i] = saved[i].sa_handler != SIG_IGN;
    }
    return 0;
}

int qfs_bf_signals_stop(void)
{
    return stopping;
}
