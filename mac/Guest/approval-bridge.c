// Run only as the disposable guest user, from an owner-pinned seed.
// This process has no TCP listener and sees only the host's vsock stream.
#include <sys/types.h>
#include <sys/socket.h>
#include <sys/vsock.h>
#include <netinet/in.h>
#include <errno.h>
#include <poll.h>
#include <signal.h>
#include <unistd.h>

static void relay(int client) {
    int screen = socket(AF_INET, SOCK_STREAM, 0);
    struct sockaddr_in local = {
        .sin_len = sizeof(local), .sin_family = AF_INET,
        .sin_port = htons(5900), .sin_addr.s_addr = htonl(INADDR_LOOPBACK)
    };
    if (screen < 0 || connect(screen, (struct sockaddr *)&local, sizeof(local)))
        _exit(1);
    struct pollfd sockets[] = {{client, POLLIN, 0}, {screen, POLLIN, 0}};
    char buf[65536];
    while (poll(sockets, 2, -1) > 0) {
        for (int i = 0; i < 2; ++i) {
            if (!sockets[i].revents) continue;
            ssize_t n = read(sockets[i].fd, buf, sizeof(buf));
            if (n <= 0) return;
            for (ssize_t off = 0; off < n;) {
                ssize_t sent = write(sockets[1-i].fd, buf + off, n - off);
                if (sent <= 0) return;
                off += sent;
            }
        }
    }
}

int main(void) {
    signal(SIGCHLD, SIG_IGN);
    int listener = socket(AF_VSOCK, SOCK_STREAM, 0);
    struct sockaddr_vm addr = {
        .svm_len = sizeof(addr), .svm_family = AF_VSOCK,
        .svm_port = 15900, .svm_cid = VMADDR_CID_ANY
    };
    if (listener < 0 || bind(listener, (struct sockaddr *)&addr, sizeof(addr)) ||
        listen(listener, 1)) return 1;
    for (;;) {
        socklen_t len = sizeof(addr);
        int client = accept(listener, (struct sockaddr *)&addr, &len);
        if (client < 0) {
            if (errno == EINTR) continue;
            return 1;
        }
        if (len == sizeof(addr) && addr.svm_cid == VMADDR_CID_HOST && fork() == 0) {
            close(listener);
            relay(client);
            _exit(0);
        }
        close(client);
    }
}
