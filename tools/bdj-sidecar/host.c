/* SPDX-License-Identifier: GPL-3.0-or-later */
#define _POSIX_C_SOURCE 200809L
#ifdef __linux__
#define _GNU_SOURCE
#endif
#ifdef __APPLE__
#define _DARWIN_C_SOURCE
#endif
#include <libbluray/bluray.h>
#include <libbluray/filesystem.h>
#include <libbluray/keys.h>
#include <libbluray/overlay.h>

#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#ifdef _WIN32
#include <windows.h>
#include <fcntl.h>
#include <io.h>
#include <process.h>
#include <psapi.h>
#include <wchar.h>
static SRWLOCK output = SRWLOCK_INIT, request = SRWLOCK_INIT, input = SRWLOCK_INIT;
static CONDITION_VARIABLE changed = CONDITION_VARIABLE_INIT;
#define lock AcquireSRWLockExclusive
#define unlock ReleaseSRWLockExclusive
#define wake WakeConditionVariable
static void wait_input(void)
{
    if (!SleepConditionVariableSRW(&changed, &input, INFINITE, 0)) _Exit(1);
}
#else
#include <pthread.h>
#include <sys/resource.h>
#include <unistd.h>
static pthread_mutex_t output = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t request = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t input = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t changed = PTHREAD_COND_INITIALIZER;
#define lock pthread_mutex_lock
#define unlock pthread_mutex_unlock
#define wake pthread_cond_signal
static void wait_input(void) { pthread_cond_wait(&changed, &input); }
#endif

#ifdef __linux__
#include <dlfcn.h>
#include <fcntl.h>
#include <limits.h>
#include <linux/audit.h>
#include <linux/filter.h>
#include <linux/landlock.h>
#include <linux/sched.h>
#include <linux/seccomp.h>
#include <stddef.h>
#include <sys/prctl.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#endif

enum { START=1, KEY, POINTER, STOP, PING, BLOCK_REPLY, CLOCK, RATE, TOUCH_ENABLE,
       READY=0x81, PONG, NAV, OVERLAY, ERROR_FRAME, BLOCK, STATS, VFS_OPEN, VFS_READ, VFS_CLOSE, VFS_DIR, TOUCH_STATE };
enum { SECTOR=2048, MAX_BLOCKS=256, COMMAND_CAPACITY=32, MAX_WIDTH=1920, MAX_HEIGHT=1080 };

static FILE *wire;
static struct command { unsigned type; size_t len; uint8_t data[8]; } commands[COMMAND_CAPACITY];
static size_t head, count;
static uint8_t blocks[SECTOR * MAX_BLOCKS];
static int block_pending, block_result;

static int read_wire(void *buf, size_t len)
{
#ifdef _WIN32
    HANDLE handle = GetStdHandle(STD_INPUT_HANDLE);
    uint8_t *dst = buf;
    while (len) {
        /* Do not leave a synchronous pipe read pending while HotSpot loads its
         * DLLs: their CRT startup calls GetFileType on this same handle and
         * Windows serializes it behind the outstanding read. */
        DWORD available = 0;
        if (!PeekNamedPipe(handle, NULL, 0, NULL, &available, NULL)) {
            return GetLastError() == ERROR_BROKEN_PIPE ? 0 : -1;
        }
        if (!available) {
            Sleep(1);
            continue;
        }
        DWORD chunk = available < len ? available : (len > MAXDWORD ? MAXDWORD : (DWORD)len);
        DWORD done = 0;
        if (!ReadFile(handle, dst, chunk, &done, NULL)) {
            return GetLastError() == ERROR_BROKEN_PIPE ? 0 : -1;
        }
        if (!done) return 0;
        dst += done;
        len -= done;
    }
    return 1;
#else
    return fread(buf, 1, len, stdin) == len ? 1 : (feof(stdin) ? 0 : -1);
#endif
}

static uint32_t get32(const uint8_t *b)
{
    return (uint32_t)b[0] | (uint32_t)b[1]<<8 | (uint32_t)b[2]<<16 | (uint32_t)b[3]<<24;
}

static uint64_t get64(const uint8_t *b)
{
    return (uint64_t)get32(b) | (uint64_t)get32(b+4)<<32;
}

static void put16(uint8_t *b, uint16_t x) { b[0]=x; b[1]=x>>8; }
static void put32(uint8_t *b, uint32_t x) { put16(b,x); put16(b+2,x>>16); }
static void put64(uint8_t *b, uint64_t x) { put32(b,x); put32(b+4,x>>32); }

static void write_wire(const void *buf, size_t len)
{
    if (fwrite(buf, 1, len, wire) != len) _Exit(1);
}

static void begin(unsigned type, uint32_t len)
{
    uint8_t header[5];
    put32(header, len+1);
    header[4] = type;
    lock(&output);
    write_wire(header, sizeof(header));
}

static void finish(void)
{
    if (fflush(wire)) _Exit(1);
    unlock(&output);
}

static void send_frame(unsigned type, const void *buf, size_t len)
{
    begin(type, len);
    if (len) write_wire(buf, len);
    finish();
}

static void touch_state(unsigned strategy, const int *bounds, unsigned count)
{
    if (count > 16) return;
    uint8_t data[1 + 16*8];
    data[0] = strategy;
    for (unsigned i = 0; i < count*4; i++)
        put16(data + 1 + i*2, bounds[i]);
    send_frame(TOUCH_STATE, data, 1 + count*8);
}

static void fail(const char *message)
{
    send_frame(ERROR_FRAME, message, strlen(message));
    _Exit(1);
}

#ifdef _WIN32
static unsigned __stdcall read_input(void *unused)
#else
static void *read_input(void *unused)
#endif
{
    (void)unused;
    for (;;) {
        uint8_t hdr[5];
        int read = read_wire(hdr, sizeof(hdr));
        if (read <= 0) _Exit(read ? 1 : 0);
        const uint32_t length = get32(hdr);
        if (!length) _Exit(1);
        const size_t len = length-1;
        lock(&input);
        if (hdr[4] == BLOCK_REPLY) {
            if (!block_pending || len > sizeof(blocks) || read_wire(blocks, len) != 1) _Exit(1);
            block_result = (int)len;
            block_pending = 0;
        } else {
            if (count == COMMAND_CAPACITY || len > sizeof(commands[0].data)) _Exit(1);
            struct command *cmd = &commands[(head+count)%COMMAND_CAPACITY];
            cmd->type = hdr[4];
            cmd->len = len;
            if (read_wire(cmd->data, len) != 1) _Exit(1);
            count++;
        }
        wake(&changed);
        unlock(&input);
    }
}

static int exchange(unsigned type, const void *query, size_t len, void *reply, size_t capacity)
{
    lock(&request);
    lock(&input);
    block_pending = 1;
    unlock(&input);
    send_frame(type, query, len);
    lock(&input);
    while (block_pending) wait_input();
    int result = block_result;
    if ((size_t)result > capacity) {
        result = -1;
    } else if (result) {
        memcpy(reply, blocks, result);
    }
    unlock(&input);
    unlock(&request);
    return result;
}

static int read_blocks(void *unused, void *buf, int lba, int n)
{
    (void)unused;
    if (lba < 0 || n <= 0 || (int64_t)lba+n > INT32_MAX) return -1;
    uint8_t *dst = buf;
    int left = n;
    while (left) {
        int batch = left > MAX_BLOCKS ? MAX_BLOCKS : left;
        uint8_t desc[8];
        put32(desc, lba+n-left);
        put32(desc+4, batch);
        if (exchange(BLOCK, desc, sizeof(desc), dst, batch*SECTOR) != batch*SECTOR) break;
        left -= batch;
        dst += batch*SECTOR;
    }
    return left == n ? -1 : n-left;
}

struct remote_file {
    BD_FILE_H file;
    uint32_t id;
    int64_t pos, size;
};

static int64_t remote_tell(BD_FILE_H *file)
{
    return ((struct remote_file *)file)->pos;
}

static int64_t remote_seek(BD_FILE_H *file, int64_t offset, int32_t origin)
{
    struct remote_file *f = (struct remote_file *)file;
    int64_t base;
    switch (origin) {
    case SEEK_SET: base = 0; break;
    case SEEK_CUR: base = f->pos; break;
    case SEEK_END: base = f->size; break;
    default: return -1;
    }
    if (offset < -base || offset > INT64_MAX-base) return -1;
    return f->pos = base + offset;
}

static int64_t remote_read(BD_FILE_H *file, uint8_t *buf, int64_t len)
{
    struct remote_file *f = (struct remote_file *)file;
    if (len < 0) return -1;
    int64_t done = 0;
    while (len > done && f->pos < f->size) {
        int64_t n = len-done;
        if (n > f->size-f->pos) n = f->size-f->pos;
        if (n > (int64_t)sizeof(blocks)) n = sizeof(blocks);
        uint8_t query[16];
        put32(query, f->id);
        put64(query+4, f->pos);
        put32(query+12, n);
        int result = exchange(VFS_READ, query, sizeof(query), buf+done, n);
        if (result <= 0) return done ? done : result;
        f->pos += result;
        done += result;
    }
    return done;
}

static void remote_close(BD_FILE_H *file)
{
    struct remote_file *f = (struct remote_file *)file;
    uint8_t query[4];
    put32(query, f->id);
    exchange(VFS_CLOSE, query, sizeof(query), NULL, 0);
    free(f);
}

static BD_FILE_H *remote_open(void *unused, const char *path)
{
    (void)unused;
    const size_t len = strlen(path);
    if (!len || len > 1024) return NULL;
    struct remote_file *f = calloc(1, sizeof(*f));
    if (!f) return NULL;
    uint8_t descriptor[12];
    if (exchange(VFS_OPEN, path, len, descriptor, sizeof(descriptor)) != sizeof(descriptor)) {
        free(f);
        return NULL;
    }
    f->id = get32(descriptor);
    f->size = (int64_t)get64(descriptor+4);
    f->file.close = remote_close;
    f->file.seek = remote_seek;
    f->file.tell = remote_tell;
    f->file.read = remote_read;
    return &f->file;
}

struct remote_dir {
    BD_DIR_H dir;
    size_t pos, size;
    uint8_t names[SECTOR * MAX_BLOCKS];
};

static void close_dir(BD_DIR_H *dir) { free(dir); }

static int read_dir(BD_DIR_H *dir, BD_DIRENT *entry)
{
    struct remote_dir *d = (struct remote_dir *)dir;
    if (d->pos == d->size) return 1;
    const uint8_t *name = d->names+d->pos;
    const uint8_t *nul = memchr(name, 0, d->size-d->pos);
    if (!nul || nul == name || (size_t)(nul-name) >= sizeof(entry->d_name)) return -1;
    size_t len = (size_t)(nul-name)+1;
    memcpy(entry->d_name, name, len);
    d->pos += len;
    return 0;
}

static BD_DIR_H *open_dir(void *unused, const char *path)
{
    (void)unused;
    const size_t len = strlen(path);
    if (len > 1024) return NULL;
    struct remote_dir *d = malloc(sizeof(*d));
    if (!d) return NULL;
    int result = exchange(VFS_DIR, path, len, d->names, sizeof(d->names));
    if (result < 1 || d->names[0] != 1) {
        free(d);
        return NULL;
    }
    d->size = result;
    d->pos = 1;
    d->dir = (BD_DIR_H){.close=close_dir, .read=read_dir};
    return &d->dir;
}

static void overlay(void *unused, const BD_ARGB_OVERLAY *ev)
{
    (void)unused;
    if (!ev) return;
    if (ev->x+ev->w > MAX_WIDTH || ev->y+ev->h > MAX_HEIGHT || ev->plane > 1) return;
    const int draw = ev->cmd == BD_ARGB_OVERLAY_DRAW;
    if (draw && (!ev->argb || ev->stride < ev->w || !ev->w || !ev->h)) return;
    uint8_t desc[18] = {ev->cmd, ev->plane};
    put16(desc+2,ev->x); put16(desc+4,ev->y);
    put16(desc+6,ev->w); put16(desc+8,ev->h);
    put64(desc+10,ev->pts);
    begin(OVERLAY, sizeof(desc) + (draw ? (uint32_t)ev->w*ev->h*4 : 0));
    write_wire(desc, sizeof(desc));
    if (draw) {
        uint8_t row[MAX_WIDTH * 4];
        for (unsigned y = 0; y < ev->h; y++) {
            for (unsigned x = 0; x < ev->w; x++) put32(row+4*x, ev->argb[y*ev->stride+x]);
            write_wire(row, ev->w*4);
        }
    }
    finish();
}

static uint64_t monotonic90k(void)
{
#ifdef _WIN32
    return GetTickCount64()*90;
#else
    struct timespec now;
    clock_gettime(CLOCK_MONOTONIC, &now);
    return (uint64_t)now.tv_sec*90000 + now.tv_nsec*9/100000;
#endif
}

#ifndef _WIN32
static void limit(int resource, rlim_t ceiling)
{
    struct rlimit lim;
    if (getrlimit(resource, &lim)) _Exit(1);
    if (lim.rlim_max > ceiling) lim.rlim_max = ceiling;
    if (lim.rlim_cur > lim.rlim_max) lim.rlim_cur = lim.rlim_max;
    if (setrlimit(resource, &lim)) _Exit(1);
}

#endif

#ifdef __linux__
static int preload_jvm(void)
{
    /* Resolve the trusted jlink runtime and its glibc dependencies before
     * Landlock removes access to host /lib. dlopen does not create the JVM;
     * libbluray calls JNI_CreateJavaVM only after all sandbox layers are on. */
    const char *home = getenv("JAVA_HOME");
    char path[PATH_MAX];
    if (!home) return -1;
    int length = snprintf(path, sizeof(path), "%s/lib/server/libjvm.so", home);
    if (length < 0 || (size_t)length >= sizeof(path)) return -1;
    if (!dlopen(path, RTLD_NOW | RTLD_GLOBAL)) {
        fprintf(stderr, "BD-J JVM preload failed: %s\n", dlerror());
        return -1;
    }
    length = snprintf(path, sizeof(path), "%s/lib/libawt_xawt.so", home);
    if (length < 0 || (size_t)length >= sizeof(path) ||
        !dlopen(path, RTLD_NOW | RTLD_GLOBAL)) {
        fprintf(stderr, "BD-J AWT preload failed: %s\n", dlerror());
        return -1;
    }
    return 0;
}

static int add_landlock_path(int ruleset, const char *path, uint64_t allowed)
{
    int parent = open(path, O_PATH | O_CLOEXEC);
    if (parent < 0) return -1;
    struct landlock_path_beneath_attr rule = {
        .allowed_access = allowed,
        .parent_fd = parent,
    };
    int result = syscall(__NR_landlock_add_rule, ruleset,
                         LANDLOCK_RULE_PATH_BENEATH, &rule, 0);
    int saved = errno;
    close(parent);
    errno = saved;
    return result;
}

static int add_landlock_read(int ruleset, const char *path)
{
    struct stat info;
    if (stat(path, &info)) return -1;
    uint64_t access = LANDLOCK_ACCESS_FS_READ_FILE;
    if (S_ISDIR(info.st_mode))
        access |= LANDLOCK_ACCESS_FS_EXECUTE | LANDLOCK_ACCESS_FS_READ_DIR;
    return add_landlock_path(ruleset, path, access);
}

static int restrict_filesystem(const char *bundle, const char *disc, const char *temp)
{
    /* Unlike bubblewrap, Landlock does not need user or mount namespaces and
     * works under Docker's default seccomp/AppArmor confinement. Fail closed:
     * a kernel without Landlock must never run an untrusted Xlet directly.
     * The verified bundle and disc are read-only; only the private session
     * temp directory is writable. Three device files needed by HotSpot are
     * narrow exceptions, while seccomp separately denies every new socket. */
    int abi = syscall(__NR_landlock_create_ruleset, NULL, 0,
                      LANDLOCK_CREATE_RULESET_VERSION);
    if (abi < 1 || !bundle || !*bundle || !temp || !*temp) return -1;

    uint64_t handled = LANDLOCK_ACCESS_FS_EXECUTE |
        LANDLOCK_ACCESS_FS_WRITE_FILE | LANDLOCK_ACCESS_FS_READ_FILE |
        LANDLOCK_ACCESS_FS_READ_DIR | LANDLOCK_ACCESS_FS_REMOVE_DIR |
        LANDLOCK_ACCESS_FS_REMOVE_FILE | LANDLOCK_ACCESS_FS_MAKE_CHAR |
        LANDLOCK_ACCESS_FS_MAKE_DIR | LANDLOCK_ACCESS_FS_MAKE_REG |
        LANDLOCK_ACCESS_FS_MAKE_SOCK | LANDLOCK_ACCESS_FS_MAKE_FIFO |
        LANDLOCK_ACCESS_FS_MAKE_BLOCK | LANDLOCK_ACCESS_FS_MAKE_SYM;
#ifdef LANDLOCK_ACCESS_FS_REFER
    if (abi >= 2) handled |= LANDLOCK_ACCESS_FS_REFER;
#endif
#ifdef LANDLOCK_ACCESS_FS_TRUNCATE
    if (abi >= 3) handled |= LANDLOCK_ACCESS_FS_TRUNCATE;
#endif
#ifdef LANDLOCK_ACCESS_FS_IOCTL_DEV
    if (abi >= 5) handled |= LANDLOCK_ACCESS_FS_IOCTL_DEV;
#endif
    struct landlock_ruleset_attr ruleset_attr = {.handled_access_fs = handled};
    int ruleset = syscall(__NR_landlock_create_ruleset, &ruleset_attr,
                          sizeof(ruleset_attr), 0);
    if (ruleset < 0) return -1;

    const uint64_t read_file = LANDLOCK_ACCESS_FS_READ_FILE;
    int failed = add_landlock_read(ruleset, bundle) ||
        (disc && *disc && add_landlock_read(ruleset, disc)) ||
        add_landlock_path(ruleset, temp, handled) ||
        add_landlock_path(ruleset, "/dev/null", read_file | LANDLOCK_ACCESS_FS_WRITE_FILE) ||
        add_landlock_path(ruleset, "/dev/random", read_file) ||
        add_landlock_path(ruleset, "/dev/urandom", read_file);
    if (!failed && (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) ||
                    syscall(__NR_landlock_restrict_self, ruleset, 0))) failed = 1;
    int saved = errno;
    close(ruleset);
    errno = saved;
    return failed ? -1 : 0;
}

static void restrict_syscalls(void)
{
    /* This is defense in depth for both bwrap and Landlock modes. No process
     * may gain privileges, open a network or Unix socket, execute another
     * binary, inspect another process, mount filesystems, or load kernel
     * functionality. HotSpot may still create threads and anonymous pipes. */
#define DENY_SYS(nr) BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, (nr), 0, 1), \
                     BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO|EPERM)
#if defined(__x86_64__)
#define AUDIT_ARCH_NATIVE AUDIT_ARCH_X86_64
#elif defined(__aarch64__)
#define AUDIT_ARCH_NATIVE AUDIT_ARCH_AARCH64
#else
#error Unsupported Linux sandbox architecture
#endif
    struct sock_filter policy[] = {
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, arch)),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, AUDIT_ARCH_NATIVE, 1, 0),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_KILL_PROCESS),
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, nr)),
        BPF_JUMP(BPF_JMP|BPF_JGE|BPF_K, 0x40000000, 0, 1),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_KILL_PROCESS),
        DENY_SYS(__NR_socket),
        DENY_SYS(__NR_execve),
        DENY_SYS(__NR_execveat),
        DENY_SYS(__NR_io_uring_setup),
#ifdef __NR_ptrace
        DENY_SYS(__NR_ptrace),
#endif
#ifdef __NR_process_vm_readv
        DENY_SYS(__NR_process_vm_readv),
        DENY_SYS(__NR_process_vm_writev),
#endif
#ifdef __NR_kcmp
        DENY_SYS(__NR_kcmp),
#endif
#ifdef __NR_bpf
        DENY_SYS(__NR_bpf),
#endif
#ifdef __NR_perf_event_open
        DENY_SYS(__NR_perf_event_open),
#endif
#ifdef __NR_userfaultfd
        DENY_SYS(__NR_userfaultfd),
#endif
#ifdef __NR_keyctl
        DENY_SYS(__NR_keyctl),
        DENY_SYS(__NR_add_key),
        DENY_SYS(__NR_request_key),
#endif
#ifdef __NR_mount
        DENY_SYS(__NR_mount),
        DENY_SYS(__NR_umount2),
        DENY_SYS(__NR_pivot_root),
#endif
#ifdef __NR_chroot
        DENY_SYS(__NR_chroot),
#endif
#ifdef __NR_setns
        DENY_SYS(__NR_setns),
        DENY_SYS(__NR_unshare),
#endif
#ifdef __NR_fork
        DENY_SYS(__NR_fork),
        DENY_SYS(__NR_vfork),
#endif
        /* glibc uses clone when clone3 returns ENOSYS. */
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, __NR_clone3, 0, 1),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO|ENOSYS),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, __NR_clone, 0, 3),
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, args[0])),
        BPF_JUMP(BPF_JMP|BPF_JSET|BPF_K, CLONE_THREAD, 1, 0),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO|EPERM),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ALLOW),
    };
#undef DENY_SYS
#undef AUDIT_ARCH_NATIVE
    struct sock_fprog program = {sizeof(policy)/sizeof(*policy), policy};
    if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) ||
        prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, &program)) _Exit(1);
}
#endif

/* Synthetic NAV events alongside the libbluray events on the existing wire. */
#define NAV_CLOCK 0xffff
#define NAV_MENU_CONTROLS 0xfffe
#define NAV_MENU_INPUT 0xfffd

enum menu_input_result {
    MENU_DISPATCHED, MENU_MASKED, MENU_UNAVAILABLE, MENU_REJECTED
};

static void send_navigation(uint32_t event, uint32_t title, uint32_t playlist,
                            uint32_t param, uint64_t pts, uint64_t duration,
                            uint32_t chapters, unsigned flags)
{
    uint8_t nav[40];
    put32(nav, event); put32(nav+4, title);
    put32(nav+8, playlist); put32(nav+12, param);
    put64(nav+16, pts); put64(nav+24, duration);
    put32(nav+32, chapters); put32(nav+36, flags);
    send_frame(NAV, nav, sizeof(nav));
}

static struct command next_command(int wait)
{
    struct command cmd = {0};
    lock(&input);
    while (wait && !count) wait_input();
    if (count) {
        cmd = commands[head];
        head = (head+1)%COMMAND_CAPACITY;
        count--;
    }
    unlock(&input);
    return cmd;
}

#ifdef _WIN32
int wmain(int argc, wchar_t **wide)
{
    if (argc == 2 && !wcscmp(wide[1], L"--probe")) return 0;
    if (argc != 3) return 2;
    const wchar_t *java_home = _wgetenv(L"JAVA_HOME");
    wchar_t java_bin[32768];
    if (!java_home ||
        swprintf(java_bin, sizeof(java_bin) / sizeof(java_bin[0]), L"%ls\\bin", java_home) < 0 ||
        !SetDefaultDllDirectories(LOAD_LIBRARY_SEARCH_APPLICATION_DIR |
                                  LOAD_LIBRARY_SEARCH_SYSTEM32 |
                                  LOAD_LIBRARY_SEARCH_USER_DIRS) ||
        !AddDllDirectory(java_bin)) return 1;
    char *argv[3] = {0};
    for (int i = 1; i < argc; i++) {
        int size = WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, wide[i], -1, NULL, 0, NULL, NULL);
        if (!size || !(argv[i] = malloc(size)) ||
            !WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, wide[i], -1, argv[i], size, NULL, NULL)) return 1;
    }
#else
int main(int argc, char **argv)
{
#endif
    if (argc != 3 || (strcmp(argv[1], "path") && strcmp(argv[1], "blocks") && strcmp(argv[1], "vfs"))) return 2;
#ifndef _WIN32
    limit(RLIMIT_CORE, 0);
    limit(RLIMIT_CPU, 120);
    limit(RLIMIT_FSIZE, 32*1024*1024);
    limit(RLIMIT_NOFILE, 96);
#ifdef __linux__
    limit(RLIMIT_AS, (rlim_t)3*1024*1024*1024);
    if (getenv("ETHER_BDJ_LANDLOCK")) {
        if (preload_jvm()) return 1;
        if (restrict_filesystem(getenv("ETHER_BDJ_SANDBOX_BUNDLE"), argv[2],
                                getenv("TMPDIR"))) {
            fprintf(stderr, "BD-J Landlock sandbox unavailable: %s\n", strerror(errno));
            return 1;
        }
    }
    restrict_syscalls();
#endif
#endif

    /* Xlets and the library may write diagnostics to either standard stream. */
#ifdef _WIN32
    const int fd = _dup(_fileno(stdout));
    if (fd < 0 || _setmode(fd, _O_BINARY) < 0 ||
        _dup2(_fileno(stderr), _fileno(stdout)) < 0 ||
        !SetStdHandle(STD_OUTPUT_HANDLE, GetStdHandle(STD_ERROR_HANDLE)) ||
        !(wire = _fdopen(fd, "wb"))) return 1;
    uintptr_t reader = _beginthreadex(NULL, 0, read_input, NULL, 0, NULL);
    if (!reader) return 1;
    CloseHandle((HANDLE)reader);
#else
    const int fd = dup(STDOUT_FILENO);
    if (fd < 0 || dup2(STDERR_FILENO, STDOUT_FILENO) < 0 || !(wire = fdopen(fd, "wb"))) return 1;
    pthread_t reader;
    if (pthread_create(&reader, NULL, read_input, NULL)) return 1;
#endif

    const struct command initial = next_command(1);
    if (initial.type != START || (initial.len != 4 && initial.len != 7)) fail("expected a start command");
    BLURAY *bd = bd_init();
    if (!bd) fail("libbluray initialization failed");
    int opened;
    if (!strcmp(argv[1], "blocks"))
        opened = bd_open_stream(bd, NULL, read_blocks);
    else if (!strcmp(argv[1], "vfs"))
        opened = bd_open_files(bd, NULL, open_dir, remote_open);
    else
        opened = bd_open_disc(bd, argv[2], NULL);
    if (!opened) fail("could not open Blu-ray source");
    const BLURAY_DISC_INFO *info = bd_get_disc_info(bd);
    if (!info || !info->bluray_detected || !info->bdj_handled) fail("no usable BD-J runtime or title");
    if (initial.len == 7) {
        char lang[4] = {initial.data[4], initial.data[5], initial.data[6], 0};
        bd_set_player_setting_str(bd, BLURAY_PLAYER_SETTING_MENU_LANG, lang);
        bd_set_player_setting_str(bd, BLURAY_PLAYER_SETTING_AUDIO_LANG, lang);
    }
    bd_register_argb_overlay_proc(bd, NULL, overlay, NULL);
    bd_register_touch_proc(bd, touch_state);
    if (!bd_play_from(bd, get32(initial.data))) fail("could not start Blu-ray title");
    send_frame(READY, NULL, 0);

    uint64_t anchor = monotonic90k(), base = 0, clock = 0;
    uint32_t playlist = UINT32_MAX, title = UINT32_MAX;
    uint64_t duration = 0, last_clock_event = 0, still_until = 0;
    uint32_t chapters = 0;
    unsigned flags = info->top_menu_supported ? 1 : 0;
    unsigned last_menu_controls = UINT32_MAX;
    int running = 1, paused = 0, touch_enabled = 0;
    uint64_t next_touch_snapshot = 0;
    uint8_t ts[6144 * 16];
    while (running) {
        clock = base + (paused ? 0 : monotonic90k()-anchor);
        if (touch_enabled && monotonic90k() >= next_touch_snapshot) {
            next_touch_snapshot = monotonic90k() + 45000;
            bd_touch(bd, (int64_t)clock, -1, 0);
        }
        const struct command cmd = next_command(0);
        switch (cmd.type) {
        case 0: break;
        case START:
            if (cmd.len != 4 || !bd_play_title(bd, get32(cmd.data)))
                fail("could not change Blu-ray title");
            break;
        case KEY: {
            if (cmd.len != 4) fail("invalid key command");
            const uint32_t key = get32(cmd.data);
            if (key == BD_VK_ROOT_MENU || key == BD_VK_POPUP) {
                const unsigned uo = bd_menu_uo_state(bd);
                const int top = key == BD_VK_ROOT_MENU;
                const int masked = uo & (top ? BD_MENU_UO_TOP_MASKED : BD_MENU_UO_POPUP_MASKED);
                const int bdj_popup = !top && (uo & BD_MENU_UO_BDJ);
                const int available = top ? (flags & 1u) : ((flags & 2u) || bdj_popup);
                unsigned status;
                if (masked) {
                    status = MENU_MASKED;
                } else if (!available) {
                    status = MENU_UNAVAILABLE;
                } else {
                    int result = bd_user_input(bd, (int64_t)clock, key);
                    int accepted = bdj_popup ? result == 0 : result > 0;
                    status = accepted ? MENU_DISPATCHED : MENU_REJECTED;
                }
                send_navigation(NAV_MENU_INPUT, title, playlist, (key << 8) | status,
                                clock, duration, chapters, flags);
            } else {
                bd_user_input(bd, (int64_t)clock, key);
            }
            break;
        }
        case TOUCH_ENABLE:
            if (cmd.len != 0) fail("invalid touch enable command");
            touch_enabled = 1;
            break;
        case POINTER: {
            if (cmd.len != 5) fail("invalid pointer command");
            int x = cmd.data[0] | cmd.data[1]<<8, y = cmd.data[2] | cmd.data[3]<<8;
            if (x >= MAX_WIDTH || y >= MAX_HEIGHT) fail("invalid pointer bounds");
            if (cmd.data[4] && touch_enabled) {
                if (bd_touch(bd, (int64_t)clock, x, y) != 0)
                    touch_state(3, NULL, 0);
            } else {
                bd_mouse_select(bd, (int64_t)clock, x, y);
                if (cmd.data[4]) bd_user_input(bd, (int64_t)clock, BD_VK_MOUSE_ACTIVATE);
            }
            break;
        }
        case CLOCK: {
            if (cmd.len != 8) fail("invalid clock command");
            uint64_t tick = get64(cmd.data);
            const int ended = (tick >> 63) != 0;
            tick &= INT64_MAX;
            if (tick >> 33) fail("invalid clock timestamp");
            paused = !ended;
            if (playlist != UINT32_MAX) {
                if (ended && duration > 0) tick = duration - 1;
                bd_seek_time(bd, tick);
                bd_set_rate(bd, paused ? BLURAY_RATE_PAUSED : BLURAY_RATE_NORMAL);
            }
            base = clock = tick;
            anchor = monotonic90k();
            break;
        }
        case RATE:
            if (cmd.len != 1 || cmd.data[0] > 1) fail("invalid rate command");
            paused = !cmd.data[0];
            base = clock;
            anchor = monotonic90k();
            bd_set_rate(bd, paused ? 0 : 90000);
            break;
        case STOP: running = 0; continue;
        case PING: send_frame(PONG, NULL, 0); break;
        default: fail("unexpected sidecar command");
        }

        if (still_until && monotonic90k() >= still_until) {
            bd_read_skip_still(bd);
            still_until = 0;
        }
        bd_set_scr(bd, (int64_t)clock);
        BD_EVENT ev = {0};
        /* Keep TS reads near the clock. Poll authored commands even with
         * media paused or ahead of that clock (an HDMV Top Menu runs a VM). */
        int read_ts = !paused && !still_until &&
                      (playlist == UINT32_MAX || bd_tell_time(bd) <= clock + 9000);
        int read_error = bd_read_ext(bd, ts, read_ts ? sizeof(ts) : 0, &ev) < 0;
        if (!ev.event && playlist != UINT32_MAX && monotonic90k()-last_clock_event >= 90000) {
            ev.event = NAV_CLOCK;
            last_clock_event = monotonic90k();
        }
        do {
            switch (ev.event) {
            case BD_EVENT_TITLE: title = ev.param; break;
            case BD_EVENT_PLAYLIST: {
                still_until = 0;
                playlist = ev.param;
                BLURAY_TITLE_INFO *pi = bd_get_playlist_info(bd, playlist, 0);
                duration = pi ? pi->duration : 0;
                chapters = pi ? pi->chapter_count : 0;
                if (pi) bd_free_title_info(pi);
                break;
            }
            case BD_EVENT_PLAYLIST_STOP:
                still_until = 0;
                playlist = UINT32_MAX;
                duration = chapters = 0;
                break;
            case BD_EVENT_STILL_TIME:
                if (ev.param > 0) still_until = monotonic90k() + (uint64_t)ev.param*90000;
                break;
            case BD_EVENT_POPUP: flags = (flags & ~2u) | (ev.param ? 2 : 0); break;
            case BD_EVENT_MENU: flags = (flags & ~4u) | (ev.param ? 4 : 0); break;
            case BD_EVENT_ERROR:
            case BD_EVENT_ENCRYPTED: fail("libbluray playback error");
            default: break;
            }
            if (ev.event == BD_EVENT_TITLE || ev.event == BD_EVENT_PLAYLIST ||
                ev.event == BD_EVENT_PLAYLIST_STOP || ev.event == BD_EVENT_END_OF_TITLE ||
                ev.event == BD_EVENT_SEEK || ev.event == BD_EVENT_STILL_TIME ||
                ev.event == BD_EVENT_STILL || ev.event == BD_EVENT_PLAYITEM ||
                ev.event == BD_EVENT_MENU || ev.event == BD_EVENT_POPUP || ev.event == NAV_CLOCK) {
                if (ev.event == BD_EVENT_PLAYLIST || ev.event == BD_EVENT_SEEK) {
                    base = ev.event == BD_EVENT_PLAYLIST ? bd_tell_time(bd) : (uint64_t)ev.param*2;
                    anchor = monotonic90k();
                }
                send_navigation(ev.event, title, playlist, ev.param,
                                ev.event == NAV_CLOCK ? clock : bd_tell_time(bd),
                                duration, chapters, flags);
            }
        } while (bd_get_event(bd, &ev));
        unsigned uo = bd_menu_uo_state(bd);
        unsigned controls = (flags & 3u) | ((uo & BD_MENU_UO_BDJ) ? 2u : 0);
        if (uo & BD_MENU_UO_TOP_MASKED) controls |= 8u;
        if (uo & BD_MENU_UO_POPUP_MASKED) controls |= 16u;
        if (controls != last_menu_controls) {
            last_menu_controls = controls;
            send_navigation(NAV_MENU_CONTROLS, title, playlist, 0, clock,
                            duration, chapters, controls);
        }
        if (read_error) fail("libbluray read failed");
#ifdef _WIN32
        Sleep(10);
#else
        const struct timespec interval = {0, 10000000};
        nanosleep(&interval, NULL);
#endif
    }
#ifdef _WIN32
    PROCESS_MEMORY_COUNTERS memory;
    if (GetProcessMemoryInfo(GetCurrentProcess(), &memory, sizeof(memory))) {
        uint8_t peak[8];
        put64(peak, memory.PeakWorkingSetSize);
        send_frame(STATS, peak, sizeof(peak));
    }
#else
    struct rusage usage;
    if (!getrusage(RUSAGE_SELF, &usage)) {
        uint8_t peak[8];
        uint64_t rss = usage.ru_maxrss;
#ifdef __linux__
        rss *= 1024;
#endif
        put64(peak, rss);
        send_frame(STATS, peak, sizeof(peak));
    }
#endif
    bd_close(bd);
    return 0;
}
