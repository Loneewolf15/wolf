/*
 * Wolf Runtime Library
 * Provides core functions that compiled Wolf programs link against.
 * Compiled with: clang -c wolf_runtime.c -o wolf_runtime.o
 *
 * Optional compile-time flags:
 *   -DWOLF_REDIS_ENABLED          link against hiredis for real Redis support
 *   -DWOLF_DB_POSTGRES            use libpq instead of MySQL
 *   -DWOLF_DB_MSSQL               use MSSQL mock driver
 *   -DWOLF_DEBUG                  enable verbose pool/arena logging to stderr
 *   -DWOLF_MAX_CONCURRENT_REQUESTS=N  override default of 1024
 *   -DWOLF_MAX_REQUEST_SIZE=N         override default of 65536
 */

#define _GNU_SOURCE
#define _POSIX_C_SOURCE 200809L

#include "wolf_runtime.h"
#include "wolf_config_runtime.h"
#include "wolf_thread_compat.h"
#include <stdbool.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <ctype.h>
#include <stdarg.h>
#include <strings.h>
#include <time.h>
#include <math.h>
#include <sys/stat.h>
#include <errno.h>
#ifdef _WIN32
#include <process.h>
#include <direct.h>
#else
#include <spawn.h>
#include <sys/wait.h>
#include <unistd.h>
extern char **environ;
#endif

#ifndef WOLF_LOG
#ifdef WOLF_DEBUG
#define WOLF_LOG(...) fprintf(stderr, __VA_ARGS__)
#else
#define WOLF_LOG(...) ((void)0)
#endif
#endif

#ifdef _WIN32
#include <windows.h>

#ifdef _WIN32
static WCHAR* wolf_utf8_to_utf16(const char* utf8) {
    if (!utf8) return NULL;
    int len = MultiByteToWideChar(CP_UTF8, 0, utf8, -1, NULL, 0);
    if (len == 0) return NULL;
    WCHAR* utf16 = (WCHAR*)wolf_req_alloc(len * sizeof(WCHAR));
    MultiByteToWideChar(CP_UTF8, 0, utf8, -1, utf16, len);
    return utf16;
}

static char* wolf_utf16_to_utf8(const WCHAR* utf16) {
    if (!utf16) return NULL;
    int len = WideCharToMultiByte(CP_UTF8, 0, utf16, -1, NULL, 0, NULL, NULL);
    if (len == 0) return NULL;
    char* utf8 = (char*)wolf_req_alloc(len);
    WideCharToMultiByte(CP_UTF8, 0, utf16, -1, utf8, len, NULL, NULL);
    return utf8;
}
#endif
#include <direct.h>
#ifndef S_ISDIR
#define S_ISDIR(mode)  (((mode) & S_IFMT) == S_IFDIR)
#endif
#endif

/* --- Server / OS-dependent headers (stripped on bare-metal targets) --- */
#if !defined(WOLF_FREESTANDING) && !defined(WOLF_COMPILER_TOOL)
#if WOLF_HAS_HTTP_ENGINE
#include <sys/socket.h>
#include <sys/uio.h>
#include <sys/resource.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <arpa/inet.h>
#endif
#if !defined(_WIN32)
#include <unistd.h>
#else
#include <io.h>
#define write _write
#ifndef STDERR_FILENO
#define STDERR_FILENO 2
#endif
#endif
/* Outbound HTTP client (libcurl) is optional.
 * Compile with -DWOLF_HTTP_CLIENT_ENABLED to include the full libcurl-backed
 * implementation. Without this flag, all wolf_http_request / wolf_http_get /
 * wolf_http_post / ... functions are provided as no-op stubs, which:
 *   - reduces binary size by ~500KB (libcurl + TLS symbols)
 *   - removes the libcurl link dependency for server-only or CLI deployments
 *   - still satisfies the LLVM emitter's symbol requirements */
#ifdef WOLF_HTTP_CLIENT_ENABLED
#include <curl/curl.h>
#endif /* WOLF_HTTP_CLIENT_ENABLED */
#endif /* server / OS-dependent headers */



/* ========== HTTP Header Hash Table ========== */
/* O(1) case-insensitive header lookup via open-addressed hash table.
 * 64 slots for max 32 headers — worst-case load factor 0.5.
 * Slot value: index into header_keys/header_vals arrays, or -1 (empty). */
#define WOLF_HEADER_HASH_SLOTS 64

static inline uint32_t wolf_header_hash(const char* key) {
    uint32_t h = 2166136261u; /* FNV-1a offset basis */
    for (const unsigned char* p = (const unsigned char*)key; *p; p++) {
        h ^= (uint8_t)(*p | 0x20); /* cheap ASCII case-fold: A-Z → a-z */
        h *= 16777619u;
    }
    return h;
}

static inline void wolf_header_htab_insert(int8_t* htab, int idx, const char* key) {
    uint32_t h = wolf_header_hash(key);
    for (int i = 0; i < WOLF_HEADER_HASH_SLOTS; i++) {
        int slot = (int)((h + (uint32_t)i) & (WOLF_HEADER_HASH_SLOTS - 1));
        if (htab[slot] < 0) { htab[slot] = (int8_t)idx; return; }
    }
}

static inline const char* wolf_header_htab_get(const int8_t* htab,
                                                char* const* keys,
                                                char* const* vals,
                                                const char* key) {
    uint32_t h = wolf_header_hash(key);
    for (int i = 0; i < WOLF_HEADER_HASH_SLOTS; i++) {
        int slot = (int)((h + (uint32_t)i) & (WOLF_HEADER_HASH_SLOTS - 1));
        int8_t idx = htab[slot];
        if (idx < 0) return "";
        if (strcasecmp(keys[(int)idx], key) == 0) return vals[(int)idx];
    }
    return "";
}

/* ========== Database Configuration & Headers ========== */
#ifndef WOLF_FREESTANDING
#if defined(WOLF_DB_POSTGRES)
#include <libpq-fe.h>
typedef PGconn  WolfDBConn;
typedef PGresult WolfDBRes;
#define WOLF_DB_PING(conn) (PQstatus(conn) == CONNECTION_OK ? 0 : 1)
#define WOLF_DB_CLOSE(conn) PQfinish(conn)
#elif defined(WOLF_DB_MSSQL)
typedef void WolfDBConn;
typedef void WolfDBRes;
#define WOLF_DB_PING(conn) 0
#define WOLF_DB_CLOSE(conn) do {} while(0)
#else
#include <mysql/mysql.h>
typedef MYSQL     WolfDBConn;
typedef MYSQL_RES WolfDBRes;
#define WOLF_DB_PING(conn) mysql_ping(conn)
#define WOLF_DB_CLOSE(conn) mysql_close(conn)
#endif
#endif /* WOLF_FREESTANDING */
#include <time.h>
#include <math.h>

#ifndef WOLF_FREESTANDING
#include <sys/stat.h>
#include <errno.h>
#include <openssl/evp.h>
#include <openssl/hmac.h>
#include <openssl/rand.h>
#include <openssl/rsa.h>
#include <openssl/pem.h>
#include <openssl/err.h>
#include <sodium.h>
#if !defined(WOLF_COMPILER_TOOL)
#include <regex.h>
#endif
#endif /* WOLF_FREESTANDING */

/* ========== Configurable Runtime Limits ========== */
#ifndef WOLF_MAX_CONCURRENT_REQUESTS
#define WOLF_MAX_CONCURRENT_REQUESTS 1024
#endif
#define MAX_CONCURRENT_REQUESTS 512

#ifndef WOLF_MAX_REQUEST_SIZE
#define WOLF_MAX_REQUEST_SIZE 65536
#endif

#ifndef WOLF_DEFINE_MAX
#define WOLF_DEFINE_MAX 256
#endif

/*
 * Graceful Shutdown
 *
 * wolf_shutdown_requested — set to 1 by SIGTERM/SIGINT handler.
 * wolf_active_requests    — in-flight request counter.
 *
 * wolf_http_serve() installs signal handlers and checks the flag
 * after every accept(). When set, it waits until
 * wolf_active_requests == 0, calls wolf_db_pool_destroy(), then
 * exits with code 0.
 */
static int wolf_shutdown_requested = 0;
static volatile sig_atomic_t wolf_active_requests    = 0;
#ifndef WOLF_FREESTANDING
static pthread_mutex_t wolf_drain_mutex = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t  wolf_drain_cond  = PTHREAD_COND_INITIALIZER;
#endif /* WOLF_FREESTANDING */


/* CLI Arguments */
static int    wolf_argc_val = 0;
static char** wolf_argv_val = NULL;

void wolf_init_args(int argc, char** argv) {
    wolf_argc_val = argc;
    wolf_argv_val = argv;
    #ifdef WOLF_DEBUG
    fprintf(stderr, "[WOLF-CLI] Initialized with argc=%d argv=%p\n", argc, (void*)argv);
    if (argc > 0) fprintf(stderr, "[WOLF-CLI] argv[0]=%s\n", argv[0]);
    #endif
}

int64_t wolf_argc(void) {
    return (int64_t)wolf_argc_val;
}

const char* wolf_argv(int64_t index) {
    if (index < 0 || index >= wolf_argc_val) {
        #ifdef WOLF_DEBUG
        fprintf(stderr, "[WOLF-CLI] argv index %ld out of bounds (0-%d)\n", (long)index, wolf_argc_val-1);
        #endif
        return "";
    }
    const char* val = wolf_argv_val[index];
    #ifdef WOLF_DEBUG
    fprintf(stderr, "[WOLF-CLI] argv[%ld] = %s\n", (long)index, val ? val : "NULL");
    #endif
    return val ? val : "";
}

static void wolf_signal_handler(int sig) {
    (void)sig;
    __atomic_store_n(&wolf_shutdown_requested, 1, __ATOMIC_RELEASE);
    /* Write a visible message. write() is async-signal-safe. */
    const char msg[] = "\n[Wolf] Shutdown signal received — draining requests...\n";
    write(STDERR_FILENO, msg, sizeof(msg) - 1);
}

/* Forward declarations */
static __thread int64_t wolf_current_req_id = -1;
static __thread int64_t wolf_current_res_id = -1;  /* -1 = no active HTTP context → use stdout */

#define WOLF_MAX_TRACKED_QUERIES 32
typedef struct {
    char signature[128];
    int count;
    int warned;
} wolf_query_tracker_t;

static __thread wolf_query_tracker_t wolf_query_freq_map[WOLF_MAX_TRACKED_QUERIES];
static __thread int wolf_query_freq_count = 0;
static __thread int wolf_query_count_this_request = 0;

extern __thread const char* wolf_qb_last_error;
void wolf_http_res_write(int64_t res_id, const char* body);
void wolf_http_res_status(int64_t res_id, int64_t status_code);
#if !WOLF_HAS_HTTP_ENGINE
void wolf_http_res_write(int64_t res_id, const char* body) {
    (void)res_id;
    if (body) fputs(body, stdout);
}
void wolf_http_res_status(int64_t res_id, int64_t status_code) {
    (void)res_id;
    (void)status_code;
}
#endif
static char* wolf_base64_encode_bin(const char* data, size_t len);
#if WOLF_HAS_HTTP_ENGINE
const char* wolf_http_req_client_ip(int64_t req_id);
static void free_http_context(int id);
#endif

#define WOLF_HTTP_MAX_HEADERS 32

/* --- Telemetry Forward Declarations --- */
#include <stdatomic.h>
#define WOLF_MAX_METRICS 1024
typedef struct {
	_Atomic(const char*) key_ptr;
	char name[64];
	_Atomic int64_t count;
} wolf_metric_t;
extern wolf_metric_t wolf_metrics_registry[WOLF_MAX_METRICS];

/* --- HTTP / WebSocket Context Types --- */
#if WOLF_HAS_HTTP_ENGINE
#define WOLF_MAX_UPLOADS 8
/* --- Request Tables (Forward Declarations) --- */

typedef struct {
    int    active;
    int    client_fd;
    char*  method;
    char*  path;
    char*  query;
    char*  body;
    char*  header_keys[32];
    char*  header_vals[32];
    int    header_count;
    int8_t header_htab[WOLF_HEADER_HASH_SLOTS]; /* O(1) lookup: -1=empty, else index */
    int    status_code;
    char*  res_header_keys[32];
    char*  res_header_vals[32];
    int    res_header_count;
    char*  res_body;
    wolf_upload_t uploads[WOLF_MAX_UPLOADS];
    int           upload_count;
    int           is_websocket;
    char          client_ip[46]; /* INET6_ADDRSTRLEN */
    char*         ws_key;
    char          ws_key_buf[128]; /* inline storage for engine-transferred WS keys */

    /* WebSocket state for non-blocking poller */
    int           ws_state;       /* 0: header, 1: payload */
    unsigned char ws_header[14];  /* max WS header: 2 base + 8 ext-len + 4 mask */
    int           ws_header_pos;
    int           ws_header_len;
    uint64_t      ws_payload_len;
    char          ws_payload_buf[8192];
    uint64_t      ws_payload_pos;
    unsigned char ws_mask[4];
    int           ws_masked;
    int           ws_opcode;
    int           ws_room_count;
    char*         ws_rooms[8];
    char*         ws_presence_id;
} wolf_http_context_t;

typedef void (*wolf_http_handler_t)(int64_t req_id, int64_t res_id);
typedef void (*wolf_ws_handler_t)(int64_t req_id, const char* message);

static wolf_http_context_t http_contexts[MAX_CONCURRENT_REQUESTS];
static pthread_mutex_t http_mutex = PTHREAD_MUTEX_INITIALIZER;
static wolf_http_handler_t global_wolf_handler    = NULL;
static wolf_ws_handler_t   global_ws_handler      = NULL;
static wolf_ws_handler_t   global_ws_close_handler = NULL;

/* Tag bit to distinguish between core engine IDs and legacy WS IDs */
#define WOLF_ID_TAG_WS (1LL << 62)

/* WOLF_LOG: early definition so WS poller code below can use it before line 751 */
#ifndef WOLF_LOG
  #ifdef WOLF_DEBUG
    #define WOLF_LOG(...) fprintf(stderr, __VA_ARGS__)
  #else
    #define WOLF_LOG(...) ((void)0)
  #endif
#endif

/* ================================================================ *
 * Unified Worker Pool & Task Queue                                 *
 * ================================================================ */

typedef enum {
    WOLF_TASK_EMPTY,
    WOLF_TASK_HTTP,
    WOLF_TASK_WS_EVENT,
    WOLF_TASK_ENGINE_HTTP   /* io_uring engine: handler offloaded to worker pool */
} wolf_task_type_t;

typedef struct {
    wolf_task_type_t type;
    int64_t          id;          /* req_id or context_id */
    char*            payload;     /* WS_EVENT: message; ENGINE_HTTP: WolfConnCtx* */
    void           (*engine_fn)(void* ctx, int worker_id); /* ENGINE_HTTP: handler dispatch fn */
} wolf_task_t;

#include <unistd.h>
static int wolf_get_logical_cpu_count(void) {
    long n = sysconf(_SC_NPROCESSORS_ONLN);
    long cgroup_cpus = -1;
    
#if defined(__linux__)
    FILE* f;
    /* cgroup v2 */
    f = fopen("/sys/fs/cgroup/cpu.max", "r");
    if (f) {
        char max_str[32];
        long period = 100000;
        if (fscanf(f, "%31s %ld", max_str, &period) >= 1) {
            if (strcmp(max_str, "max") != 0) {
                long max_val = atol(max_str);
                cgroup_cpus = (max_val + period - 1) / period;
            }
        }
        fclose(f);
    } else {
        /* cgroup v1 */
        f = fopen("/sys/fs/cgroup/cpu/cpu.cfs_quota_us", "r");
        if (f) {
            long quota = -1;
            if (fscanf(f, "%ld", &quota) == 1 && quota > 0) {
                FILE* fp = fopen("/sys/fs/cgroup/cpu/cpu.cfs_period_us", "r");
                if (fp) {
                    long period = 100000;
                    if (fscanf(fp, "%ld", &period) == 1 && period > 0) {
                        cgroup_cpus = (quota + period - 1) / period;
                    }
                    fclose(fp);
                }
            }
            fclose(f);
        }
    }
    
    if (cgroup_cpus > 0 && cgroup_cpus < n) {
        n = cgroup_cpus;
    }
#endif
    if (n < 1) n = 1;
    return (int)n;
}

static int wolf_auto_thread_count(void) {
#if defined(WOLF_WORKER_THREADS) && WOLF_WORKER_THREADS > 0
    return WOLF_WORKER_THREADS;
#else
    long n = wolf_get_logical_cpu_count();
    
    n = n * 4;
    /* Cap workers dynamically based on allocated CPUs, avoid massive oversubscription */
    if (n < 4) n = 4;
    if (n > 256) n = 256;
    return (int)n;
#endif
}

#if !defined(WOLF_WORKER_THREADS) || WOLF_WORKER_THREADS <= 0
  #define WOLF_THREAD_ARRAY_SIZE 256
#else
  #define WOLF_THREAD_ARRAY_SIZE WOLF_WORKER_THREADS
#endif

/* ================================================================ *
 * Rule 4: Per-Core Lock-Free Ring Queues with Work Stealing        *
 * ================================================================
 *
 * Each worker thread owns one SPSC ring. The accept thread pushes
 * tasks in round-robin using an atomic counter — zero lock contention
 * on the hot path. Workers first pop from their own ring; if empty,
 * they steal one task from a peer ring using a single CAS.
 *
 * Ring invariant: head == tail → empty; (tail-head) == SIZE → full.
 * head/tail are monotonically increasing ints, masked with SIZE-1.
 * ================================================================ */

#include <stdatomic.h>
#include <sched.h>

static pthread_t wolf_worker_pool[WOLF_THREAD_ARRAY_SIZE];
int       wolf_actual_threads = 16;     /* set in wolf_worker_pool_init */

static void* http_worker(void* arg); /* Forward declaration */

/* Worker ID is passed at thread creation */
typedef struct { int wid; } wolf_worker_arg_t;
static wolf_worker_arg_t wolf_worker_args[WOLF_THREAD_ARRAY_SIZE];

static void* wolf_worker_thread_func(void* arg) {
    int wid = ((wolf_worker_arg_t*)arg)->wid;
    fprintf(stderr, "[WOLF-POOL] Worker %d started unconditionally!\n", wid);
#if !defined(WOLF_DB_POSTGRES) && !defined(WOLF_DB_MSSQL)
    mysql_thread_init();
#endif
    fprintf(stderr, "[WOLF-POOL] Worker %d started!\n", wid);

    int spin = 0;
    while (!__atomic_load_n(&wolf_shutdown_requested, __ATOMIC_ACQUIRE)) {
        wolf_task_t task;

        extern int wolf_engine_spsc_pop(int wid, wolf_task_t* out);
        if (wolf_engine_spsc_pop(wid, &task)) {
            spin = 0;
            goto dispatch;
        }



        /* 3. Adaptive idle backoff:
         *   iterations 0–63  : spin (hot — new tasks likely in-flight)
         *   iterations 64–127: sched_yield (yield CPU without sleeping)
         *   iterations 128+  : usleep(50µs) — 20× less latency than old 1ms */
        if (spin < 64) {
            spin++;
        } else if (spin < 128) {
            spin++;
            sched_yield();
        } else {
            usleep(50);
        }
        continue;

dispatch:
        spin = 0;
        if (task.type == WOLF_TASK_HTTP) {
            http_worker((void*)(intptr_t)task.id);
        } else if (task.type == WOLF_TASK_ENGINE_HTTP) {
            /* io_uring engine: run the offloaded handler then post completion */
            if (task.engine_fn) task.engine_fn(task.payload, wid);
        } else if (task.type == WOLF_TASK_WS_EVENT) {
            WOLF_LOG("[WOLF-WS] Worker %d popped WS task fd=%d, payload=%s\n", wid, (int)task.id, task.payload ? (char*)task.payload : "(null)");
            if (global_ws_handler) {
                wolf_req_arena_init();
                int64_t tagged_id = task.id | WOLF_ID_TAG_WS;
                wolf_set_current_context((void*)(intptr_t)tagged_id, (void*)(intptr_t)tagged_id);
                WOLF_LOG("[WOLF-WS] Dispatching to global_ws_handler with tagged ID %p!\n", (void*)tagged_id);
                wolf_closure_t* closure = (wolf_closure_t*)global_ws_handler;
                if (closure && wolf_closure_valid(closure)) {
                    typedef void* (*wolf_closure_fn_t)(void* env, int64_t arg0, void* arg1);
                    wolf_closure_fn_t fn = (wolf_closure_fn_t)closure->fn;
                    fn(closure->env, tagged_id, task.payload);
                }
                wolf_req_arena_flush();
            } else {
                WOLF_LOG("[WOLF-WS] No global_ws_handler assigned!\n");
            }
            if (task.payload) free(task.payload);
        }
    }
#if !defined(WOLF_DB_POSTGRES) && !defined(WOLF_DB_MSSQL)
    mysql_thread_end();
#endif
    return NULL;
}

/* ================================================================ *
 * Server Environment Detection                                     *
 *                                                                  *
 * wolf_is_dedicated_server() — heuristic to determine if Wolf is   *
 * running on dedicated bare-metal vs a shared VPS / container.     *
 *                                                                  *
 * Tests (in order):                                                *
 *   1. CPU steal time delta — any steal → shared host             *
 *   2. SCHED_RR capability probe — containers block RT            *
 *   3. cgroup v1 cpu quota — throttled → containerised            *
 *   4. cgroup v2 cpu.max  — limited → containerised               *
 *                                                                  *
 * Returns 1 = dedicated, 0 = shared / container / unknown.        *
 *                                                                  *
 * Platform notes:                                                  *
 *   Linux  — full detection via /proc/stat + cgroup paths.         *
 *   macOS  — no /proc, returns 0 (conservative: treat as shared).  *
 *   Windows — no POSIX sched, returns 0 (conservative).           *
 *   WOLF_FREESTANDING — returns 0 (bare-metal has no OS env).     *
 * ================================================================ */

#if defined(__linux__) && !defined(WOLF_FREESTANDING)

/* Read total CPU steal jiffies from /proc/stat line 1 */
static long long wolf_read_steal_time(void) {
    FILE* f = fopen("/proc/stat", "r");
    if (!f) return 0;
    char line[256];
    if (!fgets(line, sizeof(line), f)) { fclose(f); return 0; }
    fclose(f);
    long long user, nice, system, idle, iowait, irq, softirq, steal;
    steal = 0;
    /* steal is the 8th field; earlier kernels may omit it — default 0 */
    sscanf(line, "cpu %lld %lld %lld %lld %lld %lld %lld %lld",
           &user, &nice, &system, &idle, &iowait, &irq, &softirq, &steal);
    return steal;
}

static int wolf_is_dedicated_server(void) {
    /* --- Test 1: steal time (most reliable signal) --- */
    /* Sample twice 100 ms apart; any steal δ means shared host */
    long long s1 = wolf_read_steal_time();
    usleep(100000);
    long long s2 = wolf_read_steal_time();
    if ((s2 - s1) > 0) return 0; /* neighbour noise detected */

    /* --- Test 2: RT scheduling capability probe --- */
    /* Containers and unprivileged processes cannot set SCHED_RR */
    struct sched_param sp_probe = { .sched_priority = 1 };
    int rc = pthread_setschedparam(pthread_self(), SCHED_RR, &sp_probe);
    if (rc != 0) return 0; /* RT blocked → shared / unprivileged */
    /* Restore to normal */
    sp_probe.sched_priority = 0;
    pthread_setschedparam(pthread_self(), SCHED_OTHER, &sp_probe);

    /* --- Test 3: cgroup v1 cpu quota --- */
    FILE* f = fopen("/sys/fs/cgroup/cpu/cpu.cfs_quota_us", "r");
    if (f) {
        long long quota = -1;
        fscanf(f, "%lld", &quota);
        fclose(f);
        if (quota > 0) return 0; /* throttled container */
    }

    /* --- Test 4: cgroup v2 cpu.max --- */
    f = fopen("/sys/fs/cgroup/cpu.max", "r");
    if (f) {
        char quota_str[32] = {0};
        char period_str[32] = {0};
        fscanf(f, "%31s %31s", quota_str, period_str);
        fclose(f);
        /* "max" means unlimited; anything else is a CPU limit */
        if (strcmp(quota_str, "max") != 0) return 0;
    }

    return 1; /* All tests passed — dedicated server */
}

#else /* !__linux__ || WOLF_FREESTANDING */

/* Conservative fallback: on macOS, Windows, and freestanding targets          *
 * we cannot inspect /proc or cgroups, so we assume shared / unknown.          *
 * This is safe: it means affinity + RT scheduling are simply not applied.     */
static int wolf_is_dedicated_server(void) { return 0; }

#endif /* __linux__ && !WOLF_FREESTANDING */

static void wolf_worker_pool_init(void) {
    wolf_actual_threads = wolf_auto_thread_count();
    /* Initialize queues and mutexes */
    fprintf(stderr,
            "[WOLF-POOL] Spawning %d worker threads (lock-free per-core queues + work-stealing)...\n",
            wolf_actual_threads);
    for (int i = 0; i < wolf_actual_threads; i++) {
        wolf_worker_args[i].wid = i;
        int rc = pthread_create(&wolf_worker_pool[i], NULL, wolf_worker_thread_func,
                       &wolf_worker_args[i]);
        if (rc != 0) fprintf(stderr, "pthread_create failed: %d\n", rc);
    }

#ifndef WOLF_FREESTANDING
    /* --- Scheduler tuning (only on dedicated servers) --- */
    /* wolf_is_dedicated_server() returns 0 on: shared VPS, containers,        *
     * macOS, Windows, and any freestanding target. Entirely safe to skip.    */
    int dedicated = wolf_is_dedicated_server();
    if (dedicated) {
        fprintf(stderr, "[WOLF-POOL] Dedicated server detected — applying CPU affinity + RT scheduling.\n");
    } else {
        fprintf(stderr, "[WOLF-POOL] Shared/container/macOS/Windows mode — skipping affinity + RT.\n");
    }

    if (dedicated) {
        int nprocs = wolf_actual_threads; /* pin thread i → core i % nprocs */
#if defined(_SC_NPROCESSORS_ONLN)
        long online = sysconf(_SC_NPROCESSORS_ONLN);
        if (online > 0) nprocs = (int)online;
#endif
        for (int i = 0; i < wolf_actual_threads; i++) {
#if defined(__linux__)
            /* CPU affinity — Linux-only (cpu_set_t / pthread_setaffinity_np) */
            cpu_set_t cpuset;
            CPU_ZERO(&cpuset);
            CPU_SET(i % nprocs, &cpuset);
            int aff_rc = pthread_setaffinity_np(wolf_worker_pool[i],
                                                sizeof(cpu_set_t), &cpuset);
            if (aff_rc != 0) {
                fprintf(stderr,
                        "[WOLF-POOL] Warning: pthread_setaffinity_np failed for thread %d (rc=%d)\n",
                        i, aff_rc);
            }
#endif /* __linux__ */

            /* RT round-robin scheduling — POSIX (requires CAP_SYS_NICE on Linux,
             * SCHED_RR exists on macOS too but wolf_is_dedicated_server()=0 there
             * so this block is never reached on macOS without an explicit override) */
            struct sched_param sp = { .sched_priority = 10 };
            int sched_rc = pthread_setschedparam(wolf_worker_pool[i], SCHED_RR, &sp);
            if (sched_rc != 0) {
                fprintf(stderr,
                        "[WOLF-POOL] RT scheduling not available (no CAP_SYS_NICE?) — continuing without.\n");
                break; /* Don't spam for every thread */
            }
        }
    }
#endif /* WOLF_FREESTANDING */

    fprintf(stderr, "[WOLF-POOL] Pool ready (%d threads).\n", wolf_actual_threads);
}

void wolf_worker_pool_destroy(void) {
    __atomic_store_n(&wolf_shutdown_requested, 1, __ATOMIC_RELEASE);
    fprintf(stderr, "[WOLF-POOL] Waiting for %d worker threads to exit...\n", wolf_actual_threads);
    for (int i = 0; i < wolf_actual_threads; i++) {
        if (wolf_worker_pool[i] != 0) {
            pthread_join(wolf_worker_pool[i], NULL);
            wolf_worker_pool[i] = 0;
        }
    }
    fprintf(stderr, "[WOLF-POOL] All worker threads exited.\n");
}
#endif /* WOLF_FREESTANDING */

/* --- Multi-platform Poller (epoll / kqueue / poll) --- */
#if WOLF_HAS_HTTP_ENGINE
#if defined(__linux__)
#include <sys/epoll.h>
#define WOLF_USE_EPOLL
#elif defined(__APPLE__)
#include <sys/event.h>
#define WOLF_USE_KQUEUE
#else
#include <poll.h>
#define WOLF_USE_POLL
#endif
#include <fcntl.h>

static int wolf_ws_poller_fd = -1;
static pthread_t wolf_ws_poller_thread_id;

static void wolf_ws_poller_init(void) {
#ifdef WOLF_USE_EPOLL
    wolf_ws_poller_fd = epoll_create1(0);
#elif defined(WOLF_USE_KQUEUE)
    wolf_ws_poller_fd = kqueue();
#endif
#ifdef WOLF_DEBUG
    fprintf(stderr, "[WOLF-WS] Poller initialized\n");
#endif
}

static void wolf_ws_poller_add(int fd, int id) {
    fprintf(stderr, "[WOLF-WS] poller_add called fd=%d id=%d\n", fd, id);
    if (wolf_ws_poller_fd < 0) {
        fprintf(stderr, "[WOLF-WS] poller_fd is invalid! skipping epoll_ctl\n");
        return;
    }
    /* Set non-blocking */
    int flags = fcntl(fd, F_GETFL, 0);
    fcntl(fd, F_SETFL, flags | O_NONBLOCK);

#ifdef WOLF_USE_EPOLL
    struct epoll_event ev;
    ev.events = EPOLLIN;
    ev.data.u64 = (uint64_t)id;
    int rc = epoll_ctl(wolf_ws_poller_fd, EPOLL_CTL_ADD, fd, &ev);
    fprintf(stderr, "[WOLF-WS] epoll_ctl ADD fd=%d id=%d rc=%d\n", fd, id, rc);
#elif defined(WOLF_USE_KQUEUE)
    struct kevent ev;
    EV_SET(&ev, fd, EVFILT_READ, EV_ADD | EV_ENABLE, 0, 0, (void*)(intptr_t)id);
    kevent(wolf_ws_poller_fd, &ev, 1, NULL, 0, NULL);
#elif defined(WOLF_USE_POLL)
    /* poll() doesn't use a persistent fd, we'll manage it in the thread loop */
    (void)id;
#endif
}

static void wolf_ws_handle_read_event(int id); /* Forward ref */

static void* wolf_ws_poller_thread_func(void* arg) {
    (void)arg;
    #ifdef WOLF_USE_EPOLL
    struct epoll_event events[64];
    while (!__atomic_load_n(&wolf_shutdown_requested, __ATOMIC_ACQUIRE)) {
        int n = epoll_wait(wolf_ws_poller_fd, events, 64, 100);
        if (n > 0) fprintf(stderr, "[WOLF-POLLER] epoll fired n=%d\n", n);
        for (int i = 0; i < n; i++) {
            fprintf(stderr, "[WOLF-POLLER] handling event ID=%d\n", (int)events[i].data.u64);
            wolf_ws_handle_read_event((int)events[i].data.u64);
        }
    }
    #elif defined(WOLF_USE_KQUEUE)
    struct kevent events[64];
    struct timespec timeout = {1, 0};
    while (!__atomic_load_n(&wolf_shutdown_requested, __ATOMIC_ACQUIRE)) {
        int n = kevent(wolf_ws_poller_fd, NULL, 0, events, 64, &timeout);
        for (int i = 0; i < n; i++) {
            wolf_ws_handle_read_event((int)(intptr_t)events[i].udata);
        }
    }
    #elif defined(WOLF_USE_POLL)
    struct pollfd fds[MAX_CONCURRENT_REQUESTS];
    int ids[MAX_CONCURRENT_REQUESTS];
    while (!__atomic_load_n(&wolf_shutdown_requested, __ATOMIC_ACQUIRE)) {
        int count = 0;
        pthread_mutex_lock(&http_mutex);
        for (int i = 0; i < MAX_CONCURRENT_REQUESTS; i++) {
            if (http_contexts[i].active && http_contexts[i].is_websocket && http_contexts[i].client_fd > 0) {
                fds[count].fd = http_contexts[i].client_fd;
                fds[count].events = POLLIN;
                ids[count] = i;
                count++;
            }
        }
        pthread_mutex_unlock(&http_mutex);
        
        if (count == 0) { usleep(100000); continue; }

        int n = poll(fds, count, 1000);
        if (n > 0) {
            for (int i = 0; i < count; i++) {
                if (fds[i].revents & POLLIN) {
                    wolf_ws_handle_read_event(ids[i]);
                }
            }
        }
    }
    #endif
    return NULL;
}

static void wolf_ws_handle_read_event(int id) {
    if (id < 0 || id >= MAX_CONCURRENT_REQUESTS) return;
    wolf_http_context_t* ctx = &http_contexts[id];
    int fd = ctx->client_fd;

    if (ctx->ws_state == 0) { /* Reading Header */
        if (ctx->ws_header_len == 0) ctx->ws_header_len = 2; /* Min header */
        while (ctx->ws_header_pos < ctx->ws_header_len) {
            ssize_t r = read(fd, ctx->ws_header + ctx->ws_header_pos, ctx->ws_header_len - ctx->ws_header_pos);
            if (r <= 0) {
                if (r < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) return;
                goto close_ws; /* Error or EOF */
            }
            ctx->ws_header_pos += r;
        }

        /* Parse first 2 bytes */
        if (ctx->ws_header_pos >= 2 && ctx->ws_header_len == 2) {
            ctx->ws_opcode = ctx->ws_header[0] & 0x0F;
            ctx->ws_masked = (ctx->ws_header[1] & 0x80) != 0;
            ctx->ws_payload_len = ctx->ws_header[1] & 0x7F;

            if (ctx->ws_payload_len == 126) ctx->ws_header_len = 4;
            else if (ctx->ws_payload_len == 127) ctx->ws_header_len = 10;
            
            if (ctx->ws_masked) ctx->ws_header_len += 4;
            
            /* If header is now longer, keep reading */
            if (ctx->ws_header_pos < ctx->ws_header_len) return;
        }

        /* Header fully read */
        if (ctx->ws_header_pos == ctx->ws_header_len) {
            int pos = 2;
            if (ctx->ws_payload_len == 126) {
                ctx->ws_payload_len = (ctx->ws_header[2] << 8) | ctx->ws_header[3];
                pos = 4;
            } else if (ctx->ws_payload_len == 127) {
                ctx->ws_payload_len = 0;
                for (int i = 0; i < 8; i++) ctx->ws_payload_len = (ctx->ws_payload_len << 8) | ctx->ws_header[2+i];
                pos = 10;
            }
            if (ctx->ws_masked) {
                memcpy(ctx->ws_mask, ctx->ws_header + pos, 4);
            }
            
            if (ctx->ws_payload_len >= sizeof(ctx->ws_payload_buf)) goto close_ws; /* 8KB safety limit */
            
            ctx->ws_payload_pos = 0;
            ctx->ws_state = 1; /* Switch to payload */
        }
    }

    if (ctx->ws_state == 1) { /* Reading Payload */
        while (ctx->ws_payload_pos < ctx->ws_payload_len) {
            ssize_t r = read(fd, ctx->ws_payload_buf + ctx->ws_payload_pos, ctx->ws_payload_len - ctx->ws_payload_pos);
            if (r <= 0) {
                if (r < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) return;
                goto close_ws;
            }
            ctx->ws_payload_pos += r;
        }

        /* Payload fully read */
        if (ctx->ws_masked) {
            for (size_t i = 0; i < ctx->ws_payload_len; i++) ctx->ws_payload_buf[i] ^= ctx->ws_mask[i % 4];
        }
        ctx->ws_payload_buf[ctx->ws_payload_len] = '\0';

        if (ctx->ws_opcode == 0x08) goto close_ws; /* Close frame */

        /* Ping frame — respond with pong immediately */
        if (ctx->ws_opcode == 0x09) {
            unsigned char pong[2] = {0x8A, 0x00};
            write(fd, pong, 2);
            ctx->ws_state      = 0;
            ctx->ws_header_pos = 0;
            ctx->ws_header_len = 2;
            return;
        }

        if (ctx->ws_opcode == 0x01) { /* Text frame */
            /* Call the handler synchronously in the poller thread.
             * This eliminates the strdup race: ws_payload_buf is a static
             * per-context array, so no cross-thread ownership handoff is needed.
             * The handler completes before the next epoll_wait iteration. */
            if (global_ws_handler) {
                wolf_req_arena_init();
                int64_t tagged_id = (int64_t)id | WOLF_ID_TAG_WS;
                wolf_set_current_context((void*)(intptr_t)tagged_id, (void*)(intptr_t)tagged_id);
                wolf_closure_t* closure = (wolf_closure_t*)global_ws_handler;
                if (closure && wolf_closure_valid(closure)) {
                    typedef void* (*wolf_closure_fn_t)(void* env, int64_t arg0, void* arg1);
                    wolf_closure_fn_t fn = (wolf_closure_fn_t)closure->fn;
                    fn(closure->env, tagged_id, ctx->ws_payload_buf);
                }
                wolf_req_arena_flush();
            }
        }

        /* Reset for next frame */
        ctx->ws_state      = 0;
        ctx->ws_header_pos = 0;
        ctx->ws_header_len = 2;
        ctx->ws_payload_len = 0;
        ctx->ws_payload_pos = 0;
    }
    return;

close_ws:
    if (global_ws_close_handler) {
        wolf_req_arena_init();
        wolf_set_current_context((void*)(intptr_t)id, (void*)(intptr_t)id);
        wolf_closure_t* closure = (wolf_closure_t*)global_ws_close_handler;
        if (closure && wolf_closure_valid(closure)) {
            typedef void* (*wolf_closure_fn_t)(void* env, int64_t arg0, void* arg1);
            wolf_closure_fn_t fn = (wolf_closure_fn_t)closure->fn;
            fn(closure->env, (int64_t)id, "close");
        }
        wolf_req_arena_flush();
    }
    /* Remove fd from the WS poller before closing to prevent stale events. */
#ifdef WOLF_USE_EPOLL
    epoll_ctl(wolf_ws_poller_fd, EPOLL_CTL_DEL, fd, NULL);
#elif defined(WOLF_USE_KQUEUE)
    { struct kevent _ev; EV_SET(&_ev, fd, EVFILT_READ, EV_DELETE, 0, 0, NULL);
      kevent(wolf_ws_poller_fd, &_ev, 1, NULL, 0, NULL); }
#endif
    close(fd);
    free_http_context(id);
}

static void wolf_ws_poller_start(void) {
    pthread_create(&wolf_ws_poller_thread_id, NULL, wolf_ws_poller_thread_func, NULL);
    pthread_detach(wolf_ws_poller_thread_id);
}
#endif /* WOLF_FREESTANDING */


/* ================================================================ *
 * Per-Request Memory Arena                                         *
 *                                                                  *
 * All allocations that should live exactly as long as one HTTP     *
 * request register themselves here via wolf_req_alloc() /          *
 * wolf_req_strdup(). At end of request, wolf_req_arena_flush()     *
 * frees everything in O(n) — one call, no leaks.                  *
 *                                                                  *
 * Thread-safe: each worker thread has its own arena (__thread).   *
 *                                                                  *
 * IMPORTANT: wolf_req_strdup / wolf_req_alloc must ONLY be used   *
 * for data that lives for the duration of a single request.       *
 * Application-lifetime data (wolf_defines, pool credentials)      *
 * must use plain malloc / strdup instead.                         *
 * ================================================================ */

#define WOLF_ARENA_CHUNK 256

typedef struct WolfReqArena {
    void   **ptrs;
    int      count;
    int      cap;
    int      active;
    atomic_int refcount;
} WolfReqArena;

static __thread WolfReqArena* current_req_arena = NULL;

void wolf_req_arena_init(void) {
    if (!current_req_arena) {
        current_req_arena = (WolfReqArena*)malloc(sizeof(WolfReqArena));
        current_req_arena->ptrs = NULL;
        current_req_arena->count = 0;
        current_req_arena->cap = 0;
    }
    current_req_arena->count  = 0;
    current_req_arena->active = 1;
    atomic_store_explicit(&current_req_arena->refcount, 1, memory_order_relaxed);
    
    /* BUG-052: Clear QB last error on new request */
    wolf_qb_last_error = NULL;
}

void wolf_req_arena_ref(void) {
    if (current_req_arena) {
        atomic_fetch_add_explicit(&current_req_arena->refcount, 1, memory_order_seq_cst);
    }
}

static void free_req_arena(WolfReqArena* arena) {
    if (!arena) return;
    for (int i = 0; i < arena->count; i++) {
        if (arena->ptrs[i]) {
            free(arena->ptrs[i]);
            arena->ptrs[i] = NULL;
        }
    }
    arena->count = 0;
    arena->active = 0;
}

void* wolf_req_alloc_register(void* ptr) {
    if (!ptr || !current_req_arena || !current_req_arena->active) return ptr;
    if (current_req_arena->count >= current_req_arena->cap) {
        int      new_cap   = current_req_arena->cap + WOLF_ARENA_CHUNK;
        void**   new_ptrs  = realloc(current_req_arena->ptrs, new_cap * sizeof(void*));
        if (!new_ptrs) {
            if (ptr) free(ptr);
            return NULL;
        }
        current_req_arena->ptrs = new_ptrs;
        current_req_arena->cap  = new_cap;
    }
    current_req_arena->ptrs[current_req_arena->count++] = ptr;
    return ptr;
}

/* Helper for resizing safely within the request arena.
 * Since we do not store metadata size block easily, we'll manually implement reallocation
 * explicitly where needed. For things like simple string reallocs in json decoder,
 * we can just pass the old_size.
 */
void* wolf_req_realloc(void* old_ptr, size_t old_size, size_t new_size) {
    if (!old_ptr) return wolf_req_alloc(new_size);
    if (new_size == 0) return NULL;
    void* new_ptr = wolf_req_alloc(new_size);
    if (new_ptr) {
        memcpy(new_ptr, old_ptr, old_size < new_size ? old_size : new_size);
    }
    return new_ptr;
}

static inline char* json_decode_realloc(char* old, size_t old_sz, size_t new_sz) {
    return (char*)wolf_req_realloc(old, old_sz, new_sz);
}

/* Fix #9: Thread-local OOM flag — set instead of calling pthread_exit.
 * The worker loop checks this after request dispatch and performs cleanup
 * (arena flush, arena reset, pool slot return) before returning 503.
 * This prevents DB pool slot leaks under memory pressure. */
static __thread int wolf_req_oom = 0;

void wolf_req_oom_clear(void) { wolf_req_oom = 0; }

void wolf_panic_oom(void) {
#if defined(WOLF_MCU_MODE)
    wolf_mcu_panic("OOM");
#else
#if WOLF_HAS_HTTP_ENGINE
    extern __thread void* wolf_active_ctx;
    if (wolf_active_ctx) {
        extern void wolf_engine_longjmp_oom(void);
        wolf_engine_longjmp_oom();
    }
#endif
    fprintf(stderr, "[WOLF-PANIC] Uncaught Out Of Memory exception.\n");
    abort();
#endif
}
int  wolf_req_oom_check(void) { return wolf_req_oom; }

void* wolf_req_alloc(size_t sz) {
    void* p = malloc(sz);
    if (!p) {
        /* OOM guard — always log to stderr (safe on all platforms) */
        fprintf(stderr, "[WOLF] OOM in request arena (requested %zu bytes)\n", sz);
#if WOLF_HAS_HTTP_ENGINE
        /* Fix #9: set OOM flag instead of pthread_exit.
         * pthread_exit skips arena cleanup and leaks DB pool slots permanently.
         * The worker loop checks wolf_req_oom_check() after dispatch and
         * handles 503 + cleanup without dropping locks or pool slots. */
        wolf_req_oom = 1;
#endif
        return NULL;
    }
    memset(p, 0, sz);
    return wolf_req_alloc_register(p);
}

char* wolf_req_strdup(const char* s) {
    if (!s) return NULL;
    char* p = strdup(s);
    if (!p) {
        fprintf(stderr, "[WOLF] OOM in wolf_req_strdup\n");
#if WOLF_HAS_HTTP_ENGINE
        /* Fix #9: flag instead of pthread_exit */
        wolf_req_oom = 1;
#endif
        return NULL;
    }
    return (char*)wolf_req_alloc_register(p);
}

void wolf_req_arena_flush(void) {
    if (!current_req_arena) return;
    current_req_arena->active = 0;
    
    if (atomic_fetch_sub_explicit(&current_req_arena->refcount, 1, memory_order_seq_cst) == 1) {
        free_req_arena(current_req_arena);
    } else {
        /* Detached tasks are still using this arena. Detach it from the thread 
         * so the next request gets a fresh arena instead of overwriting this one. */
        current_req_arena = NULL;
    }
}

void* wolf_req_arena_get_current(void) {
    return current_req_arena;
}

void wolf_req_arena_unref_task(void* arena_ptr) {
    WolfReqArena* arena = (WolfReqArena*)arena_ptr;
    if (!arena) return;
    if (atomic_fetch_sub_explicit(&arena->refcount, 1, memory_order_seq_cst) == 1) {
        free_req_arena(arena);
        if (arena->ptrs) free(arena->ptrs);
        free(arena);
    }
}

#ifndef WOLF_FREESTANDING
#ifdef WOLF_HTTP_CLIENT_ENABLED
static int wolf_curl_inited = 0;
static void wolf_ensure_curl(void) {
    if (!wolf_curl_inited) {
                curl_global_init(CURL_GLOBAL_DEFAULT);
        wolf_curl_inited = 1;
    }
}

/* ================================================================ *
 * HTTP Client (libcurl)                                            *
 * ================================================================ */

typedef struct {
    char*  data;
    size_t size;
} WolfHTTPClientResult;

static size_t wolf_http_client_write_cb(void* contents, size_t size, size_t nmemb, void* userp) {
    size_t realsize = size * nmemb;
    WolfHTTPClientResult* res = (WolfHTTPClientResult*)userp;

    char* ptr = realloc(res->data, res->size + realsize + 1);
    if (!ptr) return 0;

    res->data = ptr;
    memcpy(&(res->data[res->size]), contents, realsize);
    res->size += realsize;
    res->data[res->size] = 0;

    return realsize;
}
#endif /* WOLF_HTTP_CLIENT_ENABLED */
#endif /* WOLF_FREESTANDING */



/* ========== Print ========== */

void wolf_print_str(const char* s) {
    if (!s) return;
    if (wolf_current_res_id >= 0) {
        wolf_http_res_write(wolf_current_res_id, s);
    } else {
        printf("%s", s);
    }
}

void wolf_print_int(int64_t n) {
    printf("%lld", (long long)n);
}

void wolf_print_float(double f) {
    char buf[64];
    snprintf(buf, sizeof(buf), "%g", f);
    printf("%s", buf);
}

void wolf_print_bool(int b) {
    printf("%s", b ? "true" : "false");
}

void wolf_print_nil(void) {
    printf("nil");
}

void wolf_println(void) {
    if (wolf_current_res_id < 0) {
        printf("\n");
        fflush(stdout);
    }
}

/* --- Output & Display (Wolf Way) --- */

void wolf_say(const char* s) {
    if (!s) return;
    if (wolf_current_res_id >= 0) {
        wolf_http_res_write(wolf_current_res_id, s);
        wolf_http_res_write(wolf_current_res_id, "\n");
    } else {
        printf("%s\n", s);
    }
}

void wolf_show(void* variable) {
    if (wolf_current_res_id >= 0) {
        if (variable) {
            char buf[32];
            snprintf(buf, sizeof(buf), "%p", variable);
            wolf_http_res_write(wolf_current_res_id, buf);
        } else {
            wolf_http_res_write(wolf_current_res_id, "nil");
        }
    } else {
        if (variable) printf("%p\n", variable);
        else printf("nil\n");
    }
}

void wolf_inspect(void* variable) {
    if (wolf_current_res_id >= 0) {
        char buf[64];
        if (variable) snprintf(buf, sizeof(buf), "[ptr] %p", variable);
        else snprintf(buf, sizeof(buf), "[nil] null");
        wolf_http_res_write(wolf_current_res_id, buf);
    } else {
        if (variable) printf("[ptr] %p\n", variable);
        else printf("[nil] null\n");
    }
}

/* ========== String Operations ========== */

static const char* wolf_value_unwrap_string(void* val);

const char* wolf_string_concat(const char* a, const char* b) {
    a = wolf_value_unwrap_string((void*)a);
    b = wolf_value_unwrap_string((void*)b);
    size_t la = strlen(a);
    size_t lb = strlen(b);
    char* result = (char*)wolf_req_alloc(la + lb + 1);
    memcpy(result, a, la);
    memcpy(result + la, b, lb);
    result[la + lb] = '\0';
    return result;
}

int64_t wolf_strings_length(const char* s) {
    if (!s) return 0;
    return (int64_t)strlen(s);
}

const char* wolf_string_upper(const char* s) {
    if (!s) return "";
    size_t len = strlen(s);
    char* result = (char*)wolf_req_alloc(len + 1);
    for (size_t i = 0; i < len; i++)
        result[i] = (char)toupper((unsigned char)s[i]);
    result[len] = '\0';
    return result;
}

const char* wolf_string_lower(const char* s) {
    if (!s) return "";
    size_t len = strlen(s);
    char* result = (char*)wolf_req_alloc(len + 1);
    for (size_t i = 0; i < len; i++)
        result[i] = (char)tolower((unsigned char)s[i]);
    result[len] = '\0';
    return result;
}

const char* wolf_string_trim(const char* s) {
    if (!s) return "";
    while (*s && isspace((unsigned char)*s)) s++;
    size_t len = strlen(s);
    while (len > 0 && isspace((unsigned char)s[len - 1])) len--;
    char* result = (char*)wolf_req_alloc(len + 1);
    memcpy(result, s, len);
    result[len] = '\0';
    return result;
}

/* ========== Math Operations ========== */
#if !defined(WOLF_MCU_MODE)

double wolf_math_abs(double v)    { return v < 0 ? -v : v; }
double wolf_math_ceil(double v)   { int64_t i = (int64_t)v; return (v > i) ? (double)(i+1) : (double)i; }
double wolf_math_floor(double v)  { int64_t i = (int64_t)v; return (v < i) ? (double)(i-1) : (double)i; }
double wolf_math_max(double a, double b) { return a > b ? a : b; }
double wolf_math_min(double a, double b) { return a < b ? a : b; }
int64_t wolf_math_random(int64_t min, int64_t max) {
    srand((unsigned int)(time(NULL)));
    return min + rand() % ((max + 1) - min);
}

double wolf_math_sin(double v)   { return sin(v); }
double wolf_math_cos(double v)   { return cos(v); }
double wolf_math_tan(double v)   { return tan(v); }
double wolf_math_asin(double v)  { return asin(v); }
double wolf_math_acos(double v)  { return acos(v); }
double wolf_math_atan(double v)  { return atan(v); }
double wolf_math_atan2(double y, double x) { return atan2(y, x); }

double wolf_math_sqrt(double v)               { return sqrt(v); }
double wolf_math_pow(double base, double exp_val) { return pow(base, exp_val); }
double wolf_math_log(double v)                { return log(v); }
double wolf_math_log10(double v)              { return log10(v); }
double wolf_math_exp(double v)                { return exp(v); }

double wolf_math_round(double v, int64_t precision) {
    double p = pow(10.0, (double)precision);
    return round(v * p) / p;
}
double wolf_math_fmod(double a, double b)     { return fmod(a, b); }
double wolf_math_pi(void)                     { return 3.14159265358979323846; }

#endif /* !WOLF_MCU_MODE */

const char* wolf_number_format(double number, int64_t decimals,
                               const char* dec_point, const char* thousands_sep) {
    if (!dec_point) dec_point = ".";
    if (!thousands_sep) thousands_sep = ",";

    char fmt[32];
    snprintf(fmt, sizeof(fmt), "%%.%lldf", (long long)decimals);
    char raw[128];
    snprintf(raw, sizeof(raw), fmt, number < 0 ? -number : number);

    char* dot = strchr(raw, '.');
    int int_len = dot ? (int)(dot - raw) : (int)strlen(raw);

    int commas = (int_len - 1) / 3;
    int result_len = (number < 0 ? 1 : 0) + int_len + commas
                   + (dot ? (int)strlen(dec_point) + (int)strlen(dot + 1) : 0) + 1;
    char* result = (char*)wolf_req_alloc(result_len + 16);
    char* p = result;

    if (number < 0) *p++ = '-';

    int sep_len = (int)strlen(thousands_sep);
    for (int i = 0; i < int_len; i++) {
        *p++ = raw[i];
        int remaining = int_len - i - 1;
        if (remaining > 0 && remaining % 3 == 0) {
            for (int s = 0; s < sep_len; s++) *p++ = thousands_sep[s];
        }
    }
    if (dot && decimals > 0) {
        int dp_len = (int)strlen(dec_point);
        for (int s = 0; s < dp_len; s++) *p++ = dec_point[s];
        char* frac = dot + 1;
        for (int i = 0; i < (int)decimals && frac[i]; i++) *p++ = frac[i];
    }
    *p = '\0';
    return result;
}

/* ========== Time & System ========== */

int64_t wolf_time_now(void) { return (int64_t)time(NULL); }

const char* wolf_env_get(const char* key, const char* def_val) {
    const char* val = getenv(key);
    return val ? val : (def_val ? def_val : "");
}

int wolf_env_has(const char* key) {
    return getenv(key) != NULL ? 1 : 0;
}

const char* wolf_sys_getenv(const char* key) {
    return wolf_env_get(key, "");
}

const char* wolf_os_exec(const char* command) {
    if (!command) return wolf_req_strdup("");
#ifndef WOLF_FREESTANDING
    FILE* fp = popen(command, "r");
    if (!fp) return wolf_req_strdup("");
    
    size_t cap = 1024;
    size_t len = 0;
    char* out = (char*)wolf_req_alloc(cap);
    if (!out) {
        pclose(fp);
        return wolf_req_strdup("");
    }
    
    char buf[1024];
    while (fgets(buf, sizeof(buf), fp) != NULL) {
        size_t l = strlen(buf);
        if (len + l >= cap) {
            size_t new_cap = cap * 2;
            if (new_cap < len + l + 1) new_cap = len + l + 1;
            out = (char*)wolf_req_realloc(out, cap, new_cap);
            if (!out) {
                pclose(fp);
                return wolf_req_strdup("");
            }
            cap = new_cap;
        }
        memcpy(out + len, buf, l);
        len += l;
    }
    out[len] = '\0';
    pclose(fp);
    return out;
#else
    return wolf_req_strdup("");
#endif
}

const char* wolf_time_date(const char* format, int64_t timestamp) {
    time_t rawtime = (time_t)timestamp;
    struct tm *info = localtime(&rawtime);
    char* buf = (char*)wolf_req_alloc(256);
    strftime(buf, 256, format, info);
    return buf;
}

void wolf_system_sleep(int64_t seconds) {
    struct timespec req = { (time_t)seconds, 0 };
    struct timespec rem;
    while (nanosleep(&req, &rem) == -1 && errno == EINTR) {
        req = rem;
    }
}
void wolf_system_exit(int64_t code)     { exit((int)code); }
void wolf_system_die(const char* message) {
    if (message) printf("%s\n", message);
    exit(1);
}

/* ========== Sessions ========== */

void wolf_session_begin(void) {}
void wolf_session_set(const char* key, const char* value) { (void)key; (void)value; }
const char* wolf_session_get(const char* key) { (void)key; return ""; }
void wolf_session_end(void) {}

/* ========== Define System (PHP-style constants) ==========
 *
 * FIX: Use plain strdup() here — NOT wolf_req_strdup().
 * wolf_defines must persist for the entire process lifetime.
 * wolf_req_strdup() registers pointers with the per-request arena
 * which is flushed at the end of every HTTP request, which would
 * turn all define keys/values into dangling pointers after request 1.
 */

#ifndef WOLF_DEFINE_MAX
#define WOLF_DEFINE_MAX 256
#endif

#ifndef WOLF_FREESTANDING
static pthread_mutex_t wolf_defines_mutex = PTHREAD_MUTEX_INITIALIZER;
#endif /* WOLF_FREESTANDING */
static struct {
    char* keys[WOLF_DEFINE_MAX];
    char* values[WOLF_DEFINE_MAX];
    int   count;
} wolf_defines = { .count = 0 };

/* Convenience macros — no-ops when compiling without pthreads */
#ifdef WOLF_FREESTANDING
#  define WOLF_DEFINES_LOCK()
#  define WOLF_DEFINES_UNLOCK()
#else
#  define WOLF_DEFINES_LOCK()   pthread_mutex_lock(&wolf_defines_mutex)
#  define WOLF_DEFINES_UNLOCK() pthread_mutex_unlock(&wolf_defines_mutex)
#endif

void wolf_define(const char* key, const char* value) {
    if (!key) return;
    WOLF_DEFINES_LOCK();
    if (wolf_defines.count >= WOLF_DEFINE_MAX) {
        WOLF_DEFINES_UNLOCK();
        return;
    }
    for (int i = 0; i < wolf_defines.count; i++) {
        if (strcmp(wolf_defines.keys[i], key) == 0) {
            WOLF_DEFINES_UNLOCK();
            return; /* immutable */
        }
    }
    wolf_defines.keys[wolf_defines.count]   = strdup(key);
    wolf_defines.values[wolf_defines.count] = value ? strdup(value) : strdup("");
    wolf_defines.count++;
    WOLF_DEFINES_UNLOCK();
}

int wolf_defined(const char* key) {
    if (!key) return 0;
    WOLF_DEFINES_LOCK();
    for (int i = 0; i < wolf_defines.count; i++) {
        if (strcmp(wolf_defines.keys[i], key) == 0) {
            WOLF_DEFINES_UNLOCK();
            return 1;
        }
    }
    WOLF_DEFINES_UNLOCK();
    return 0;
}

const char* wolf_define_get(const char* key) {
    if (!key) return "";
    WOLF_DEFINES_LOCK();
    for (int i = 0; i < wolf_defines.count; i++) {
        if (strcmp(wolf_defines.keys[i], key) == 0) {
            const char* val = wolf_defines.values[i];
            WOLF_DEFINES_UNLOCK();
            return val;
        }
    }
    WOLF_DEFINES_UNLOCK();
    return "";
}

/* ========== Database — Connection Pool ========== */
#ifndef WOLF_FREESTANDING

typedef struct {
    WolfDBConn *conn;
    int         in_use;
} WolfPoolSlot;

static WolfPoolSlot    wolf_pool[WOLF_DB_POOL_SIZE];
static int             wolf_pool_inited = 0;
#ifndef WOLF_FREESTANDING
static pthread_mutex_t wolf_pool_mutex  = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t  wolf_pool_cond   = PTHREAD_COND_INITIALIZER;
#endif /* WOLF_FREESTANDING */

/* FIX: pool credentials are application-lifetime — use plain strdup(),
 * NOT wolf_req_strdup() which is per-request and gets freed after
 * each HTTP request flush.                                             */
static char *wolf_pool_host   = NULL;
static char *wolf_pool_user   = NULL;
static char *wolf_pool_pass   = NULL;
static char *wolf_pool_dbname = NULL;

typedef struct {
    WolfDBConn *conn;
    char       *sql;
    WolfDBRes  *last_result;
} WolfDBStmt;

static WolfDBConn* wolf_pool_open_one(void) {
    const char *host   = wolf_pool_host   ? wolf_pool_host   : WOLF_DB_HOST;
    const char *user   = wolf_pool_user   ? wolf_pool_user   : WOLF_DB_USER;
    const char *pass   = wolf_pool_pass   ? wolf_pool_pass   : WOLF_DB_PASS;
    const char *dbname = wolf_pool_dbname ? wolf_pool_dbname : WOLF_DB_NAME;

#if defined(WOLF_DB_POSTGRES)
    char conninfo[512];
    snprintf(conninfo, sizeof(conninfo),
             "host=%s port=%d dbname=%s user=%s password=%s",
             host && *host ? host : "localhost", WOLF_DB_PORT,
             dbname ? dbname : "", user ? user : "", pass ? pass : "");
    WolfDBConn *conn = PQconnectdb(conninfo);
    if (PQstatus(conn) != CONNECTION_OK) {
        fprintf(stderr, "[WOLF-POOL] PG connect failed: %s\n", PQerrorMessage(conn));
        PQfinish(conn);
        return NULL;
    }
    return conn;

#elif defined(WOLF_DB_MSSQL)
    return (WolfDBConn*)1;

#else
    MYSQL *conn = mysql_init(NULL);
    if (!conn) return NULL;

    if (host && (strcmp(host, "localhost") == 0 || strcmp(host, "") == 0)) {
        const char *sockets[] = {
            "/opt/lampp/var/mysql/mysql.sock",
            "/var/run/mysqld/mysqld.sock",
            "/tmp/mysql.sock",
            "/var/lib/mysql/mysql.sock",
            NULL
        };
        for (int i = 0; sockets[i]; i++) {
            if (access(sockets[i], F_OK) == 0) {
                if (mysql_real_connect(conn, NULL, user, pass, dbname,
                                       0, sockets[i], 0)) {
                    mysql_set_character_set(conn, "utf8mb4");
                    return conn;
                }
                mysql_close(conn);
                conn = mysql_init(NULL);
                if (!conn) return NULL;
            }
        }
        if (mysql_real_connect(conn, "127.0.0.1", user, pass, dbname,
                               WOLF_DB_PORT, NULL, 0)) {
            mysql_set_character_set(conn, "utf8mb4");
            return conn;
        }
    } else {
        if (mysql_real_connect(conn, host, user, pass, dbname,
                               WOLF_DB_PORT, NULL, 0)) {
            mysql_set_character_set(conn, "utf8mb4");
            return conn;
        }
    }
    fprintf(stderr, "[WOLF-POOL] MySQL connect failed: %s\n", mysql_error(conn));
    mysql_close(conn);
    return NULL;
#endif
}

static void wolf_pool_init_locked(void) {
    if (wolf_pool_inited) return;
    fprintf(stderr, "[WOLF-POOL] Initializing pool (size=%d) host=%s db=%s\n",
            WOLF_DB_POOL_SIZE,
            wolf_pool_host ? wolf_pool_host : WOLF_DB_HOST,
            wolf_pool_dbname ? wolf_pool_dbname : WOLF_DB_NAME);
    for (int i = 0; i < WOLF_DB_POOL_SIZE; i++) {
        wolf_pool[i].in_use = 0;
        wolf_pool[i].conn   = wolf_pool_open_one();
        if (wolf_pool[i].conn)
            fprintf(stderr, "[WOLF-POOL] slot %d OK\n", i);
        else
            fprintf(stderr, "[WOLF-POOL] slot %d FAILED (will retry on acquire)\n", i);
    }
    wolf_pool_inited = 1;
}

/* DB pool lock macros — no-ops when compiling without pthreads */
#ifdef WOLF_FREESTANDING
#  define WOLF_POOL_LOCK()
#  define WOLF_POOL_UNLOCK()
#  define WOLF_POOL_SIGNAL()
#  define WOLF_POOL_TIMEDWAIT(d)  ETIMEDOUT   /* always "timeout" — no blocking in freestanding */
#else
#  define WOLF_POOL_LOCK()        pthread_mutex_lock(&wolf_pool_mutex)
#  define WOLF_POOL_UNLOCK()      pthread_mutex_unlock(&wolf_pool_mutex)
#  define WOLF_POOL_SIGNAL()      pthread_cond_signal(&wolf_pool_cond)
#  define WOLF_POOL_TIMEDWAIT(d)  pthread_cond_timedwait(&wolf_pool_cond, &wolf_pool_mutex, (d))
#endif

static WolfDBConn* wolf_pool_acquire(void) {
    struct timespec deadline;
    clock_gettime(CLOCK_REALTIME, &deadline);
    deadline.tv_sec += WOLF_DB_POOL_TIMEOUT;

    WOLF_POOL_LOCK();
    wolf_pool_init_locked();

    while (1) {
        int all_in_use = 1;
        for (int i = 0; i < WOLF_DB_POOL_SIZE; i++) {
            if (!wolf_pool[i].in_use) {
                all_in_use = 0;
                if (wolf_pool[i].conn && WOLF_DB_PING(wolf_pool[i].conn) != 0) {
                    WOLF_LOG("[WOLF-POOL] slot %d stale, reconnecting\n", i);
                    WOLF_DB_CLOSE(wolf_pool[i].conn);
                    wolf_pool[i].conn = wolf_pool_open_one();
                }
                if (!wolf_pool[i].conn)
                    wolf_pool[i].conn = wolf_pool_open_one();
                if (wolf_pool[i].conn) {
                    wolf_pool[i].in_use = 1;
                    WOLF_LOG("[WOLF-POOL] acquire slot=%d\n", i);
                    WOLF_POOL_UNLOCK();
                    return wolf_pool[i].conn;
                }
            }
        }
        if (!all_in_use) {
            fprintf(stderr, "[WOLF-POOL] unable to connect to database\n");
            WOLF_POOL_UNLOCK();
            return NULL;
        }
        int rc = WOLF_POOL_TIMEDWAIT(&deadline);
        if (rc == ETIMEDOUT) {
            fprintf(stderr, "[WOLF-POOL] timeout waiting for free slot (%ds)\n",
                    WOLF_DB_POOL_TIMEOUT);
            WOLF_POOL_UNLOCK();
            return NULL;
        }
    }
}

static void wolf_pool_release(WolfDBConn *conn) {
    if (!conn) return;
    WOLF_POOL_LOCK();
    for (int i = 0; i < WOLF_DB_POOL_SIZE; i++) {
        if (wolf_pool[i].conn == conn) {
            wolf_pool[i].in_use = 0;
            WOLF_LOG("[WOLF-POOL] release slot=%d\n", i);
            WOLF_POOL_SIGNAL();
            break;
        }
    }
    WOLF_POOL_UNLOCK();
}

/* FIX: pool credentials stored with plain strdup() so they survive
 * across all HTTP requests for the entire process lifetime.          */
void* wolf_db_connect(const char* host, const char* user,
                      const char* pass, const char* dbname) {
    if (host && strcmp(host, "mock") == 0) return (void*)1;

    WOLF_POOL_LOCK();
    if (!wolf_pool_host && host && *host) {
        wolf_pool_host   = strdup(host);
        wolf_pool_user   = (user   && *user)   ? strdup(user)   : NULL;
        wolf_pool_pass   = (pass   && *pass)   ? strdup(pass)   : NULL;
        wolf_pool_dbname = (dbname && *dbname) ? strdup(dbname) : NULL;
    }
    WOLF_POOL_UNLOCK();

    WolfDBConn *conn = wolf_pool_acquire();
    if (!conn) fprintf(stderr, "[WOLF-POOL] failed to acquire connection\n");
    return (void*)conn;
}

static char* wolf_internal_str_replace(const char* orig, const char* rep,
                                        const char* with, int limit) {
    /* Fix #6: use size_t throughout — signed int arithmetic overflowed on large inputs */
    if (!orig || !rep) return NULL;
    size_t len_rep = strlen(rep);
    if (len_rep == 0) return NULL;
    if (!with) with = "";
    size_t len_with = strlen(with);
    size_t orig_len = strlen(orig);

    /* Count occurrences (capped by limit) */
    const char* ins = orig;
    const char* tmp;
    size_t count = 0;
    while ((tmp = strstr(ins, rep)) != NULL) {
        count++;
        ins = tmp + len_rep;
        if (limit > 0 && (int)count >= limit) break;
    }

    /* Guard against size_t overflow in the final allocation */
    size_t growth = 0;
    if (len_with > len_rep) {
        size_t per = len_with - len_rep;
        if (count > 0 && per > (SIZE_MAX - orig_len - 1) / count) return NULL; /* overflow */
        growth = per * count;
    } else {
        size_t shrink = (len_rep - len_with) * count;
        growth = 0;
        if (orig_len < shrink) return NULL; /* should never happen */
        orig_len -= shrink;
    }
    size_t new_size = orig_len + growth + 1;

    char* result = (char*)wolf_req_alloc(new_size);
    if (!result) return NULL;
    char* dst = result;
    int replaced = 0;
    while (count--) {
        const char* found = strstr(orig, rep);
        if (!found) break;
        size_t front = (size_t)(found - orig);
        memcpy(dst, orig, front);   dst += front;
        memcpy(dst, with,  len_with); dst += len_with;
        orig += front + len_rep;
        replaced++;
        if (limit > 0 && replaced >= limit) break;
    }
    size_t tail = strlen(orig);
    memcpy(dst, orig, tail);
    dst[tail] = '\0';
    return result;
}

/* ================================================================
 * SQL template intern table
 *
 * SQL templates (e.g. "SELECT * FROM users WHERE id = :id") are
 * compile-time constants that never change between requests. Calling
 * wolf_req_strdup() on every wolf_db_prepare() wastes arena memory
 * and adds unnecessary per-request work.
 *
 * wolf_sql_intern() stores each unique template once in process-lifetime
 * memory (malloc). Subsequent calls with the same SQL return the cached
 * pointer. wolf_db_bind() makes a request-arena copy before substituting
 * parameters so the interned template stays immutable.
 *
 * Implementation: open-addressed hash table, 512 slots, FNV-1a hash,
 * linear probing. At most WOLF_SQL_INTERN_SIZE/2 entries (50% load).
 * Protected by a single mutex — prepare is not on the hot I/O path.
 * ================================================================ */
#define WOLF_SQL_INTERN_SIZE 512
#define WOLF_SQL_INTERN_MASK (WOLF_SQL_INTERN_SIZE - 1)

typedef struct {
    uint32_t hash;
    char*    tpl;   /* malloc'd, process-lifetime */
} WolfSqlInternEntry;

static WolfSqlInternEntry wolf_sql_intern_table[WOLF_SQL_INTERN_SIZE];
static int                 wolf_sql_intern_count = 0;
static pthread_mutex_t     wolf_sql_intern_mu    = PTHREAD_MUTEX_INITIALIZER;

static uint32_t wolf_sql_fnv1a(const char* s) {
    uint32_t h = 2166136261u;
    while (*s) { h ^= (uint8_t)*s++; h *= 16777619u; }
    return h;
}

static const char* wolf_sql_intern(const char* sql) {
    if (!sql) sql = "";
    uint32_t hash = wolf_sql_fnv1a(sql);

    pthread_mutex_lock(&wolf_sql_intern_mu);

    /* Search for existing entry */
    uint32_t slot = hash & WOLF_SQL_INTERN_MASK;
    for (int i = 0; i < WOLF_SQL_INTERN_SIZE; i++) {
        WolfSqlInternEntry* e = &wolf_sql_intern_table[slot];
        if (!e->tpl) break;                         /* empty slot — not found */
        if (e->hash == hash && strcmp(e->tpl, sql) == 0) {
            pthread_mutex_unlock(&wolf_sql_intern_mu);
            return e->tpl;
        }
        slot = (slot + 1) & WOLF_SQL_INTERN_MASK;
    }

    /* Not found — insert if capacity allows (50% max load) */
    if (wolf_sql_intern_count < WOLF_SQL_INTERN_SIZE / 2) {
        char* copy = strdup(sql);   /* process-lifetime — intentional malloc */
        if (copy) {
            /* Find next empty slot for insert */
            slot = hash & WOLF_SQL_INTERN_MASK;
            while (wolf_sql_intern_table[slot].tpl) {
                slot = (slot + 1) & WOLF_SQL_INTERN_MASK;
            }
            wolf_sql_intern_table[slot].hash = hash;
            wolf_sql_intern_table[slot].tpl  = copy;
            wolf_sql_intern_count++;
            pthread_mutex_unlock(&wolf_sql_intern_mu);
            return copy;
        }
    }

    /* Table full or malloc failed — fall back to request-arena copy */
    pthread_mutex_unlock(&wolf_sql_intern_mu);
    return NULL;  /* caller will use wolf_req_strdup */
}

void* wolf_db_prepare(void* conn, const char* sql) {
    if (!conn) return NULL;
    WolfDBStmt* stmt = (WolfDBStmt*)wolf_req_alloc(sizeof(WolfDBStmt));
    stmt->conn = (WolfDBConn*)conn;
    if (conn == (void*)1) {
        /* Mock mode — store SQL so tracking works, but no real connection */
        stmt->sql         = wolf_req_strdup(sql ? sql : "");
        stmt->last_result = NULL;
        return stmt;
    }
    /* Use interned template when available — avoids per-request strdup of
     * static SQL strings. wolf_db_bind will make a mutable arena copy. */
    const char* interned = wolf_sql_intern(sql ? sql : "");
    stmt->sql  = interned ? (char*)interned : wolf_req_strdup(sql ? sql : "");
    stmt->last_result = NULL;
    return stmt;
}

/* ================================================================
 * wolf_db_escape — centralised SQL value escaping for all drivers.
 *
 * Takes a raw value string and returns an arena-allocated, escaped
 * version safe for interpolation into SQL strings. The conn pointer
 * is REQUIRED — mysql_real_escape_string and PQescapeStringConn both
 * use the connection's character-set state to escape correctly.
 *
 * BUG-052 FIX: Returns an empty string AND sets wolf_tl_error via
 * wolf_throw() when conn is NULL. This propagates through the QB
 * chain (wolf_qb_where checks wolf_has_error() post-escape) and
 * poisons the entire QB so no SQL ever executes with the bad value.
 *
 * Arena guard: logs a fatal warning if called outside a live request
 * arena (current_req_arena->active == 0). This catches callers that
 * invoke the QB after the request has been flushed.
 * ================================================================ */
static char* wolf_db_escape(void* conn, const char* value) {
    if (!value) value = "";

    /* Mock mode: no real escaping or arena needed */
    if (conn == (void*)1) return (char*)value;

    /* Arena active guard — wolf_db_escape allocates into the request
     * arena via wolf_req_alloc. Calling it after arena flush means the
     * returned pointer will immediately be freed on the next request,
     * producing a use-after-free. Log loudly if this happens. */
    if (!current_req_arena || !current_req_arena->active) {
        wolf_throw("[WOLF-QB] wolf_db_escape: inactive/dead request arena — memory safety violation");
        fprintf(stderr, "[WOLF-QB] FATAL: wolf_db_escape called outside active request arena "
                        "— arena is not live. Memory safety violation. Aborting escape.\n");
        /* Return a static empty string — do NOT wolf_req_alloc into a dead arena */
        return "";
    }

    if (!conn) {
        /* BUG-052: Set the thread-local error flag so callers (wolf_qb_where)
         * can detect this and poison the QB. Do NOT silently return empty string
         * — that would allow WHERE id = '' to reach the database undetected. */
        wolf_qb_last_error = "wolf_qb_error: NULL connection in escape";
        wolf_throw("[WOLF-QB] wolf_db_escape: NULL connection — query aborted to prevent silent SQL corruption");
        fprintf(stderr, "[WOLF-QB] wolf_db_escape called with NULL conn — "
                        "throwing error to abort QB chain\n");
        return wolf_req_strdup("");
    }

    /* (mock check already handled at top) */


#if defined(WOLF_DB_POSTGRES)
    int err;
    size_t val_len = strlen(value);
    char* escaped = (char*)wolf_req_alloc(val_len * 2 + 1);
    PQescapeStringConn((PGconn*)conn, escaped, value, val_len, &err);
    return escaped;
#elif defined(WOLF_DB_MSSQL)
    /* MSSQL single-quote doubling — see wolf_db_bind comment for rationale */
    size_t val_len = strlen(value);
    char* escaped = (char*)wolf_req_alloc(val_len * 2 + 1);
    const char* src = value;
    char* dst = escaped;
    while (*src) {
        if (*src == '\'') *dst++ = '\''; /* double every single quote */
        if (*src == '\0') { *dst++ = ' '; src++; continue; } /* strip NULs */
        *dst++ = *src++;
    }
    *dst = '\0';
    return escaped;
#else
    /* MySQL: mysql_real_escape_string requires the connection for charset info */
    size_t val_len = strlen(value);
    char* escaped = (char*)wolf_req_alloc(val_len * 2 + 1);
    mysql_real_escape_string((MYSQL*)conn, escaped, value, val_len);
    return escaped;
#endif
}

void wolf_db_bind(void* stmt_ptr, const char* param, const char* value) {
    if (!stmt_ptr || !param) return;
    WolfDBStmt* stmt = (WolfDBStmt*)stmt_ptr;
    if (!value) value = "";

    /* Delegate to the centralised escaping helper */
    char* escaped = wolf_db_escape(stmt->conn, value);
    char* quoted  = wolf_req_alloc(strlen(escaped) + 3);
    snprintf(quoted, strlen(escaped) + 3, "'%s'", escaped);
    char* new_sql = wolf_internal_str_replace(stmt->sql, param, quoted, 1);
    if (new_sql) stmt->sql = new_sql;
}
void wolf_track_query_execution(const char* raw_sql) {
    if (!raw_sql) return;
    wolf_query_count_this_request++;

    /* Extract signature (everything before WHERE or LIMIT, truncated) */
    char sig[128];
    strncpy(sig, raw_sql, 127);
    sig[127] = '\0';
    
    char* upper_sig = wolf_req_strdup(sig);
    for (char* p = upper_sig; *p; ++p) *p = toupper(*p);

    char* where_ptr = strstr(upper_sig, " WHERE ");
    if (where_ptr) sig[where_ptr - upper_sig] = '\0';
    char* limit_ptr = strstr(upper_sig, " LIMIT ");
    if (limit_ptr) sig[limit_ptr - upper_sig] = '\0';
    char* values_ptr = strstr(upper_sig, " VALUES ");
    if (values_ptr) sig[values_ptr - upper_sig] = '\0';
    
    for (int i = 0; i < wolf_query_freq_count; i++) {
        if (strcmp(wolf_query_freq_map[i].signature, sig) == 0) {
            wolf_query_freq_map[i].count++;
            if (wolf_query_freq_map[i].count > 10 && !wolf_query_freq_map[i].warned) {
                fprintf(stderr, "[WOLF-PERF] N+1 Query Detected: '%s' queried %d times in current request.\n", sig, wolf_query_freq_map[i].count);
                wolf_query_freq_map[i].warned = 1;
            }
            return;
        }
    }
    
    if (wolf_query_freq_count < WOLF_MAX_TRACKED_QUERIES) {
        strcpy(wolf_query_freq_map[wolf_query_freq_count].signature, sig);
        wolf_query_freq_map[wolf_query_freq_count].count = 1;
        wolf_query_freq_map[wolf_query_freq_count].warned = 0;
        wolf_query_freq_count++;
    }
}

int64_t wolf_db_execute(void* stmt_ptr) {
    if (!stmt_ptr) return 0;
    WolfDBStmt* stmt = (WolfDBStmt*)stmt_ptr;
    wolf_track_query_execution(stmt->sql);

    /* Mock mode */
    if (stmt->conn == (void*)1) return 1;

#if defined(WOLF_DB_POSTGRES)
    if (stmt->last_result) { PQclear(stmt->last_result); stmt->last_result = NULL; }
    WolfDBRes *res = PQexec(stmt->conn, stmt->sql);
    if (PQresultStatus(res) != PGRES_COMMAND_OK &&
        PQresultStatus(res) != PGRES_TUPLES_OK) {
        /* Fix #7: never log the SQL text — it may contain sensitive interpolated values.
         * Log only the DB error message. Check logs + monitors for repeated failures. */
        fprintf(stderr, "[WOLF-DB] PG Query failed: %s\n", PQerrorMessage(stmt->conn));
        PQclear(res); return 0;
    }
    stmt->last_result = res; return 1;
#elif defined(WOLF_DB_MSSQL)
    (void)stmt;
    return 1;
#else
    if (stmt->last_result) { mysql_free_result(stmt->last_result); stmt->last_result = NULL; }
    if (mysql_query(stmt->conn, stmt->sql)) {
        /* Fix #7: never log the SQL text — it may contain sensitive interpolated values. */
        fprintf(stderr, "[WOLF-DB] MySQL Query failed: %s\n", mysql_error(stmt->conn));
        return 0;
    }
    stmt->last_result = mysql_store_result(stmt->conn);
    return 1;
#endif
}

static wolf_value_t* wolf_val_make(int type); /* forward declaration */

void* wolf_db_fetch_all(void* stmt_ptr) {
    void* arr = wolf_array_create();
    if (!stmt_ptr) return arr;
    WolfDBStmt* stmt = (WolfDBStmt*)stmt_ptr;
    
    if (stmt->conn == (void*)1) return arr;
    if (!stmt->last_result) return arr;

#if defined(WOLF_DB_POSTGRES)
    WolfDBRes *res = stmt->last_result;
    int num_fields = PQnfields(res);
    int num_rows   = PQntuples(res);
    for (int r = 0; r < num_rows; r++) {
        void *row = wolf_map_create();
        for (int i = 0; i < num_fields; i++) {
            if (PQgetisnull(res, r, i))
                wolf_map_set(row, PQfname(res, i), NULL);
            else {
                wolf_value_t *sv = wolf_val_make(WOLF_TYPE_STRING);
                sv->val.s = wolf_req_strdup(PQgetvalue(res, r, i));
                wolf_map_set(row, PQfname(res, i), sv);
            }
        }
        wolf_array_push(arr, row);
    }
    return arr;
#elif defined(WOLF_DB_MSSQL)
    return arr;
#else
    int num_fields = mysql_num_fields(stmt->last_result);
    MYSQL_FIELD *fields = mysql_fetch_fields(stmt->last_result);
    MYSQL_ROW row_data;
    while ((row_data = mysql_fetch_row(stmt->last_result))) {
        unsigned long *lengths = mysql_fetch_lengths(stmt->last_result);
        void *row = wolf_map_create();
        for (int i = 0; i < num_fields; i++) {
            if (row_data[i]) {
                wolf_value_t *sv = wolf_val_make(WOLF_TYPE_STRING);
                char *val = wolf_req_alloc(lengths[i] + 1);
                memcpy(val, row_data[i], lengths[i]);
                val[lengths[i]] = '\0';
                sv->val.s = val;
                wolf_map_set(row, fields[i].name, sv);
            } else {
                wolf_map_set(row, fields[i].name, NULL);
            }
        }
        wolf_array_push(arr, row);
    }
    return arr;
#endif
}

void* wolf_db_fetch_one(void* stmt_ptr) {
    if (!stmt_ptr) return wolf_map_create();
    WolfDBStmt* stmt = (WolfDBStmt*)stmt_ptr;
    if (!stmt->last_result) return wolf_map_create();

#if defined(WOLF_DB_POSTGRES)
    WolfDBRes *res = stmt->last_result;
    if (PQntuples(res) > 0) {
        int num_fields = PQnfields(res);
        void *row = wolf_map_create();
        for (int i = 0; i < num_fields; i++) {
            if (PQgetisnull(res, 0, i))
                wolf_map_set(row, PQfname(res, i), NULL);
            else {
                wolf_value_t *sv = wolf_val_make(WOLF_TYPE_STRING);
                sv->val.s = wolf_req_strdup(PQgetvalue(res, 0, i));
                wolf_map_set(row, PQfname(res, i), sv);
            }
        }
        return row;
    }
    return wolf_map_create();
#elif defined(WOLF_DB_MSSQL)
    return wolf_map_create();
#else
    int num_fields = mysql_num_fields(stmt->last_result);
    MYSQL_FIELD *fields = mysql_fetch_fields(stmt->last_result);
    MYSQL_ROW row_data = mysql_fetch_row(stmt->last_result);
    if (row_data) {
        unsigned long *lengths = mysql_fetch_lengths(stmt->last_result);
        void *row = wolf_map_create();
        for (int i = 0; i < num_fields; i++) {
            if (row_data[i]) {
                wolf_value_t *sv = wolf_val_make(WOLF_TYPE_STRING);
                char *val = wolf_req_alloc(lengths[i] + 1);
                memcpy(val, row_data[i], lengths[i]);
                val[lengths[i]] = '\0';
                sv->val.s = val;
                wolf_map_set(row, fields[i].name, sv);
            } else {
                wolf_map_set(row, fields[i].name, NULL);
            }
        }
        return row;
    }
    return wolf_map_create();
#endif
}

int64_t wolf_db_row_count(void* stmt_ptr) {
    if (!stmt_ptr) return 0;
    WolfDBStmt* stmt = (WolfDBStmt*)stmt_ptr;
#if defined(WOLF_DB_POSTGRES)
    return stmt->last_result ? (int64_t)PQntuples(stmt->last_result) : 0;
#elif defined(WOLF_DB_MSSQL)
    (void)stmt;
    return 0;
#else
    if (stmt->last_result) return (int64_t)mysql_num_rows(stmt->last_result);
    return (int64_t)mysql_affected_rows(stmt->conn);
#endif
}

int64_t wolf_db_last_insert_id(void* conn_ptr) {
    if (!conn_ptr) return 0;
#if defined(WOLF_DB_POSTGRES)
    return 0;
#elif defined(WOLF_DB_MSSQL)
    return 0;
#else
    return (int64_t)mysql_insert_id((WolfDBConn*)conn_ptr);
#endif
}

void wolf_db_close(void* conn_ptr) {
    if (!conn_ptr) return;
    wolf_pool_release((WolfDBConn*)conn_ptr);
}

/*
 * wolf_db_pool_destroy — close every connection in the pool and
 * wake any threads blocked in wolf_pool_acquire() so they can
 * observe the shutdown flag and return gracefully.
 *
 * Safe to call from main thread only (not from a signal handler).
 * After this call the pool is unusable — intended for process exit.
 */
void wolf_db_pool_destroy(void) {
    WOLF_POOL_LOCK();

    fprintf(stderr, "[WOLF-POOL] Destroying pool (%d slots)...\n",
            WOLF_DB_POOL_SIZE);

    for (int i = 0; i < WOLF_DB_POOL_SIZE; i++) {
        if (wolf_pool[i].conn) {
            WOLF_DB_CLOSE(wolf_pool[i].conn);
            wolf_pool[i].conn   = NULL;
            wolf_pool[i].in_use = 0;
            WOLF_LOG("[WOLF-POOL] slot %d closed\n", i);
        }
    }

    wolf_pool_inited = 0;

#ifndef WOLF_FREESTANDING
    /* Wake every thread waiting in wolf_pool_acquire() */
    pthread_cond_broadcast(&wolf_pool_cond);
#endif

    WOLF_POOL_UNLOCK();

    /* Free persistent credential strings */
    if (wolf_pool_host)   { free(wolf_pool_host);   wolf_pool_host   = NULL; }
    if (wolf_pool_user)   { free(wolf_pool_user);   wolf_pool_user   = NULL; }
    if (wolf_pool_pass)   { free(wolf_pool_pass);   wolf_pool_pass   = NULL; }
    if (wolf_pool_dbname) { free(wolf_pool_dbname); wolf_pool_dbname = NULL; }

    fprintf(stderr, "[WOLF-POOL] Pool destroyed.\n");
}

void wolf_db_begin_transaction(void* conn_ptr) {
    if (!conn_ptr) return;
#if defined(WOLF_DB_POSTGRES)
    PQexec((WolfDBConn*)conn_ptr, "BEGIN");
#elif defined(WOLF_DB_MSSQL)
#else
    mysql_query((WolfDBConn*)conn_ptr, "START TRANSACTION");
#endif
}

void wolf_db_commit(void* conn_ptr) {
    if (!conn_ptr) return;
#if defined(WOLF_DB_POSTGRES)
    PQexec((WolfDBConn*)conn_ptr, "COMMIT");
#elif defined(WOLF_DB_MSSQL)
#else
    mysql_query((WolfDBConn*)conn_ptr, "COMMIT");
#endif
}

void wolf_db_rollback(void* conn_ptr) {
    if (!conn_ptr) return;
#if defined(WOLF_DB_POSTGRES)
    PQexec((WolfDBConn*)conn_ptr, "ROLLBACK");
#elif defined(WOLF_DB_MSSQL)
#else
    mysql_query((WolfDBConn*)conn_ptr, "ROLLBACK");
#endif
}
#endif /* WOLF_FREESTANDING */

/* ================================================================ *
 * Redis                                                            *
 *                                                                  *
 * With    -DWOLF_REDIS_ENABLED: real hiredis implementation.      *
 * Without -DWOLF_REDIS_ENABLED: safe no-op stubs so the runtime   *
 * compiles and links on machines without hiredis installed.        *
 * ================================================================ */

#ifdef WOLF_REDIS_ENABLED
#include <hiredis/hiredis.h>

static __thread redisContext* wolf_redis_ctx = NULL;

void* wolf_redis_connect(const char* host, int64_t port, const char* pass) {
    if (wolf_redis_ctx) return wolf_redis_ctx;
    struct timeval tv = {1, 500000};
    wolf_redis_ctx = redisConnectWithTimeout(host, (int)port, tv);
    if (wolf_redis_ctx == NULL || wolf_redis_ctx->err) {
        if (wolf_redis_ctx) {
            fprintf(stderr, "[WOLF-REDIS] Connection error: %s\n", wolf_redis_ctx->errstr);
            redisFree(wolf_redis_ctx);
            wolf_redis_ctx = NULL;
        } else {
            fprintf(stderr, "[WOLF-REDIS] Connection error: can't allocate redis context\n");
        }
        return NULL;
    }
    if (pass && strlen(pass) > 0) {
        redisReply *reply = redisCommand(wolf_redis_ctx, "AUTH %s", pass);
        if (reply) freeReplyObject(reply);
    }
    return wolf_redis_ctx;
}

void wolf_redis_set(const char* key, const char* value, int64_t ttl) {
    redisContext* c = wolf_redis_ctx;
    if (!c || !key) return;
    redisReply *reply;
    if (ttl > 0)
        reply = redisCommand(c, "SET %s %s EX %lld", key, value ? value : "", (long long)ttl);
    else
        reply = redisCommand(c, "SET %s %s", key, value ? value : "");
    if (reply) freeReplyObject(reply);
}

const char* wolf_redis_get(const char* key) {
    redisContext* c = wolf_redis_ctx;
    if (!c || !key) return "";
    redisReply *reply = redisCommand(c, "GET %s", key);
    if (reply && reply->type == REDIS_REPLY_STRING) {
        char *str = wolf_req_strdup(reply->str);
        freeReplyObject(reply);
        return str;
    }
    if (reply) freeReplyObject(reply);
    return "";
}

int64_t wolf_redis_del(const char* key) {
    redisContext* c = wolf_redis_ctx;
    if (!c || !key) return 0;
    redisReply *reply = redisCommand(c, "DEL %s", key);
    int64_t result = 0;
    if (reply && reply->type == REDIS_REPLY_INTEGER) result = reply->integer;
    if (reply) freeReplyObject(reply);
    return result;
}

int wolf_redis_exists(const char* key) {
    redisContext* c = wolf_redis_ctx;
    if (!c || !key) return 0;
    redisReply *reply = redisCommand(c, "EXISTS %s", key);
    int result = 0;
    if (reply && reply->type == REDIS_REPLY_INTEGER) result = reply->integer > 0 ? 1 : 0;
    if (reply) freeReplyObject(reply);
    return result;
}

void wolf_redis_hset(const char* key, const char* field, const char* value) {
    redisContext* c = wolf_redis_ctx;
    if (!c || !key || !field) return;
    redisReply *reply = redisCommand(c, "HSET %s %s %s", key, field, value ? value : "");
    if (reply) freeReplyObject(reply);
}

const char* wolf_redis_hget(const char* key, const char* field) {
    redisContext* c = wolf_redis_ctx;
    if (!c || !key || !field) return "";
    redisReply *reply = redisCommand(c, "HGET %s %s", key, field);
    if (reply && reply->type == REDIS_REPLY_STRING) {
        char *str = wolf_req_strdup(reply->str);
        freeReplyObject(reply);
        return str;
    }
    if (reply) freeReplyObject(reply);
    return "";
}

void wolf_redis_close() {
    redisContext* c = wolf_redis_ctx;
    if (c) {
        redisFree(c);
        if (c == wolf_redis_ctx) wolf_redis_ctx = NULL;
    }
}

#else  /* !WOLF_REDIS_ENABLED — safe no-op stubs */

void*       wolf_redis_connect(const char* h, int64_t p, const char* pw)
                { (void)h; (void)p; (void)pw; return NULL; }
void        wolf_redis_set(const char* k, const char* v, int64_t t)
                { (void)k; (void)v; (void)t; }
const char* wolf_redis_get(const char* k)
                { (void)k; return ""; }
int64_t     wolf_redis_del(const char* k)
                { (void)k; return 0; }
int         wolf_redis_exists(const char* k)
                { (void)k; return 0; }
void        wolf_redis_hset(const char* k, const char* f, const char* v)
                { (void)k; (void)f; (void)v; }
const char* wolf_redis_hget(const char* k, const char* f)
                { (void)k; (void)f; return ""; }
void        wolf_redis_close()
                { }

#endif /* WOLF_REDIS_ENABLED */

/* ========== Debug Logging ========== */
#ifdef WOLF_DEBUG
#define WOLF_LOG(...) fprintf(stderr, __VA_ARGS__)
#else
#define WOLF_LOG(...) ((void)0)
#endif

/* ========== Stdlib Strings & JSON ========== */

int wolf_strings_contains(const char* s, const char* substr) {
    if (!s || !substr) return 0;
    return strstr(s, substr) != NULL;
}
const char* wolf_strings_upper(const char* s)   { return wolf_strtoupper(s); }
const char* wolf_strings_title(const char* s)   { return wolf_ucwords(s); }
const char* wolf_strings_trimleft(const char* s, const char* cutset)  { (void)cutset; return wolf_ltrim(s); }
const char* wolf_strings_trimright(const char* s, const char* cutset) { (void)cutset; return wolf_rtrim(s); }
const char* wolf_strings_trim(const char* s) { return wolf_rtrim(wolf_ltrim(s)); }

void* wolf_strings_split(const char* s, const char* sep) {
    return wolf_explode(sep, s);
}

const char* wolf_strings_join(void* arr, const char* sep) {
    return wolf_implode(sep, arr);
}

/* ========== Data Structures (Arrays & Maps) ========== */

typedef struct {
	uint64_t magic;
    void**  items;
    int64_t length;
    int64_t capacity;
} wolf_array_t;

typedef struct {
	uint64_t magic;
    char**  keys;
    void**  values;
    int32_t* buckets;
    int32_t* next;
    int64_t size;
    int64_t capacity;
} wolf_map_t;

#define WOLF_ARRAY_MAGIC UINT64_C(0x574f4c4641525259)
#define WOLF_MAP_MAGIC   UINT64_C(0x574f4c464d415031)

static const char* wolf_map_get_str(wolf_map_t* m, const char* key);

int wolf_is_tagged_value(void* ptr) {
    if (!ptr) return 0;
    wolf_value_t* v = (wolf_value_t*)ptr;
    return (v->magic == WOLF_VALUE_MAGIC);
}

static wolf_value_t* wolf_val_make(int type) {
    wolf_value_t* v = (wolf_value_t*)wolf_req_alloc(sizeof(wolf_value_t));
    v->magic = WOLF_VALUE_MAGIC;
    v->type = type;
    return v;
}

static char* wolf_json_encode_value(void* val); /* forward */

static const char* wolf_value_unwrap_string(void* val) {
    if (!val) return "";
    if (!wolf_is_tagged_value(val)) return (const char*)val;
    wolf_value_t* tagged = (wolf_value_t*)val;
    switch (tagged->type) {
        case WOLF_TYPE_INT: {
            char* buf = (char*)wolf_req_alloc(32);
            snprintf(buf, 32, "%lld", (long long)tagged->val.i);
            return buf;
        }
        case WOLF_TYPE_FLOAT: {
            char* buf = (char*)wolf_req_alloc(64);
            snprintf(buf, 64, "%g", tagged->val.f);
            return buf;
        }
        case WOLF_TYPE_BOOL:  return tagged->val.b ? "true" : "false";
        case WOLF_TYPE_NULL:  return "";
        case WOLF_TYPE_STRING: return tagged->val.s ? tagged->val.s : "";
        case WOLF_TYPE_MAP:
        case WOLF_TYPE_ARRAY: return wolf_json_encode_value(val);
        default: return (const char*)val;
    }
}

static double wolf_value_unwrap_double(void* val) {
    if (!val) return 0.0;
    if (!wolf_is_tagged_value(val)) return atof((const char*)val);
    wolf_value_t* tagged = (wolf_value_t*)val;
    switch (tagged->type) {
        case WOLF_TYPE_INT:    return (double)tagged->val.i;
        case WOLF_TYPE_FLOAT:  return tagged->val.f;
        case WOLF_TYPE_BOOL:   return tagged->val.b ? 1.0 : 0.0;
        case WOLF_TYPE_STRING: return tagged->val.s ? atof(tagged->val.s) : 0.0;
        default:               return 0.0;
    }
}

wolf_value_t* wolf_val_int(int64_t i) {
    wolf_value_t* v = wolf_val_make(WOLF_TYPE_INT);
    v->val.i = i; return v;
}
wolf_value_t* wolf_val_float(double f) {
    wolf_value_t* v = wolf_val_make(WOLF_TYPE_FLOAT);
    v->val.f = f; return v;
}
wolf_value_t* wolf_val_bool(int b) {
    wolf_value_t* v = wolf_val_make(WOLF_TYPE_BOOL);
    v->val.b = b; return v;
}
wolf_value_t* wolf_strlen(const char* s) {
    return wolf_val_int((int64_t)strlen(s ? s : ""));
}
wolf_value_t* wolf_val_array(void* arr) {
    wolf_value_t* v = wolf_val_make(WOLF_TYPE_ARRAY);
    v->val.ptr = arr; return v;
}

/* Dynamic string buffer for safe JSON building */
typedef struct { char* data; size_t len; size_t cap; } wolf_strbuf_t;

static wolf_strbuf_t* wolf_strbuf_new(void) {
    wolf_strbuf_t* b = (wolf_strbuf_t*)wolf_req_alloc(sizeof(wolf_strbuf_t));
    if (!b) return NULL;
    b->cap = 256; b->len = 0;
    b->data = (char*)wolf_req_alloc(b->cap);
    if (!b->data) { return NULL; }
    b->data[0] = '\0';
    return b;
}

static int wolf_strbuf_append(wolf_strbuf_t* b, const char* s) {
    if (!b || !s) return 0;
    size_t slen = strlen(s);
    while (b->len + slen + 1 > b->cap) {
        size_t old_cap = b->cap;
        b->cap *= 2;
        char* nd = (char*)wolf_req_realloc(b->data, old_cap, b->cap);
        if (!nd) return 0;
        b->data = nd;
    }
    memcpy(b->data + b->len, s, slen);
    b->len += slen;
    b->data[b->len] = '\0';
    return 1;
}

static char* wolf_strbuf_take(wolf_strbuf_t* b) {
    if (!b) return wolf_req_strdup("");
    return b->data;
}

static char* wolf_json_encode_map(wolf_map_t* m) {
    if (!m) return wolf_req_strdup("{}");
    int64_t n = m->size;
    int64_t* order = (int64_t*)wolf_req_alloc(n * sizeof(int64_t));
    if (!order) return wolf_req_strdup("{}");
    for (int64_t i = 0; i < n; i++) order[i] = i;
    for (int64_t i = 0; i < n - 1; i++)
        for (int64_t j = i + 1; j < n; j++)
            if (strcmp(m->keys[order[i]], m->keys[order[j]]) > 0) {
                int64_t tmp = order[i]; order[i] = order[j]; order[j] = tmp;
            }
    wolf_strbuf_t* buf = wolf_strbuf_new();
    if (!buf) return wolf_req_strdup("{}");
    wolf_strbuf_append(buf, "{");
    int64_t written = 0;
    for (int64_t i = 0; i < n; i++) {
        const char* key = m->keys[order[i]];
        // Strip internal compiler metadata keys — never expose these in JSON output.
        // All double-underscore-prefixed keys (__class, __type, etc.) are reserved
        // for the LLVM emitter and must never appear in user-visible JSON serialisation.
        if (key && strncmp(key, "__", 2) == 0) {
            continue;
        }
        if (written > 0) wolf_strbuf_append(buf, ",");
        wolf_strbuf_append(buf, "\"");
        wolf_strbuf_append(buf, key);
        wolf_strbuf_append(buf, "\":");
        char* val = wolf_json_encode_value(m->values[order[i]]);
        wolf_strbuf_append(buf, val);
        written++;
    }
    wolf_strbuf_append(buf, "}");
    return wolf_strbuf_take(buf);
}

static char* wolf_json_encode_array(wolf_array_t* a) {
    if (!a) return wolf_req_strdup("[]");
    wolf_strbuf_t* buf = wolf_strbuf_new();
    if (!buf) return wolf_req_strdup("[]");
    wolf_strbuf_append(buf, "[");
    for (int64_t i = 0; i < a->length; i++) {
        if (i > 0) wolf_strbuf_append(buf, ",");
        wolf_strbuf_append(buf, wolf_json_encode_value(a->items[i]));
    }
    wolf_strbuf_append(buf, "]");
    return wolf_strbuf_take(buf);
}

static char* wolf_json_encode_value(void* val) {
    if (!val) return wolf_req_strdup("null");

    if (wolf_is_tagged_value(val)) {
        wolf_value_t* tagged = (wolf_value_t*)val;
        if (tagged->type == WOLF_TYPE_INT) {
            char* buf = (char*)wolf_req_alloc(32);
            snprintf(buf, 32, "%lld", (long long)tagged->val.i);
            return buf;
        }
        if (tagged->type == WOLF_TYPE_FLOAT) {
            char* buf = (char*)wolf_req_alloc(64);
            snprintf(buf, 64, "%g", tagged->val.f);
            return buf;
        }
        if (tagged->type == WOLF_TYPE_BOOL)
            return wolf_req_strdup(tagged->val.b ? "true" : "false");
        if (tagged->type == WOLF_TYPE_NULL)
            return wolf_req_strdup("null");
        if (tagged->type == WOLF_TYPE_STRING) {
            const char* s = tagged->val.s;
            size_t len = strlen(s);
            char* out = (char*)wolf_req_alloc(len * 2 + 3);
            char* w = out;
            *w++ = '"';
            for (size_t i = 0; i < len; i++) {
                if      (s[i] == '"')  { *w++ = '\\'; *w++ = '"'; }
                else if (s[i] == '\\') { *w++ = '\\'; *w++ = '\\'; }
                else if (s[i] == '\n') { *w++ = '\\'; *w++ = 'n'; }
                else if (s[i] == '\r') { *w++ = '\\'; *w++ = 'r'; }
                else if (s[i] == '\t') { *w++ = '\\'; *w++ = 't'; }
                else *w++ = s[i];
            }
            *w++ = '"'; *w = '\0';
            return out;
        }
        if (tagged->type == WOLF_TYPE_MAP)
            return wolf_json_encode_map((wolf_map_t*)tagged->val.ptr);
        if (tagged->type == WOLF_TYPE_ARRAY)
            return wolf_json_encode_array((wolf_array_t*)tagged->val.ptr);
    }

    /* Fallback: raw pointer — try array, then map, then plain string */
    wolf_array_t* a = (wolf_array_t*)val;
    if (a && (uintptr_t)a % 8 == 0 &&
        a->capacity > 0 && a->capacity <= 1000000 &&
        a->length >= 0 && a->length <= a->capacity && 
        a->items != NULL && ((uintptr_t)a->items % 8 == 0))
        return wolf_json_encode_array(a);

    wolf_map_t* m = (wolf_map_t*)val;
    if (m && (uintptr_t)m % 8 == 0 &&
        m->capacity > 0 && m->capacity <= 1000000 &&
        m->size >= 0 && m->size <= m->capacity && 
        m->keys != NULL && ((uintptr_t)m->keys % 8 == 0) &&
        m->values != NULL && ((uintptr_t)m->values % 8 == 0))
        return wolf_json_encode_map(m);

    const char* s = (const char*)val;
    size_t len = strlen(s);
    char* out = (char*)wolf_req_alloc(len * 2 + 3);
    char* w = out;
    *w++ = '"';
    for (size_t i = 0; i < len; i++) {
        if      (s[i] == '"')  { *w++ = '\\'; *w++ = '"'; }
        else if (s[i] == '\\') { *w++ = '\\'; *w++ = '\\'; }
        else if (s[i] == '\n') { *w++ = '\\'; *w++ = 'n'; }
        else if (s[i] == '\r') { *w++ = '\\'; *w++ = 'r'; }
        else if (s[i] == '\t') { *w++ = '\\'; *w++ = 't'; }
        else *w++ = s[i];
    }
    *w++ = '"'; *w = '\0';
    return out;
}

const char* wolf_json_encode(void* obj) {
    if (!obj) return wolf_req_strdup("null");
    return wolf_json_encode_value(obj);
}

void* wolf_array_create(void) {
    wolf_array_t* arr = (wolf_array_t*)wolf_req_alloc(sizeof(wolf_array_t));
    arr->magic = WOLF_ARRAY_MAGIC;
    arr->capacity = 8;
    arr->length   = 0;
    arr->items    = (void**)wolf_req_alloc(sizeof(void*) * arr->capacity);
    return arr;
}

void wolf_array_push(void* a, void* item) {
    if (!a) return;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length >= arr->capacity) {
        int64_t old_cap = arr->capacity;
        arr->capacity = (arr->capacity == 0) ? 8 : arr->capacity * 2;
        void** new_items = (void**)wolf_req_alloc(sizeof(void*) * arr->capacity);
        if (arr->items && old_cap > 0) {
            memcpy(new_items, arr->items, sizeof(void*) * old_cap);
        }
        arr->items = new_items;
    }
    arr->items[arr->length++] = item;
}

void wolf_array_set(void* a, int64_t index, void* item) {
    if (!a || index < 0) return;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->magic != WOLF_ARRAY_MAGIC) return;
    if (index >= arr->capacity) {
        int64_t old_cap = arr->capacity;
        int64_t new_cap = old_cap ? old_cap : 8;
        while (new_cap <= index) new_cap *= 2;
        void** new_items = (void**)wolf_req_alloc(sizeof(void*) * new_cap);
        if (arr->items && old_cap > 0) memcpy(new_items, arr->items, sizeof(void*) * old_cap);
        arr->items = new_items;
        arr->capacity = new_cap;
    }
    while (arr->length <= index) arr->items[arr->length++] = NULL;
    arr->items[index] = item;
}

void* wolf_array_get(void* a, int64_t index) {
    if (!a) return NULL;
    if (wolf_is_tagged_value(a) && ((wolf_value_t*)a)->type == WOLF_TYPE_ARRAY) {
        a = ((wolf_value_t*)a)->val.ptr;
    }
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->magic != WOLF_ARRAY_MAGIC) return NULL;
    if (index < 0 || index >= arr->length) return NULL;
    void* val = arr->items[index];
    if (!val) return NULL;
    if (!wolf_is_tagged_value(val)) return val;
    return (void*)wolf_value_unwrap_string(val);
}

int64_t wolf_array_length(void* a) {
    if (!a) return 0;
    if (wolf_is_tagged_value(a) && ((wolf_value_t*)a)->type == WOLF_TYPE_ARRAY) {
        a = ((wolf_value_t*)a)->val.ptr;
    }
    return ((wolf_array_t*)a)->length;
}

/* Run a program with a structured argv vector. No shell parsing is involved. */
void* wolf_process_run(const char* program, void* args_ptr) {
    program = wolf_value_unwrap_string((void*)program);
    if (!program || !*program) return wolf_val_int(-1);
    if (wolf_is_tagged_value(args_ptr) && ((wolf_value_t*)args_ptr)->type == WOLF_TYPE_ARRAY) {
        args_ptr = ((wolf_value_t*)args_ptr)->val.ptr;
    }
    int64_t count = wolf_array_length(args_ptr);
    if (count < 0 || count > 65535) return wolf_val_int(-1);
    char** argv = (char**)calloc((size_t)count + 2, sizeof(char*));
    if (!argv) return wolf_val_int(-1);
    argv[0] = (char*)program;
    for (int64_t i = 0; i < count; ++i) {
        void* value = wolf_array_get(args_ptr, i);
        if (!value) { free(argv); return wolf_val_int(-1); }
        argv[i + 1] = (char*)wolf_value_unwrap_string(value);
    }
#ifdef _WIN32
    intptr_t result = _spawnvp(_P_WAIT, program, (const char* const*)argv);
    free(argv);
    return wolf_val_int(result < 0 ? -1 : (int64_t)result);
#else
    pid_t pid;
    int rc = posix_spawnp(&pid, program, NULL, NULL, argv, environ);
    free(argv);
    if (rc != 0) return wolf_val_int(-1);
    int status = 0;
    while (waitpid(pid, &status, 0) < 0) {
        if (errno != EINTR) return wolf_val_int(-1);
    }
    if (WIFEXITED(status)) return wolf_val_int((int64_t)WEXITSTATUS(status));
    if (WIFSIGNALED(status)) return wolf_val_int((int64_t)(128 + WTERMSIG(status)));
    return wolf_val_int(-1);
#endif
}

/* ========== Phase 2 Stdlib — Array Functions ========== */

int64_t wolf_count(void* a)       { return wolf_array_length(a); }

int wolf_in_array(const char* val, void* a) {
    if (!a || !val) return 0;
    wolf_array_t* arr = (wolf_array_t*)a;
    for (int64_t i = 0; i < arr->length; i++)
        if (arr->items[i] && strcmp((const char*)arr->items[i], val) == 0) return 1;
    return 0;
}

int64_t wolf_array_search(const char* val, void* a) {
    if (!a || !val) return -1;
    wolf_array_t* arr = (wolf_array_t*)a;
    for (int64_t i = 0; i < arr->length; i++)
        if (arr->items[i] && strcmp((const char*)arr->items[i], val) == 0) return i;
    return -1;
}

void* wolf_array_pop(void* a) {
    if (!a) return NULL;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return NULL;
    return arr->items[--arr->length];
}

void* wolf_array_shift(void* a) {
    if (!a) return NULL;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return NULL;
    void* first = arr->items[0];
    for (int64_t i = 0; i < arr->length - 1; i++) arr->items[i] = arr->items[i+1];
    arr->length--;
    return first;
}

void wolf_array_unshift(void* a, void* item) {
    if (!a) return;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length >= arr->capacity) {
        arr->capacity *= 2;
        arr->items = (void**)realloc(arr->items, sizeof(void*) * arr->capacity);
    }
    for (int64_t i = arr->length; i > 0; i--) arr->items[i] = arr->items[i-1];
    arr->items[0] = item;
    arr->length++;
}

void* wolf_array_reverse(void* a) {
    if (!a) return wolf_array_create();
    wolf_array_t* arr = (wolf_array_t*)a;
    void* result = wolf_array_create();
    for (int64_t i = arr->length - 1; i >= 0; i--) wolf_array_push(result, arr->items[i]);
    return result;
}

void* wolf_array_unique(void* a) {
    if (!a) return wolf_array_create();
    wolf_array_t* arr = (wolf_array_t*)a;
    void* result = wolf_array_create();
    for (int64_t i = 0; i < arr->length; i++) {
        int found = 0;
        wolf_array_t* res = (wolf_array_t*)result;
        for (int64_t j = 0; j < res->length; j++) {
            if (arr->items[i] && res->items[j] &&
                strcmp((const char*)arr->items[i], (const char*)res->items[j]) == 0) {
                found = 1; break;
            }
        }
        if (!found) wolf_array_push(result, arr->items[i]);
    }
    return result;
}

void* wolf_array_merge(void* a, void* b) {
    void* result = wolf_array_create();
    if (a) { wolf_array_t* aa = (wolf_array_t*)a; for (int64_t i=0;i<aa->length;i++) wolf_array_push(result,aa->items[i]); }
    if (b) { wolf_array_t* bb = (wolf_array_t*)b; for (int64_t i=0;i<bb->length;i++) wolf_array_push(result,bb->items[i]); }
    return result;
}

void* wolf_array_slice(void* a, int64_t offset, int64_t len) {
    void* result = wolf_array_create();
    if (!a) return result;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (offset < 0) offset = arr->length + offset;
    if (offset < 0) offset = 0;
    if (len < 0) len = arr->length - offset + len;
    if (len <= 0) return result;
    for (int64_t i = offset; i < offset + len && i < arr->length; i++)
        wolf_array_push(result, arr->items[i]);
    return result;
}

void wolf_sort(void* a) {
    if (!a) return;
    wolf_array_t* arr = (wolf_array_t*)a;
    for (int64_t i = 0; i < arr->length - 1; i++)
        for (int64_t j = 0; j < arr->length - i - 1; j++) {
            const char* s1 = arr->items[j]   ? (const char*)arr->items[j]   : "";
            const char* s2 = arr->items[j+1] ? (const char*)arr->items[j+1] : "";
            if (strcmp(s1, s2) > 0) { void* t=arr->items[j]; arr->items[j]=arr->items[j+1]; arr->items[j+1]=t; }
        }
}

void wolf_rsort(void* a) {
    if (!a) return;
    wolf_array_t* arr = (wolf_array_t*)a;
    for (int64_t i = 0; i < arr->length - 1; i++)
        for (int64_t j = 0; j < arr->length - i - 1; j++) {
            const char* s1 = arr->items[j]   ? (const char*)arr->items[j]   : "";
            const char* s2 = arr->items[j+1] ? (const char*)arr->items[j+1] : "";
            if (strcmp(s1, s2) < 0) { void* t=arr->items[j]; arr->items[j]=arr->items[j+1]; arr->items[j+1]=t; }
        }
}

double wolf_array_sum(void* a) {
    if (!a) return 0.0;
    wolf_array_t* arr = (wolf_array_t*)a;
    double sum = 0.0;
    for (int64_t i = 0; i < arr->length; i++)
        sum += wolf_value_unwrap_double(arr->items[i]);
    return sum;
}

void* wolf_array_keys(void* m) {
    if (!m) return wolf_array_create();
    wolf_map_t* map = (wolf_map_t*)m;
    void* result = wolf_array_create();
    for (int64_t i = 0; i < map->size; i++) wolf_array_push(result, (void*)map->keys[i]);
    return result;
}

void* wolf_array_values(void* m) {
    if (!m) return wolf_array_create();
    wolf_map_t* map = (wolf_map_t*)m;
    void* result = wolf_array_create();
    for (int64_t i = 0; i < map->size; i++) wolf_array_push(result, map->values[i]);
    return result;
}

void* wolf_array_diff(void* a, void* b) {
    void* result = wolf_array_create();
    if (!a) return result;
    wolf_array_t* arr_a = (wolf_array_t*)a;
    for (int64_t i = 0; i < arr_a->length; i++)
        if (!wolf_in_array((const char*)arr_a->items[i], b))
            wolf_array_push(result, arr_a->items[i]);
    return result;
}

void* wolf_array_intersect(void* a, void* b) {
    void* result = wolf_array_create();
    if (!a || !b) return result;
    wolf_array_t* arr_a = (wolf_array_t*)a;
    for (int64_t i = 0; i < arr_a->length; i++)
        if (wolf_in_array((const char*)arr_a->items[i], b))
            wolf_array_push(result, arr_a->items[i]);
    return result;
}

void* wolf_array_flip(void* a) {
    if (!a) return wolf_map_create();
    wolf_array_t* arr = (wolf_array_t*)a;
    void* result = wolf_map_create();
    for (int64_t i = 0; i < arr->length; i++) {
        char idx[32];
        snprintf(idx, sizeof(idx), "%lld", (long long)i);
        wolf_map_set(result, (const char*)arr->items[i], wolf_req_strdup(idx));
    }
    return result;
}

void* wolf_range(int64_t start, int64_t end) {
    void* result = wolf_array_create();
    int64_t step = start <= end ? 1 : -1;
    for (int64_t i = start; step > 0 ? i <= end : i >= end; i += step) {
        char* s = (char*)wolf_req_alloc(32);
        snprintf(s, 32, "%lld", (long long)i);
        wolf_array_push(result, s);
    }
    return result;
}

/* ========== Phase 2 Stdlib — Additional Array Functions ========== */
 
/* array_fill — fill array with $num copies of $value starting at $start index */
void* wolf_array_fill(int64_t start, int64_t num, const char* value) {
    void* result = wolf_array_create();
    if (num <= 0) return result;
    if (!value) value = "";
    for (int64_t i = 0; i < num; i++) {
        wolf_value_t* sv = wolf_val_make(WOLF_TYPE_STRING);
        sv->val.s = wolf_req_strdup(value);
        wolf_array_push(result, sv);
    }
    return result;
}
 
/* array_combine — create map from keys array + values array */
void* wolf_array_combine(void* keys, void* values) {
    void* result = wolf_map_create();
    if (!keys || !values) return result;
    wolf_array_t* karr = (wolf_array_t*)keys;
    wolf_array_t* varr = (wolf_array_t*)values;
    int64_t len = karr->length < varr->length ? karr->length : varr->length;
    for (int64_t i = 0; i < len; i++) {
        const char* k = karr->items[i] ? (const char*)karr->items[i] : "";
        wolf_map_set(result, k, varr->items[i]);
    }
    return result;
}
 
/* array_chunk — split array into chunks of $size, returns array of arrays */
void* wolf_array_chunk(void* a, int64_t size) {
    void* result = wolf_array_create();
    if (!a || size <= 0) return result;
    wolf_array_t* arr = (wolf_array_t*)a;
    void* chunk = NULL;
    for (int64_t i = 0; i < arr->length; i++) {
        if (i % size == 0) {
            chunk = wolf_array_create();
            wolf_array_push(result, chunk);
        }
        wolf_array_push(chunk, arr->items[i]);
    }
    return result;
}
 
/* array_column — pluck a single column from a 2D array of maps */
void* wolf_array_column(void* a, const char* col) {
    void* result = wolf_array_create();
    if (!a || !col) return result;
    wolf_array_t* arr = (wolf_array_t*)a;
    for (int64_t i = 0; i < arr->length; i++) {
        void* row = arr->items[i];
        if (!row) { wolf_array_push(result, NULL); continue; }
        /* Unwrap tagged map value if necessary */
        if (wolf_is_tagged_value(row)) {
            wolf_value_t* tagged = (wolf_value_t*)row;
            if (tagged->type == WOLF_TYPE_MAP) row = tagged->val.ptr;
            else { wolf_array_push(result, NULL); continue; }
        }
        void* val = wolf_map_get(row, col);
        if (!val) { wolf_array_push(result, NULL); continue; }
        /* wolf_map_get already unwraps tagged values to char* for string types */
        wolf_value_t* sv = wolf_val_make(WOLF_TYPE_STRING);
        sv->val.s = wolf_req_strdup((const char*)val);
        wolf_array_push(result, sv);
    }
    return result;
}
 
/* array_product — multiply all values in array */
double wolf_array_product(void* a) {
    if (!a) return 0.0;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return 0.0;
    double product = 1.0;
    for (int64_t i = 0; i < arr->length; i++)
        if (arr->items[i]) product *= atof((const char*)arr->items[i]);
    return product;
}
 
/* array_diff_key — items in a whose keys don't exist in b */
void* wolf_array_diff_key(void* a, void* b) {
    void* result = wolf_map_create();
    if (!a) return result;
    wolf_map_t* ma = (wolf_map_t*)a;
    wolf_map_t* mb = (wolf_map_t*)b;
    for (int64_t i = 0; i < ma->size; i++) {
        int found = 0;
        if (mb) {
            for (int64_t j = 0; j < mb->size; j++) {
                if (strcmp(ma->keys[i], mb->keys[j]) == 0) { found = 1; break; }
            }
        }
        if (!found) wolf_map_set(result, ma->keys[i], ma->values[i]);
    }
    return result;
}
 
/* array_splice — remove $length elements from $offset, return removed elements */
void* wolf_array_splice(void* a, int64_t offset, int64_t length) {
    void* removed = wolf_array_create();
    if (!a) return removed;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (offset < 0) offset = arr->length + offset;
    if (offset < 0) offset = 0;
    if (offset >= arr->length) return removed;
    if (length < 0 || offset + length > arr->length)
        length = arr->length - offset;
    /* Collect removed elements */
    for (int64_t i = offset; i < offset + length; i++)
        wolf_array_push(removed, arr->items[i]);
    /* Shift remaining elements left */
    for (int64_t i = offset; i < arr->length - length; i++)
        arr->items[i] = arr->items[i + length];
    arr->length -= length;
    return removed;
}
 
/* array_pad — pad array to $size with $value */
void* wolf_array_pad(void* a, int64_t size, const char* value) {
    wolf_array_t* arr = a ? (wolf_array_t*)a : NULL;
    int64_t cur_len = arr ? arr->length : 0;
    int64_t abs_size = size < 0 ? -size : size;
    void* result = wolf_array_create();
    if (!value) value = "";
 
    if (size < 0) {
        /* Pad at beginning */
        for (int64_t i = 0; i < abs_size - cur_len; i++)
            wolf_array_push(result, wolf_req_strdup(value));
        if (arr) for (int64_t i = 0; i < arr->length; i++)
            wolf_array_push(result, arr->items[i]);
    } else {
        /* Pad at end */
        if (arr) for (int64_t i = 0; i < arr->length; i++)
            wolf_array_push(result, arr->items[i]);
        for (int64_t i = cur_len; i < abs_size; i++)
            wolf_array_push(result, wolf_req_strdup(value));
    }
    return result;
}
 
/* array_count_values — count occurrences of each value */
void* wolf_array_count_values(void* a) {
    void* result = wolf_map_create();
    if (!a) return result;
    wolf_array_t* arr = (wolf_array_t*)a;
    for (int64_t i = 0; i < arr->length; i++) {
        if (!arr->items[i]) continue;
        const char* key = (const char*)arr->items[i];
        void* existing = wolf_map_get(result, key);
        int64_t count = existing ? atoll((const char*)existing) + 1 : 1;
        wolf_map_set_int(result, key, count);
    }
    return result;
}
 
/* usort — sort with custom comparator (Wolf function pointer) */
/* Note: Wolf comparator support requires closure/function-pointer
 * wiring in the emitter. For now expose a string-length comparator
 * as a demonstration; full usort lands with closure support. */
 
/* array_rand — return one or more random keys from array */
#ifndef WOLF_FREESTANDING
int64_t wolf_array_rand_one(void* a) {
    if (!a) return 0;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return 0;
    wolf_crypto_init();
    uint32_t rnd;
    randombytes_buf(&rnd, sizeof(rnd));
    return (int64_t)(rnd % (uint32_t)arr->length);
}
#endif /* WOLF_FREESTANDING */
 
/* array_sum already exists — add array_mean, array_median, array_mode
 * here since they logically belong with array operations */
 
double wolf_array_mean(void* a) {
    if (!a) return 0.0;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return 0.0;
    return wolf_array_sum(a) / (double)arr->length;
}
 
double wolf_array_median(void* a) {
    if (!a) return 0.0;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return 0.0;
    /* Copy values into a double array and sort */
    double* vals = (double*)wolf_req_alloc(arr->length * sizeof(double));
    for (int64_t i = 0; i < arr->length; i++)
        vals[i] = wolf_value_unwrap_double(arr->items[i]);
    /* Bubble sort — acceptable for small arrays */
    for (int64_t i = 0; i < arr->length - 1; i++)
        for (int64_t j = 0; j < arr->length - i - 1; j++)
            if (vals[j] > vals[j+1]) { double t = vals[j]; vals[j] = vals[j+1]; vals[j+1] = t; }
    int64_t mid = arr->length / 2;
    if (arr->length % 2 == 0) return (vals[mid-1] + vals[mid]) / 2.0;
    return vals[mid];
}
 
const char* wolf_array_mode(void* a) {
    if (!a) return wolf_req_strdup("");
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return wolf_req_strdup("");
    /* Count occurrences of each value */
    const char* mode_val = arr->items[0] ? (const char*)arr->items[0] : "";
    int64_t mode_count = 0;
    for (int64_t i = 0; i < arr->length; i++) {
        if (!arr->items[i]) continue;
        const char* v = (const char*)arr->items[i];
        int64_t count = 0;
        for (int64_t j = 0; j < arr->length; j++)
            if (arr->items[j] && strcmp(v, (const char*)arr->items[j]) == 0) count++;
        if (count > mode_count) { mode_count = count; mode_val = v; }
    }
    return wolf_req_strdup(mode_val);
}
 
double wolf_array_variance(void* a) {
    if (!a) return 0.0;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return 0.0;
    double mean = wolf_array_mean(a);
    double sum = 0.0;
    for (int64_t i = 0; i < arr->length; i++) {
        double v = wolf_value_unwrap_double(arr->items[i]);
        double diff = v - mean;
        sum += diff * diff;
    }
    return sum / (double)arr->length;
}
 
#if !defined(WOLF_MCU_MODE)
double wolf_array_std_dev(void* a) {
    return sqrt(wolf_array_variance(a));
}
#endif
 
double wolf_array_percentile(void* a, double p) {
    if (!a) return 0.0;
    wolf_array_t* arr = (wolf_array_t*)a;
    if (arr->length == 0) return 0.0;
    if (p <= 0.0) p = 0.0;
    if (p >= 100.0) p = 100.0;
    double* vals = (double*)wolf_req_alloc(arr->length * sizeof(double));
    for (int64_t i = 0; i < arr->length; i++)
        vals[i] = arr->items[i] ? atof((const char*)arr->items[i]) : 0.0;
    /* Sort */
    for (int64_t i = 0; i < arr->length - 1; i++)
        for (int64_t j = 0; j < arr->length - i - 1; j++)
            if (vals[j] > vals[j+1]) { double t = vals[j]; vals[j] = vals[j+1]; vals[j+1] = t; }
    double idx = (p / 100.0) * (double)(arr->length - 1);
    int64_t lo = (int64_t)idx;
    int64_t hi = lo + 1;
    if (hi >= arr->length) return vals[arr->length - 1];
    double frac = idx - (double)lo;
    return vals[lo] + frac * (vals[hi] - vals[lo]);
}
 
/* ========== Map ========== */

void* wolf_map_create(void) {
    wolf_map_t* m = (wolf_map_t*)wolf_req_alloc(sizeof(wolf_map_t));
    m->magic = WOLF_MAP_MAGIC;
    m->capacity = 8;
    m->size     = 0;
    m->keys     = (char**)wolf_req_alloc(sizeof(char*) * m->capacity);
    m->values   = (void**)wolf_req_alloc(sizeof(void*) * m->capacity);
    return m;
}

void wolf_map_set_int(void* map_ptr, const char* key, int64_t value) {
    if (!map_ptr || !key) return;
    wolf_value_t* v = wolf_val_make(WOLF_TYPE_INT); v->val.i = value;
    wolf_map_t* m = (wolf_map_t*)map_ptr;
    for (int64_t i = 0; i < m->size; i++) if (strcmp(m->keys[i], key)==0) { m->values[i]=v; return; }
    if (m->size >= m->capacity) {
        size_t old_k = sizeof(char*) * m->capacity;
        size_t old_v = sizeof(void*) * m->capacity;
        m->capacity*=2;
        m->keys=(char**)wolf_req_realloc(m->keys, old_k, sizeof(char*)*m->capacity);
        m->values=(void**)wolf_req_realloc(m->values, old_v, sizeof(void*)*m->capacity);
    }
    m->keys[m->size] = wolf_req_strdup(key); m->values[m->size]=v; m->size++;
}

void wolf_map_set_float(void* map_ptr, const char* key, double value) {
    if (!map_ptr || !key) return;
    wolf_value_t* v = wolf_val_make(WOLF_TYPE_FLOAT); v->val.f = value;
    wolf_map_t* m = (wolf_map_t*)map_ptr;
    for (int64_t i = 0; i < m->size; i++) if (strcmp(m->keys[i], key)==0) { m->values[i]=v; return; }
    if (m->size >= m->capacity) {
        size_t old_k = sizeof(char*) * m->capacity;
        size_t old_v = sizeof(void*) * m->capacity;
        m->capacity*=2;
        m->keys=(char**)wolf_req_realloc(m->keys, old_k, sizeof(char*)*m->capacity);
        m->values=(void**)wolf_req_realloc(m->values, old_v, sizeof(void*)*m->capacity);
    }
    m->keys[m->size] = wolf_req_strdup(key); m->values[m->size]=v; m->size++;
}

void wolf_map_set_bool(void* map_ptr, const char* key, int value) {
    if (!map_ptr || !key) return;
    wolf_value_t* v = wolf_val_make(WOLF_TYPE_BOOL); v->val.b = value;
    wolf_map_t* m = (wolf_map_t*)map_ptr;
    for (int64_t i = 0; i < m->size; i++) if (strcmp(m->keys[i], key)==0) { m->values[i]=v; return; }
    if (m->size >= m->capacity) {
        size_t old_k = sizeof(char*) * m->capacity;
        size_t old_v = sizeof(void*) * m->capacity;
        m->capacity*=2;
        m->keys=(char**)wolf_req_realloc(m->keys, old_k, sizeof(char*)*m->capacity);
        m->values=(void**)wolf_req_realloc(m->values, old_v, sizeof(void*)*m->capacity);
    }
    m->keys[m->size] = wolf_req_strdup(key); m->values[m->size]=v; m->size++;
}

void wolf_map_set(void* map_ptr, const char* key, void* value) {
    if (!map_ptr || !key) return;
    wolf_map_t* m = (wolf_map_t*)map_ptr;
    for (int64_t i = 0; i < m->size; i++) if (strcmp(m->keys[i], key)==0) { m->values[i]=value; return; }
    if (m->size >= m->capacity) {
        size_t old_k = sizeof(char*) * m->capacity;
        size_t old_v = sizeof(void*) * m->capacity;
        m->capacity*=2;
        m->keys=(char**)wolf_req_realloc(m->keys, old_k, sizeof(char*)*m->capacity);
        m->values=(void**)wolf_req_realloc(m->values, old_v, sizeof(void*)*m->capacity);
    }
    m->keys[m->size] = wolf_req_strdup(key); m->values[m->size]=value; m->size++;
}

void* wolf_map_get(void* map_ptr, const char* key) {
    if (!map_ptr || !key) return NULL;
    wolf_map_t* m = (wolf_map_t*)map_ptr;
    for (int64_t i = 0; i < m->size; i++) {
        if (strcmp(m->keys[i], key) == 0) {
            void* val = m->values[i];
            if (!val || !wolf_is_tagged_value(val)) return val;
            wolf_value_t* tagged = (wolf_value_t*)val;
            switch (tagged->type) {
                case WOLF_TYPE_INT: { char* buf=(char*)wolf_req_alloc(32); snprintf(buf,32,"%lld",(long long)tagged->val.i); return buf; }
                case WOLF_TYPE_FLOAT: { char* buf=(char*)wolf_req_alloc(64); snprintf(buf,64,"%g",tagged->val.f); return buf; }
                case WOLF_TYPE_BOOL:   return wolf_req_strdup(tagged->val.b ? "true" : "false");
                case WOLF_TYPE_NULL:   return NULL;
                case WOLF_TYPE_STRING: return tagged->val.s ? (void*)tagged->val.s : (void*)"";
                case WOLF_TYPE_MAP:    return val;
                case WOLF_TYPE_ARRAY:  return val;
                default: return val;
            }
        }
    }
    return NULL;
}

void* wolf_index_get(void* container, void* index) {
    if (!container) return NULL;
    // Values retrieved from a map may keep their tagged array/map wrapper.
    // Unwrap before checking the container magic, just as array_length/get do.
    if (wolf_is_tagged_value(container)) {
        wolf_value_t* tagged = (wolf_value_t*)container;
        if (tagged->type == WOLF_TYPE_ARRAY || tagged->type == WOLF_TYPE_MAP) {
            container = tagged->val.ptr;
        } else {
            return NULL;
        }
    }
    uint64_t kind = *(const uint64_t*)container;
    if (kind == WOLF_ARRAY_MAGIC) {
        return wolf_array_get(container, wolf_intval(index));
    }
    if (kind == WOLF_MAP_MAGIC) {
        return wolf_map_get(container, wolf_value_unwrap_string(index));
    }
    return NULL;
}

void wolf_index_set(void* container, void* index, void* value) {
    if (!container) return;
    if (wolf_is_tagged_value(container)) {
        wolf_value_t* tagged = (wolf_value_t*)container;
        if (tagged->type == WOLF_TYPE_ARRAY || tagged->type == WOLF_TYPE_MAP) {
            container = tagged->val.ptr;
        } else {
            return;
        }
    }
    uint64_t kind = *(const uint64_t*)container;
    if (kind == WOLF_MAP_MAGIC) {
        wolf_map_set(container, wolf_value_unwrap_string(index), value);
        return;
    }
    if (kind == WOLF_ARRAY_MAGIC) {
        wolf_array_set(container, wolf_intval(index), value);
    }
}

#ifndef WOLF_FREESTANDING
int64_t wolf_math_randomint(int64_t max) {
    if (max <= 0) return 0;
    /* Fix #10: use libsodium CSPRNG — rand() is predictable when seeded with time(NULL) */
    uint64_t rnd;
    randombytes_buf(&rnd, sizeof(rnd));
    return (int64_t)(rnd % (uint64_t)max);
}
#endif /* WOLF_FREESTANDING */

bool wolf_strings_isempty(const char* s) {
    return (!s || s[0] == '\0');
}

const char* wolf_strings_substring(const char* s, int64_t start, int64_t end) {
    if (!s) return "";
    int64_t len = end - start;
    if (len <= 0) return "";
    return wolf_substr(s, start, len);
}

int64_t wolf_strings_charcode_at(const char* s, int64_t index) {
    if (!s) return 0;
    int64_t len = strlen(s);
    if (index < 0 || index >= len) return 0;
    return (int64_t)(unsigned char)s[index];
}

const char* wolf_strings_slug(const char* s) {
    if (!s) return "";
    int len = strlen(s);
    char* result = (char*)wolf_req_alloc(len + 1);
    int j = 0;
    int last_was_dash = 1; // prevent leading dash
    for (int i = 0; i < len; i++) {
        char c = s[i];
        if (isalnum((unsigned char)c)) {
            result[j++] = tolower((unsigned char)c);
            last_was_dash = 0;
        } else if (c == ' ' || c == '-' || c == '_') {
            if (!last_was_dash) {
                result[j++] = '-';
                last_was_dash = 1;
            }
        }
    }
    // prevent trailing dash
    if (j > 0 && result[j-1] == '-') {
        j--;
    }
    result[j] = '\0';
    return result;
}

const char* wolf_strings_truncate(const char* s, int64_t length, const char* appendStr) {
    if (!s) return "";
    int len = strlen(s);
    if (len <= length) {
        return s;
    }
    if (!appendStr) appendStr = "";
    int appendLen = strlen(appendStr);
    char* result = (char*)wolf_req_alloc(length + appendLen + 1);
    memcpy(result, s, length);
    memcpy(result + length, appendStr, appendLen + 1);
    return result;
}

const char* wolf_http_query(const char* key) {
#if WOLF_HAS_HTTP_ENGINE
    if (wolf_current_req_id < 0) return "";
    return wolf_http_req_query(wolf_current_req_id, key);
#else
    (void)key;
    return "";
#endif
}

void* wolf_class_create(const char* name) { 
    void* map = wolf_map_create(); 
    if (name) {
        wolf_map_set(map, "__class", (void*)name);
    }
    return map; 
}

/* ========== Conversions ========== */

const char* wolf_int_to_string(int64_t n) {
    char* buf = (char*)wolf_req_alloc(32);
    snprintf(buf, 32, "%lld", (long long)n);
    return buf;
}
const char* wolf_float_to_string(double f) {
    char* buf = (char*)wolf_req_alloc(64);
    snprintf(buf, 64, "%g", f);
    return buf;
}
const char* wolf_bool_to_string(int b) { return b ? "true" : "false"; }

/* ========== Memory ========== */

void* wolf_alloc(int64_t size) { return wolf_req_alloc((size_t)size); }
void  wolf_free(void* ptr)     { free(ptr); }

/* ========== HTTP Server (API target only) ========== */
#if WOLF_HAS_HTTP_ENGINE

/* wolf_current_req_id and wolf_current_res_id are declared at the top of this file (line ~148) */


void wolf_set_current_context(void* req_id, void* res_id) {
    wolf_current_req_id = (intptr_t)req_id;
    wolf_current_res_id = (intptr_t)res_id;
    wolf_query_freq_count = 0;
    wolf_query_count_this_request = 0;
}

const char* wolf_get_request_body(void) {
    if (wolf_current_req_id < 0) return "";
    return wolf_http_req_body(wolf_current_req_id);
}
const char* wolf_get_request_header(const char* key) {
    if (wolf_current_req_id < 0 || !key) return "";
    return wolf_http_req_header(wolf_current_req_id, key);
}
const char* wolf_get_request_method(void) {
    if (wolf_current_req_id < 0) return "";
    return wolf_http_req_method(wolf_current_req_id);
}
const char* wolf_get_request_path(void) {
    if (wolf_current_req_id < 0) return "";
    return wolf_http_req_path(wolf_current_req_id);
}
const char* wolf_get_client_ip(void) {
    if (wolf_current_req_id < 0) return "";
    return wolf_http_req_client_ip(wolf_current_req_id);
}

const char* wolf_input(const char* key) {
    const char* body = wolf_get_request_body();
    if (!body || strlen(body) == 0) return "";
    if (!key || strlen(key) == 0) return body;
    return body;
}

void wolf_http_response_code(int64_t code) {
    if (wolf_current_res_id < 0) return;
    wolf_http_res_status(wolf_current_res_id, code);
}

void wolf_http_write_response(const char* body) {
    if (wolf_current_res_id < 0) return;
    wolf_http_res_header(wolf_current_res_id, "Content-Type", "application/json");
    wolf_http_res_write(wolf_current_res_id, body);
}
void wolf_http_header(const char* key, const char* value) {
    if (wolf_current_res_id < 0) return;
    wolf_http_res_header(wolf_current_res_id, key, value);
}

void wolf_http_status(int64_t code) {
    if (wolf_current_res_id < 0) return;
    wolf_http_res_status(wolf_current_res_id, code);
}
static int alloc_http_context(int client_fd, const char* client_ip) {
    pthread_mutex_lock(&http_mutex);
    for (int i = 0; i < MAX_CONCURRENT_REQUESTS; i++) {
        if (!http_contexts[i].active) {
            memset(&http_contexts[i], 0, sizeof(wolf_http_context_t));
            http_contexts[i].active      = 1;
            http_contexts[i].client_fd   = client_fd;
            if (client_ip) {
                strncpy(http_contexts[i].client_ip, client_ip, sizeof(http_contexts[i].client_ip) - 1);
            }
            http_contexts[i].status_code = 200;
            pthread_mutex_unlock(&http_mutex);
            return i;
        }
    }
    pthread_mutex_unlock(&http_mutex);
    return -1;
}

/* ================================================================
 * wolf_engine_register_ws_fd — Fix #3: WebSocket fd ownership bridge
 *
 * Called by the new Thread-Per-Core engine (wolf_http_engine.c) after
 * a WebSocket handshake completes. Transfers the fd into the legacy
 * http_contexts[] table so the WS poller can own and manage the
 * long-lived connection.
 *
 * The engine MUST NOT close client_fd after calling this — ownership
 * transfer the metadata pointers themselves but DEEP COPY them so they
 * survive the engine's arena reset.
 *
 * Returns the allocated context slot id, or -1 if the table is full.
 * ================================================================ */
int wolf_engine_register_ws_fd(int fd, const char* method, const char* path, 
                               const char* query, const char* ws_key, 
                               const char* client_ip) {
    int id = alloc_http_context(fd, client_ip);
    if (id < 0) {
        /* No free slot — close fd to prevent a leak */
        fprintf(stderr, "[WOLF-WS] register_ws_fd: context table full, closing fd=%d\n", fd);
        close(fd);
        return -1;
    }

    pthread_mutex_lock(&http_mutex);
    wolf_http_context_t* ctx = &http_contexts[id];
    ctx->is_websocket  = 1;
    ctx->ws_state      = 0;
    ctx->ws_header_len = 2;
    ctx->ws_header_pos = 0;
    ctx->ws_payload_pos = 0;

    /* Deep copy metadata so it survives the HTTP arena reset */
    if (method) ctx->method = strdup(method);
    if (path)   ctx->path   = strdup(path);
    if (query)  ctx->query  = strdup(query);

    /* Copy ws_key for any post-handshake use (e.g. ping/pong validation) */
    if (ws_key) {
        strncpy(ctx->ws_key_buf, ws_key, sizeof(ctx->ws_key_buf) - 1);
        ctx->ws_key = ctx->ws_key_buf;
    }
    pthread_mutex_unlock(&http_mutex);

    /* Register with the WS poller so it starts receiving events for this fd */
    wolf_ws_poller_add(fd, id);

    fprintf(stderr, "[WOLF-WS] fd=%d registered into WS poller as slot %d\n", fd, id);
    return id;
}

static void free_http_context(int id) {
    if (id < 0 || id >= MAX_CONCURRENT_REQUESTS) return;
    pthread_mutex_lock(&http_mutex);
    wolf_http_context_t* ctx = &http_contexts[id];
    
    /* 
     * NOTE: For WebSockets, we MUST free the heap-allocated metadata copies
     * created in register_ws_fd. For standard HTTP (legacy), these are
     * arena-allocated and handled by wolf_req_arena_flush().
     */
    if (ctx->is_websocket) {
        if (ctx->method) free(ctx->method);
        if (ctx->path)   free(ctx->path);
        if (ctx->query)  free(ctx->query);
        if (ctx->body)   free(ctx->body);
    }
    ctx->method = NULL;
    ctx->path   = NULL;
    ctx->query  = NULL;
    ctx->body   = NULL;
    ctx->header_count = 0;
    memset(ctx->header_htab, -1, sizeof(ctx->header_htab));
    ctx->res_header_count = 0;
    ctx->res_body = NULL;
    
    /* Free Phoenix Channels context */
    for (int r = 0; r < ctx->ws_room_count; r++) {
        if (ctx->ws_rooms[r]) free(ctx->ws_rooms[r]);
        ctx->ws_rooms[r] = NULL;
    }
    ctx->ws_room_count = 0;
    if (ctx->ws_presence_id) {
        free(ctx->ws_presence_id);
        ctx->ws_presence_id = NULL;
    }

    ctx->active = 0;
    
    pthread_mutex_unlock(&http_mutex);
}

/* ---------------------------------------------------------------
 * wolfBMH — Boyer-Moore-Horspool search for a fixed-length pattern
 * inside a binary buffer.  Returns pointer to first match or NULL.
 * Average-case complexity: O(n / m) — dramatically better than the
 * naive O(n × m) memcmp scan for large uploads.
 * --------------------------------------------------------------- */
static const char* wolfBMH(const char* haystack, size_t hay_len,
                            const char* needle,   size_t ndl_len) {
    if (ndl_len == 0 || ndl_len > hay_len) return NULL;
    /* Build bad-character shift table */
    size_t skip[256];
    for (size_t i = 0; i < 256; i++) skip[i] = ndl_len;
    for (size_t i = 0; i < ndl_len - 1; i++)
        skip[(unsigned char)needle[i]] = ndl_len - 1 - i;
    /* Search */
    size_t i = ndl_len - 1;
    while (i < hay_len) {
        size_t j = ndl_len - 1;
        size_t k = i;
        while (j < ndl_len && haystack[k] == needle[j]) {
            if (j == 0) return haystack + k;
            j--; k--;
        }
        i += skip[(unsigned char)haystack[i]];
    }
    return NULL;
}

/* ---------------------------------------------------------------
 * wolf_parse_multipart — parse multipart/form-data body.
 * Boundary is extracted from the Content-Type header value, e.g.:
 *   "multipart/form-data; boundary=----WebKitFormBoundaryXXX"
 * All memory allocated via wolf_req_alloc (per-request arena).
 * Boundary search uses Boyer-Moore-Horspool (O(n/m) average).
 * --------------------------------------------------------------- */
static void wolf_parse_multipart(wolf_http_context_t* ctx,
                                  const char* ct_header,
                                  const char* body, size_t body_len) {
    /* Extract boundary string */
    const char* bp = strstr(ct_header, "boundary=");
    if (!bp) return;
    bp += 9;
    /* Strip optional quotes */
    char boundary[256];
    size_t bi = 0;
    while (*bp && *bp != ';' && *bp != '\r' && *bp != '\n' && bi < 254) {
        if (*bp != '"') { boundary[bi++] = *bp; }
        bp++;
    }
    boundary[bi] = '\0';
    if (bi == 0) return;

    /* Full delimiter: "--" + boundary */
    char delim[260];
    snprintf(delim, sizeof(delim), "--%s", boundary);
    size_t delim_len = strlen(delim);

    const char* p   = body;
    const char* end = body + body_len;

    while (p < end && ctx->upload_count < WOLF_MAX_UPLOADS) {
        /* Boyer-Moore-Horspool: find next boundary delimiter */
        const char* part_start = wolfBMH(p, (size_t)(end - p), delim, delim_len);
        if (!part_start) break;
        p = part_start + delim_len;

        /* End-of-multipart marker: "--" after boundary */
        if (p + 2 <= end && p[0] == '-' && p[1] == '-') break;
        if (p + 2 <= end && p[0] == '\r' && p[1] == '\n') p += 2;

        /* Parse part headers until blank line */
        const char* field_name   = NULL;
        const char* filename     = NULL;
        const char* part_ct      = "application/octet-stream";
        const char* part_hdr_end = NULL;

        const char* hp = p;
        while (hp < end) {
            /* Find end of this header line */
            const char* eol = NULL;
            for (const char* s = hp; s + 1 < end; s++) {
                if (s[0] == '\r' && s[1] == '\n') { eol = s; break; }
            }
            if (eol == hp) { /* Blank line = part header end */
                part_hdr_end = eol + 2; 
                break;
            }

            /* Copy header line for parsing */
            size_t hlen = (size_t)(eol - hp);
            char* hline = (char*)wolf_req_alloc(hlen + 1);
            memcpy(hline, hp, hlen);
            hline[hlen] = '\0';

            /* Content-Disposition */
            if (strncasecmp(hline, "Content-Disposition:", 20) == 0) {
                char* np = strstr(hline, "name=");
                if (np) {
                    np += 5;
                    int quoted = (*np == '"');
                    if (quoted) np++;
                    char* ne = np;
                    while (*ne && (quoted ? *ne != '"' : (*ne != ';' && *ne != '\r'))) ne++;
                    size_t nl = (size_t)(ne - np);
                    char* nbuf = (char*)wolf_req_alloc(nl + 1);
                    memcpy(nbuf, np, nl); nbuf[nl] = '\0';
                    field_name = nbuf;
                }
                char* fp = strstr(hline, "filename=");
                if (fp) {
                    fp += 9;
                    int quoted = (*fp == '"');
                    if (quoted) fp++;
                    char* fe = fp;
                    while (*fe && (quoted ? *fe != '"' : (*fe != ';' && *fe != '\r'))) fe++;
                    size_t fl = (size_t)(fe - fp);
                    char* fbuf = (char*)wolf_req_alloc(fl + 1);
                    memcpy(fbuf, fp, fl); fbuf[fl] = '\0';
                    filename = fbuf;
                }
            }

            /* Content-Type of part */
            if (strncasecmp(hline, "Content-Type:", 13) == 0) {
                char* ctv = hline + 13;
                while (*ctv == ' ') ctv++;
                part_ct = wolf_req_strdup(ctv);
            }

            hp = eol + 2;
        }
        if (!part_hdr_end || !field_name || !filename) {
            /* Not a file part — skip */
            p = part_hdr_end ? part_hdr_end : hp;
            continue;
        }

        /* Part body: from part_hdr_end to next delimiter */
        const char* data_start = part_hdr_end;
        const char* data_end   = end;
        for (const char* s = data_start; s + delim_len + 2 <= end; s++) {
            if (s[0]=='\r' && s[1]=='\n' && memcmp(s+2, delim, delim_len)==0) {
                data_end = s; break;
            }
        }

        size_t data_size = (size_t)(data_end - data_start);
        char*  data_buf  = (char*)wolf_req_alloc(data_size + 1);
        memcpy(data_buf, data_start, data_size);
        data_buf[data_size] = '\0';

        wolf_upload_t* up = &ctx->uploads[ctx->upload_count++];
        up->field_name   = field_name;
        up->filename     = wolf_req_strdup(wolf_file_basename(filename));
        up->content_type = part_ct;
        up->data         = data_buf;
        up->size         = data_size;

        p = data_end;
    }
}

static void parse_http_request(int id, char* raw_req, size_t len) {
    wolf_http_context_t* ctx = &http_contexts[id];
    ctx->upload_count = 0;

    /* Split headers from body at \r\n\r\n */
    char* body_start = NULL;
    for (size_t i = 0; i + 3 < len; i++) {
        if (raw_req[i]=='\r' && raw_req[i+1]=='\n' &&
            raw_req[i+2]=='\r' && raw_req[i+3]=='\n') {
            raw_req[i] = '\0';
            body_start = raw_req + i + 4;
            break;
        }
    }
    size_t body_len = body_start ? (size_t)(len - (size_t)(body_start - raw_req)) : 0;
    ctx->body = wolf_req_strdup(body_start ? body_start : "");

    char* saveptr;
    char* line = strtok_r(raw_req, "\r\n", &saveptr);
    if (!line) return;
    char* l_save;
    char* method    = strtok_r(line, " ", &l_save);
    char* full_path = strtok_r(NULL, " ", &l_save);
    if (method) ctx->method = wolf_req_strdup(method);
    if (full_path) {
        char* q = strchr(full_path, '?');
        if (q) { *q = '\0'; ctx->path = wolf_req_strdup(full_path); ctx->query = wolf_req_strdup(q+1); }
        else   { ctx->path = wolf_req_strdup(full_path); ctx->query = wolf_req_strdup(""); }
        fprintf(stderr, "[DEBUG] ctx->path = '%s'\n", ctx->path);
    }
    const char* content_type_val = NULL;
    const char* upgrade_val = NULL;
    const char* ws_key_val = NULL;
    while ((line = strtok_r(NULL, "\r\n", &saveptr))) {
        char* colon = strchr(line, ':');
        if (colon && ctx->header_count < 32) {
            *colon = '\0'; char* val = colon + 1; while (*val==' ') val++;
            ctx->header_keys[ctx->header_count] = wolf_req_strdup(line);
            ctx->header_vals[ctx->header_count] = wolf_req_strdup(val);
            if (strcasecmp(line, "Content-Type") == 0) content_type_val = ctx->header_vals[ctx->header_count];
            if (strcasecmp(line, "Upgrade") == 0) upgrade_val = ctx->header_vals[ctx->header_count];
            if (strcasecmp(line, "Sec-WebSocket-Key") == 0) ws_key_val = ctx->header_vals[ctx->header_count];
            wolf_header_htab_insert(ctx->header_htab, ctx->header_count, line);
            ctx->header_count++;
        }
    }
    if (upgrade_val && strcasecmp(upgrade_val, "websocket") == 0 && ws_key_val) {
        ctx->is_websocket = 1;
        ctx->ws_key = wolf_req_strdup(ws_key_val);
    }

    /* If multipart body, parse uploads */
    if (body_start && body_len > 0 && content_type_val &&
        strstr(content_type_val, "multipart/form-data")) {
        wolf_parse_multipart(ctx, content_type_val, body_start, body_len);
    } else {
    }
}

#ifndef WOLF_REQUEST_TIMEOUT_SEC
#endif

void* wolf_ws_on_message(void* handler) {
    global_ws_handler = (wolf_ws_handler_t)handler;
    return NULL;
}

void* wolf_ws_on_close(void* handler) {
    global_ws_close_handler = (wolf_ws_handler_t)handler;
    return NULL;
}

/* Max string lengths for WS room names and presence IDs — prevent DoS/OOB */
#define WOLF_WS_ROOM_MAX_LEN    64
#define WOLF_WS_USERID_MAX_LEN 128

void wolf_ws_broadcast(const char* message) {
    if (!message) return;
    /* Fix #1: snapshot active fds under lock then write() OUTSIDE the lock.
     * write() can block on a full TCP send buffer — holding http_mutex while
     * blocked lets a single slow client freeze the entire WS subsystem. */
    int fds[MAX_CONCURRENT_REQUESTS];
    int count = 0;
    pthread_mutex_lock(&http_mutex);
    for (int i = 0; i < MAX_CONCURRENT_REQUESTS; i++) {
        if (http_contexts[i].active &&
            http_contexts[i].is_websocket &&
            http_contexts[i].client_fd > 0) {
            fds[count++] = http_contexts[i].client_fd;
        }
    }
    pthread_mutex_unlock(&http_mutex);
    /* Build WS frame header once, send to each fd outside lock */
    size_t len = strlen(message);
    unsigned char hdr[10]; int hlen = 0;
    hdr[0] = 0x81;
    if (len <= 125)       { hdr[1] = (unsigned char)len; hlen = 2; }
    else if (len <= 65535){ hdr[1] = 126; hdr[2]=(len>>8)&0xFF; hdr[3]=len&0xFF; hlen=4; }
    else                  { hdr[1] = 127; for(int i=0;i<8;i++) hdr[9-i]=(len>>(i*8))&0xFF; hlen=10; }
    for (int i = 0; i < count; i++) {
        write(fds[i], hdr, hlen);
        if (len > 0) write(fds[i], message, len);
    }
}

void wolf_ws_join(int64_t req_id, const char* room) {
    /* Fix #8: strip tag bit so WS handlers can call with tagged IDs */
    if (req_id & WOLF_ID_TAG_WS) req_id &= ~WOLF_ID_TAG_WS;
    if (req_id < 0 || req_id >= MAX_CONCURRENT_REQUESTS) return;
    /* Fix #9: enforce max room name length to prevent memory DoS */
    if (!room || strlen(room) > WOLF_WS_ROOM_MAX_LEN) return;
    pthread_mutex_lock(&http_mutex);
    wolf_http_context_t* ctx = &http_contexts[req_id];
    if (ctx->active && ctx->is_websocket && ctx->ws_room_count < 8) {
        /* Prevent duplicate joins */
        int exists = 0;
        for (int r = 0; r < ctx->ws_room_count; r++) {
            if (ctx->ws_rooms[r] && strcmp(ctx->ws_rooms[r], room) == 0) {
                exists = 1; break;
            }
        }
        if (!exists) {
            ctx->ws_rooms[ctx->ws_room_count++] = strdup(room);
        }
    }
    pthread_mutex_unlock(&http_mutex);
}

void wolf_ws_broadcast_to(const char* room, const char* message) {
    if (!room || !message) return;
    /* Fix #1: same snapshot pattern as wolf_ws_broadcast */
    int fds[MAX_CONCURRENT_REQUESTS];
    int count = 0;
    pthread_mutex_lock(&http_mutex);
    for (int i = 0; i < MAX_CONCURRENT_REQUESTS; i++) {
        if (http_contexts[i].active &&
            http_contexts[i].is_websocket &&
            http_contexts[i].client_fd > 0) {
            for (int r = 0; r < http_contexts[i].ws_room_count; r++) {
                if (http_contexts[i].ws_rooms[r] &&
                    strcmp(http_contexts[i].ws_rooms[r], room) == 0) {
                    fds[count++] = http_contexts[i].client_fd;
                    break;
                }
            }
        }
    }
    pthread_mutex_unlock(&http_mutex);
    size_t len = strlen(message);
    unsigned char hdr[10]; int hlen = 0;
    hdr[0] = 0x81;
    if (len <= 125)       { hdr[1] = (unsigned char)len; hlen = 2; }
    else if (len <= 65535){ hdr[1] = 126; hdr[2]=(len>>8)&0xFF; hdr[3]=len&0xFF; hlen=4; }
    else                  { hdr[1] = 127; for(int i=0;i<8;i++) hdr[9-i]=(len>>(i*8))&0xFF; hlen=10; }
    for (int i = 0; i < count; i++) {
        write(fds[i], hdr, hlen);
        if (len > 0) write(fds[i], message, len);
    }
}

void wolf_presence_track(int64_t req_id, const char* user_id) {
    /* Fix #8: strip tag bit so WS handlers can call with tagged IDs */
    if (req_id & WOLF_ID_TAG_WS) req_id &= ~WOLF_ID_TAG_WS;
    if (req_id < 0 || req_id >= MAX_CONCURRENT_REQUESTS) return;
    /* Fix #9: cap user_id length to prevent memory DoS and presence_list overflow */
    if (!user_id || strlen(user_id) > WOLF_WS_USERID_MAX_LEN) return;
    pthread_mutex_lock(&http_mutex);
    wolf_http_context_t* ctx = &http_contexts[req_id];
    if (ctx->active && ctx->is_websocket) {
        if (ctx->ws_presence_id) free(ctx->ws_presence_id);
        ctx->ws_presence_id = strdup(user_id);
    }
    pthread_mutex_unlock(&http_mutex);
}

/* Inline JSON escaping for presence IDs (avoids dependency on wolf_json_escape
 * which is defined later in the file). Only escapes \ and " as required by RFC 8259. */
static void wolf_presence_json_escape(char* dst, size_t dst_cap, const char* src) {
    size_t out = 0;
    while (*src && out + 3 < dst_cap) {
        if (*src == '"' || *src == '\\') {
            if (out + 3 >= dst_cap) break;
            dst[out++] = '\\';
        }
        dst[out++] = *src++;
    }
    dst[out] = '\0';
}

const char* wolf_presence_list(const char* room) {
    if (!room) return "[]";

    /* Fix #2/#12: two-pass approach — compute exact required size first,
     * then allocate precisely. Also JSON-escape presence IDs before writing.
     * Each entry worst-case: '"' + (USERID_MAX_LEN*2 escaped) + '",'. */
    const size_t MAX_ENTRY = WOLF_WS_USERID_MAX_LEN * 2 + 4;

    pthread_mutex_lock(&http_mutex);

    /* Pass 1: count matching entries */
    int match_count = 0;
    for (int i = 0; i < MAX_CONCURRENT_REQUESTS; i++) {
        wolf_http_context_t* ctx = &http_contexts[i];
        if (!ctx->active || !ctx->is_websocket || !ctx->ws_presence_id) continue;
        int match = (strcmp(room, "global") == 0);
        if (!match) {
            for (int r = 0; r < ctx->ws_room_count; r++) {
                if (ctx->ws_rooms[r] && strcmp(ctx->ws_rooms[r], room) == 0) { match = 1; break; }
            }
        }
        if (match) match_count++;
    }

    /* Allocate exactly: '[' + count*(MAX_ENTRY+1 for comma) + ']' + NUL */
    size_t buf_size = 2 + (size_t)match_count * (MAX_ENTRY + 1) + 2;
    char* result = (char*)wolf_req_alloc(buf_size);
    if (!result) { pthread_mutex_unlock(&http_mutex); return "[]"; }

    /* Pass 2: build JSON array */
    char* p = result;
    *p++ = '[';
    int written = 0;
    char escaped[WOLF_WS_USERID_MAX_LEN * 2 + 2];
    for (int i = 0; i < MAX_CONCURRENT_REQUESTS; i++) {
        wolf_http_context_t* ctx = &http_contexts[i];
        if (!ctx->active || !ctx->is_websocket || !ctx->ws_presence_id) continue;
        int match = (strcmp(room, "global") == 0);
        if (!match) {
            for (int r = 0; r < ctx->ws_room_count; r++) {
                if (ctx->ws_rooms[r] && strcmp(ctx->ws_rooms[r], room) == 0) { match = 1; break; }
            }
        }
        if (!match) continue;
        if (written > 0) *p++ = ',';
        *p++ = '"';
        wolf_presence_json_escape(escaped, sizeof(escaped), ctx->ws_presence_id);
        size_t el = strlen(escaped);
        memcpy(p, escaped, el); p += el;
        *p++ = '"';
        written++;
    }
    pthread_mutex_unlock(&http_mutex);
    *p++ = ']';
    *p   = '\0';
    return result;
}

void wolf_ws_close(int64_t req_id) {
    /* Fix #8: strip tag bit so WS handlers can safely call with tagged IDs */
    if (req_id & WOLF_ID_TAG_WS) req_id &= ~WOLF_ID_TAG_WS;
    if (req_id < 0 || req_id >= MAX_CONCURRENT_REQUESTS) return;
    wolf_http_context_t* ctx = &http_contexts[req_id];
    if (!ctx->active || ctx->client_fd <= 0) return;

    /* Send WebSocket close frame (opcode 0x08) */
    unsigned char close_frame[2] = {0x88, 0x00};
    write(ctx->client_fd, close_frame, 2);

    /* Give client 1s to acknowledge before forcing close */
    struct timeval tv = {1, 0};
    setsockopt(ctx->client_fd, SOL_SOCKET, SO_RCVTIMEO,
               (const char*)&tv, sizeof(tv));

    /* Drain any remaining data */
    char drain_buf[128];
    while (read(ctx->client_fd, drain_buf, sizeof(drain_buf)) > 0);

    close(ctx->client_fd);
    free_http_context(req_id);
}

void* wolf_ws_send(int64_t req_id, const char* message) {
    /* Fix #8: strip tag bit so WS handlers can safely call with tagged IDs */
    if (req_id & WOLF_ID_TAG_WS) req_id &= ~WOLF_ID_TAG_WS;
    if (req_id < 0 || req_id >= MAX_CONCURRENT_REQUESTS) return NULL;
    wolf_http_context_t* ctx = &http_contexts[req_id];
    if (!ctx->active || ctx->client_fd <= 0) return NULL;

    size_t len = message ? strlen(message) : 0;
    unsigned char header[10];
    int header_len = 0;

    header[0] = 0x81; // FIN + Text
    if (len <= 125) {
        header[1] = (unsigned char)len;
        header_len = 2;
    } else if (len <= 65535) {
        header[1] = 126;
        header[2] = (len >> 8) & 0xFF;
        header[3] = len & 0xFF;
        header_len = 4;
    } else {
        header[1] = 127;
        for (int i = 0; i < 8; i++) {
            header[9-i] = (len >> (i*8)) & 0xFF;
        }
        header_len = 10;
    }

    write(ctx->client_fd, header, header_len);
    if (len > 0) write(ctx->client_fd, message, len);
    return NULL;
}


static void* http_worker(void* arg) {
#if !defined(WOLF_DB_POSTGRES) && !defined(WOLF_DB_MSSQL)
    mysql_thread_init();
#endif

    int id = (int)(intptr_t)arg;
    wolf_http_context_t* ctx = &http_contexts[id];

    /* ---- Rule 1: Idle-connection timeout via SO_RCVTIMEO (30s) ---- */
    struct timeval tv;
    tv.tv_sec  = WOLF_REQUEST_TIMEOUT_SEC; /* 30s default */
    tv.tv_usec = 0;
    setsockopt(ctx->client_fd, SOL_SOCKET, SO_RCVTIMEO,
               (const char*)&tv, sizeof(tv));

    /* ---- Keep-Alive request loop ---- */
    /* Each iteration handles one HTTP request on the same TCP connection */
    int keep_alive  = 1;
    int req_count   = 0; /* Rule 3: track requests served on this connection */

    while (keep_alive && !__atomic_load_n(&wolf_shutdown_requested, __ATOMIC_ACQUIRE)) {

        /* --- Reset per-request state without reallocating the slot --- */
        ctx->method           = NULL;
        ctx->path             = NULL;
        ctx->query            = NULL;
        ctx->body             = NULL;
        ctx->header_count     = 0;
        ctx->status_code      = 200;
        ctx->res_header_count = 0;
        ctx->res_body         = NULL;
        ctx->is_websocket     = 0;
        ctx->ws_key           = NULL;
        ctx->upload_count     = 0;

        /* Reset the arena for this request */
        wolf_req_arena_flush();
        wolf_req_arena_init();
        wolf_set_current_context((void*)(intptr_t)id, (void*)(intptr_t)id);

        /* --- Read one HTTP request --- */
        char buffer[WOLF_MAX_REQUEST_SIZE];
        memset(buffer, 0, sizeof(buffer));
        ssize_t bytes_read = read(ctx->client_fd, buffer, sizeof(buffer) - 1);

        if (bytes_read == 0) {
            /* Client closed connection cleanly */
            break;
        }

        if (bytes_read < 0) {
            if (errno == EAGAIN || errno == EWOULDBLOCK) {
                /* Idle timeout — send 408 and close */
                const char* timeout_resp =
                    "HTTP/1.1 408 Request Timeout\r\n"
                    "Content-Length: 0\r\n"
                    "Connection: close\r\n\r\n";
                write(ctx->client_fd, timeout_resp, strlen(timeout_resp));
                WOLF_LOG("[WOLF-HTTP] request timeout on fd=%d\n", ctx->client_fd);
            }
            /* ECONNRESET, EBADF, etc. — just close */
            break;
        }

        /* --- Parse and check for WebSocket upgrade --- */
        parse_http_request(id, buffer, bytes_read);

        if (ctx->is_websocket) {
            /* WebSocket handshake — hand off to poller and stop looping */
            char magic[] = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";
            char combined[256];
            snprintf(combined, sizeof(combined), "%s%s", ctx->ws_key, magic);
            unsigned char hash[20];
            EVP_MD_CTX *mdctx = EVP_MD_CTX_new();
            EVP_DigestInit_ex(mdctx, EVP_sha1(), NULL);
            EVP_DigestUpdate(mdctx, combined, strlen(combined));
            EVP_DigestFinal_ex(mdctx, hash, NULL);
            EVP_MD_CTX_free(mdctx);
            const char* accept_key = wolf_base64_encode_bin((const char*)hash, 20);
            char res[512];
            snprintf(res, sizeof(res),
                     "HTTP/1.1 101 Switching Protocols\r\n"
                     "Upgrade: websocket\r\n"
                     "Connection: Upgrade\r\n"
                     "Sec-WebSocket-Accept: %s\r\n\r\n",
                     accept_key);
            write(ctx->client_fd, res, strlen(res));
            wolf_ws_poller_add(ctx->client_fd, id);

            __atomic_fetch_sub(&wolf_active_requests, 1, __ATOMIC_SEQ_CST);
            if (__atomic_load_n(&wolf_shutdown_requested, __ATOMIC_ACQUIRE) && wolf_active_requests == 0) {
                pthread_mutex_lock(&wolf_drain_mutex);
                pthread_cond_signal(&wolf_drain_cond);
                pthread_mutex_unlock(&wolf_drain_mutex);
            }
#if !defined(WOLF_DB_POSTGRES) && !defined(WOLF_DB_MSSQL)
            mysql_thread_end();
#endif
            return NULL;
        }

        /* --- Rule 3: Max requests per connection limit --- */
        req_count++;
        if (req_count >= WOLF_KEEPALIVE_MAX_REQUESTS) {
            keep_alive = 0; /* Signal close after this response */
        }

        /* --- Detect client keep-alive preference --- */
        /* Default: HTTP/1.1 defaults to keep-alive; HTTP/1.0 defaults to close */
        int client_wants_close = 0;
        for (int i = 0; i < ctx->header_count; i++) {
            if (ctx->header_keys[i] &&
                strcasecmp(ctx->header_keys[i], "Connection") == 0) {
                if (ctx->header_vals[i] &&
                    strcasecmp(ctx->header_vals[i], "close") == 0) {
                    client_wants_close = 1;
                }
                break;
            }
        }
        /* If client sent close, stop after this request */
        if (client_wants_close) keep_alive = 0;

        /* --- Intercept /dash for Telemetry Dashboard --- */
        if (ctx->path && strcmp(ctx->path, "/dash") == 0) {
            ctx->status_code = 200;
            const size_t json_cap = 65536;
            char* json = wolf_req_alloc(json_cap);
            if (json) {
                char* p = json;
                char* end = json + json_cap - 1; /* reserve 1 byte for ']' + '\0' */
                *p++ = '[';
                int first = 1;
                for (int i = 0; i < WOLF_MAX_METRICS; i++) {
                    if (atomic_load(&wolf_metrics_registry[i].key_ptr)) {
                        char buf[256];
                        int n = snprintf(buf, sizeof(buf), "%s{\"name\":\"%s\",\"count\":%ld}",
                            first ? "" : ",",
                            wolf_metrics_registry[i].name,
                            (long)atomic_load(&wolf_metrics_registry[i].count));
                        if (n > 0 && p + n < end) {
                            memcpy(p, buf, n);
                            p += n;
                        }
                        first = 0;
                    }
                }
                if (p < end) *p++ = ']';
                *p = '\0';
                ctx->res_body = json;
            } else {
                ctx->res_body = "[]";
            }
            // Standard wolf_http_res_header operates via req_arena internally and expands safe limits
            int cur_hdr = ctx->res_header_count;
            if (cur_hdr < WOLF_HTTP_MAX_HEADERS) {
                ctx->res_header_keys[cur_hdr] = wolf_req_strdup("Content-Type");
                ctx->res_header_vals[cur_hdr] = wolf_req_strdup("application/json");
                ctx->res_header_count++;
            }
        }
        /* --- Invoke the Wolf user handler --- */
        else if (global_wolf_handler) {
            global_wolf_handler((int64_t)id, (int64_t)id);
            /* BUG-052: check thread-local error after handler */
            if (wolf_has_error()) {
                ctx->status_code = 500;
                ctx->res_body = "500 Internal Server Error (DB pool exhausted / query corrupted)";
                fprintf(stderr, "[WOLF-HTTP] 500 Internal Server Error: %s\n", wolf_get_error());
            }
        }

        /* --- Build and send response (single writev syscall) --- */
        const char* status_text = "OK";
        switch(ctx->status_code) {
            case 201: status_text = "Created"; break;
            case 204: status_text = "No Content"; break;
            case 301: status_text = "Moved Permanently"; break;
            case 302: status_text = "Found"; break;
            case 400: status_text = "Bad Request"; break;
            case 401: status_text = "Unauthorized"; break;
            case 403: status_text = "Forbidden"; break;
            case 404: status_text = "Not Found"; break;
            case 500: status_text = "Internal Server Error"; break;
            case 503: status_text = "Service Unavailable"; break;
        }

        int body_len = ctx->res_body ? (int)strlen(ctx->res_body) : 0;
        const char* conn_hdr = keep_alive ? "keep-alive" : "close";

        char hdr_buf[4096];
        int hdr_len = 0;
        hdr_len += snprintf(hdr_buf + hdr_len, sizeof(hdr_buf) - hdr_len,
                            "HTTP/1.1 %d %s\r\n", ctx->status_code, status_text);
        for (int i = 0; i < ctx->res_header_count; i++) {
            hdr_len += snprintf(hdr_buf + hdr_len, sizeof(hdr_buf) - hdr_len,
                                "%s: %s\r\n",
                                ctx->res_header_keys[i], ctx->res_header_vals[i]);
        }
        hdr_len += snprintf(hdr_buf + hdr_len, sizeof(hdr_buf) - hdr_len,
                            "Content-Length: %d\r\nConnection: %s\r\n\r\n",
                            body_len, conn_hdr);

        if (body_len > 0) {
            struct iovec iov[2];
            iov[0].iov_base = hdr_buf;
            iov[0].iov_len  = hdr_len;
            iov[1].iov_base = (void*)ctx->res_body;
            iov[1].iov_len  = body_len;
            writev(ctx->client_fd, iov, 2);
        } else {
            write(ctx->client_fd, hdr_buf, hdr_len);
        }

    } /* end keep-alive loop */

    close(ctx->client_fd);
    free_http_context(id);
    wolf_req_arena_flush();

    /* Decrement in-flight counter AFTER cleanup */
    __atomic_fetch_sub(&wolf_active_requests, 1, __ATOMIC_SEQ_CST);
    if (__atomic_load_n(&wolf_shutdown_requested, __ATOMIC_ACQUIRE) && wolf_active_requests == 0) {
        pthread_mutex_lock(&wolf_drain_mutex);
        pthread_cond_signal(&wolf_drain_cond);
        pthread_mutex_unlock(&wolf_drain_mutex);
    }

#if !defined(WOLF_DB_POSTGRES) && !defined(WOLF_DB_MSSQL)
    mysql_thread_end();
#endif
    return NULL;
}


/* Phase 2: WolfScheduler and io_uring HTTP Engine */
#include "wolf_numa.c"
#include "wolf_uring.c"
#include "wolf_http_engine.c"
#include "wolf_http_parser.c"
#include "wolf_scheduler.c"
#include "wolf_mailer.c"

#endif /* WOLF_HAS_HTTP_ENGINE — end of HTTP server block */

/* --- Request API (requires HTTP server context) --- */
#if WOLF_HAS_HTTP_ENGINE

const char* wolf_http_req_method(int64_t req_id) {
    if (req_id & WOLF_ID_TAG_WS) {
        int64_t idx = req_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS) return "";
        return http_contexts[idx].method ? http_contexts[idx].method : "";
    }
    extern __thread void* wolf_active_ctx;
    if (wolf_active_ctx) {
        WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
        return ctx->method ? ctx->method : "";
    }
    return "";
}

const char* wolf_http_req_client_ip(int64_t req_id) {
    if (req_id & WOLF_ID_TAG_WS) {
        int64_t idx = req_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS) return "";
        return http_contexts[idx].client_ip[0] ? http_contexts[idx].client_ip : "";
    }
    extern __thread void* wolf_active_ctx;
    if (wolf_active_ctx) {
        WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
        return ctx->client_ip[0] ? ctx->client_ip : "";
    }
    return "";
}
const char* wolf_http_req_path(int64_t req_id) {
    if (req_id & WOLF_ID_TAG_WS) {
        int64_t idx = req_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS) return "";
        return http_contexts[idx].path ? http_contexts[idx].path : "";
    }
    extern __thread void* wolf_active_ctx;
    if (wolf_active_ctx) {
        WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
        return ctx->path ? ctx->path : "";
    }
    return "";
}
const char* wolf_http_req_query(int64_t req_id, const char* key) {
    char* query = NULL;
    if (req_id & WOLF_ID_TAG_WS) {
        int64_t idx = req_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS || !key) return "";
        query = http_contexts[idx].query;
    } else {
        extern __thread void* wolf_active_ctx;
        if (wolf_active_ctx) {
            WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
            query = ctx->query;
        }
    }

    if (!query) return "";
    char* q_copy = wolf_req_strdup(query);
    char* saveptr;
    char* pair = strtok_r(q_copy, "&", &saveptr);
    while (pair) {
        char* eq = strchr(pair, '=');
        if (eq) { *eq = '\0'; if (strcmp(pair, key)==0) return wolf_req_strdup(eq+1); }
        pair = strtok_r(NULL, "&", &saveptr);
    }
    return "";
}
const char* wolf_http_req_header(int64_t req_id, const char* key) {
    if (!key) return "";
    if (req_id & WOLF_ID_TAG_WS) {
        int64_t idx = req_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS) return "";
        wolf_http_context_t* ctx = &http_contexts[idx];
        return wolf_header_htab_get(ctx->header_htab, ctx->header_keys, ctx->header_vals, key);
    } else {
        extern __thread void* wolf_active_ctx;
        if (wolf_active_ctx) {
            WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
            return wolf_header_htab_get(ctx->header_htab, ctx->header_keys, ctx->header_vals, key);
        }
        return "";
    }
}
const char* wolf_http_req_body(int64_t req_id) {
    if (req_id & WOLF_ID_TAG_WS) {
        int64_t idx = req_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS) return "";
        return http_contexts[idx].body ? http_contexts[idx].body : "";
    }
    extern __thread void* wolf_active_ctx;
    if (wolf_active_ctx) {
        WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
        return ctx->body ? ctx->body : "";
    }
    return "";
}

static const char WOLF_B64_CHARS[] = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
static char* wolf_base64_encode_bin(const char* data, size_t len) {
    if (!data || len == 0) return wolf_req_strdup("");
    size_t out_len = 4 * ((len + 2) / 3);
    char* out = (char*)wolf_req_alloc(out_len + 1);
    char* p = out;
    for (size_t i = 0; i < len; i += 3) {
        uint32_t n = ((uint32_t)(unsigned char)data[i]) << 16;
        if (i + 1 < len) n |= ((uint32_t)(unsigned char)data[i+1]) << 8;
        if (i + 2 < len) n |= (uint32_t)(unsigned char)data[i+2];
        *p++ = WOLF_B64_CHARS[(n >> 18) & 0x3F];
        *p++ = WOLF_B64_CHARS[(n >> 12) & 0x3F];
        *p++ = (i + 1 < len) ? WOLF_B64_CHARS[(n >> 6) & 0x3F] : '=';
        *p++ = (i + 2 < len) ? WOLF_B64_CHARS[n & 0x3F] : '=';
    }
    *p = '\0';
    return out;
}

/* Returns JSON object with upload metadata, or "" if not found.
 * Format: {"name":"photo.jpg","type":"image/jpeg","size":12345,"data":"<base64>"}
 * The caller can then json_decode() it and use Wolf_File::Save() to persist. */
const char* wolf_http_req_file(int64_t req_id, const char* field_name) {
    /* File uploads are only valid on standard HTTP (engine) contexts, not WS */
    if (req_id & WOLF_ID_TAG_WS) return "";
    if (req_id < 0 || req_id >= MAX_CONCURRENT_REQUESTS || !field_name) {
        return "";
    }
    extern __thread void* wolf_active_ctx;
    if (!wolf_active_ctx) return "";
    WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
    for (int i = 0; i < ctx->upload_count; i++) {
        wolf_upload_t* up = &ctx->uploads[i];
        if (strcmp(up->field_name, field_name) == 0) {
            /* Base64-encode the raw bytes using binary size */
            const char* b64 = wolf_base64_encode_bin(up->data, up->size);
            /* Build compact JSON using arena-based string buffer */
            wolf_strbuf_t* buf = wolf_strbuf_new();
            char sizebuf[32];
            snprintf(sizebuf, sizeof(sizebuf), "%zu", up->size);
            wolf_strbuf_append(buf, "{");
            wolf_strbuf_append(buf, "\"name\":\""); wolf_strbuf_append(buf, up->filename);     wolf_strbuf_append(buf, "\",");
            wolf_strbuf_append(buf, "\"type\":\""); wolf_strbuf_append(buf, up->content_type); wolf_strbuf_append(buf, "\",");
            wolf_strbuf_append(buf, "\"size\":");  wolf_strbuf_append(buf, sizebuf);           wolf_strbuf_append(buf, ",");
            wolf_strbuf_append(buf, "\"data\":\""); wolf_strbuf_append(buf, b64 ? b64 : "");  wolf_strbuf_append(buf, "\"");
            wolf_strbuf_append(buf, "}");
            const char* result = wolf_req_strdup(buf->data);
            return result;
        }
    }
    return "";
}

int64_t wolf_http_req_file_count(int64_t req_id) {
    /* File uploads are only valid on standard HTTP (engine) contexts, not WS */
    if (req_id & WOLF_ID_TAG_WS) return 0;
    extern __thread void* wolf_active_ctx;
    if (wolf_active_ctx) {
        WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
        return (int64_t)ctx->upload_count;
    }
    return 0;
}

/* --- Response API --- */

void wolf_http_res_header(int64_t res_id, const char* key, const char* value) {
    if (!key || !value) return;
    if (res_id & WOLF_ID_TAG_WS) {
        /* WS context: lives in http_contexts[], not wolf_core_ctxs[] */
        int64_t idx = res_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS) return;
        wolf_http_context_t* ctx = &http_contexts[idx];
        if (ctx->res_header_count < 32) {
            ctx->res_header_keys[ctx->res_header_count] = wolf_req_strdup(key);
            ctx->res_header_vals[ctx->res_header_count] = wolf_req_strdup(value);
            ctx->res_header_count++;
        }
        return;
    }
    extern __thread void* wolf_active_ctx;
    if (wolf_active_ctx) {
        WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
        if (ctx->res_header_count < 32) {
            char* header_key = ctx->arena
                ? wolf_arena_strdup(ctx->arena, key)
                : wolf_req_strdup(key);
            char* header_value = ctx->arena
                ? wolf_arena_strdup(ctx->arena, value)
                : wolf_req_strdup(value);
            if (!header_key || !header_value) {
                /* Never publish an incomplete header pair. CGI uses the
                 * request allocator when it has no HTTP-engine arena. */
                ctx->status_code = 500;
                return;
            }
            ctx->res_header_keys[ctx->res_header_count] = header_key;
            ctx->res_header_vals[ctx->res_header_count] = header_value;
            ctx->res_header_count++;
        }
    }
}

void wolf_http_res_status(int64_t res_id, int64_t status_code) {
    if (res_id & WOLF_ID_TAG_WS) {
        int64_t idx = res_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS) return;
        http_contexts[idx].status_code = (int)status_code;
    } else {
        extern __thread void* wolf_active_ctx;
        if (wolf_active_ctx) {
            WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
            ctx->status_code = (int)status_code;
        }
    }
}

void wolf_http_res_write(int64_t res_id, const char* body) {
    if (!body) return;
    if (res_id & WOLF_ID_TAG_WS) {
        int64_t idx = res_id & ~WOLF_ID_TAG_WS;
        if (idx < 0 || idx >= MAX_CONCURRENT_REQUESTS) return;
        wolf_http_context_t* ctx = &http_contexts[idx];
        if (ctx->res_body) {
            size_t old_len = strlen(ctx->res_body);
            size_t new_len = strlen(body);
            char* new_body = wolf_req_alloc(old_len + new_len + 1);
            memcpy(new_body, ctx->res_body, old_len);
            memcpy(new_body + old_len, body, new_len + 1);
            ctx->res_body = new_body;
        } else {
            ctx->res_body = wolf_req_strdup(body);
        }
    } else {
        extern __thread void* wolf_active_ctx;
        if (wolf_active_ctx) {
            WolfConnCtx* ctx = (WolfConnCtx*)wolf_active_ctx;
            if (ctx->res_body) {
                size_t old_len = strlen(ctx->res_body);
                size_t new_len = strlen(body);
                char* new_body = NULL;
                if (ctx->arena) {
                    new_body = (char*)wolf_arena_alloc(ctx->arena, old_len + new_len + 1);
                } else {
                    new_body = wolf_req_alloc(old_len + new_len + 1);
                }
                if (new_body) {
                    memcpy(new_body, ctx->res_body, old_len);
                    memcpy(new_body + old_len, body, new_len + 1);
                    ctx->res_body = new_body;
                }
            } else {
                if (ctx->arena) {
                    ctx->res_body = wolf_arena_strdup(ctx->arena, body);
                } else {
                    ctx->res_body = wolf_req_strdup(body);
                }
            }
        }
    }
}

/* --- HTTP Client (libcurl integration) ---
 * Conditionally compiled: requires -DWOLF_HTTP_CLIENT_ENABLED.
 * Without the flag, no-op stubs at the end of this block satisfy linker. */

#ifdef WOLF_HTTP_CLIENT_ENABLED

static char* wolf_json_escape(const char* s) {
    if (!s) return "";
    size_t len = strlen(s);
    char* res = wolf_req_alloc(len * 4 + 1);
    char* p = res;
    while (*s) {
        if (*s == '"') { *p++ = '\\'; *p++ = '"'; }
        else if (*s == '\\') { *p++ = '\\'; *p++ = '\\'; }
        else if (*s == '\n') { *p++ = '\\'; *p++ = 'n'; }
        else if (*s == '\r') { *p++ = '\\'; *p++ = 'r'; }
        else if (*s == '\t') { *p++ = '\\'; *p++ = 't'; }
        else { *p++ = *s; }
        s++;
    }
    *p = '\0';
    return res;
}

/* Internal struct to pass state to curl callbacks */
typedef struct {
    WolfHTTPClientResult body;
    wolf_map_t* headers; /* parsed headers */
} WolfHTTPClientState;

static size_t wolf_http_client_header_cb(char *buffer, size_t size, size_t nitems, void *userdata) {
    size_t bytes = size * nitems;
    WolfHTTPClientState *state = (WolfHTTPClientState *)userdata;
    
    char* hdr = wolf_req_alloc(bytes + 1);
    memcpy(hdr, buffer, bytes);
    hdr[bytes] = '\0';
    
    char* colon = strchr(hdr, ':');
    if (colon) {
        *colon = '\0';
        char* key = hdr;
        char* val = colon + 1;
        while (*val == ' ') val++;
        
        char* end = val + strlen(val) - 1;
        while(end > val && (*end == '\n' || *end == '\r')) { *end = '\0'; end--; }
        
        wolf_map_set(state->headers, key, wolf_req_strdup(val));
    }
    return bytes;
}

void* wolf_http_request(const char* method, const char* url, const char* body, void* headers_map_ptr) {
    wolf_ensure_curl();
    CURL *curl;
    CURLcode res;
    WolfHTTPClientState state;
    state.body.data = malloc(1);
    state.body.size = 0;
    if (state.body.data) state.body.data[0] = '\0';
    state.headers = (wolf_map_t*)wolf_map_create();

    curl = curl_easy_init();
    if (!curl) {
        if (state.body.data) free(state.body.data);
        return NULL;
    }

    curl_easy_setopt(curl, CURLOPT_URL, url);
    curl_easy_setopt(curl, CURLOPT_CUSTOMREQUEST, method);
    if (body && strlen(body) > 0) {
        curl_easy_setopt(curl, CURLOPT_POSTFIELDS, body);
    }
    
    struct curl_slist *curl_headers = NULL;
    if (headers_map_ptr) {
        wolf_map_t* hm = NULL;
        if (wolf_is_tagged_value(headers_map_ptr)) {
            wolf_value_t* vt = (wolf_value_t*)headers_map_ptr;
            if (vt->type == WOLF_TYPE_MAP) hm = (wolf_map_t*)vt->val.ptr;
        } else {
            hm = (wolf_map_t*)headers_map_ptr;
        }
        
        if (hm && hm->size > 0 && hm->keys) {
            for (int64_t i = 0; i < hm->size; i++) {
                const char* k = hm->keys[i];
                const char* v = wolf_map_get_str(hm, k);
                if (k && v) {
                    size_t hstr_len = strlen(k) + strlen(v) + 3;
                    char* hstr = wolf_req_alloc(hstr_len);
                    snprintf(hstr, hstr_len, "%s: %s", k, v);
                    curl_headers = curl_slist_append(curl_headers, hstr);
                }
            }
        }
    }
    if (curl_headers) {
        curl_easy_setopt(curl, CURLOPT_HTTPHEADER, curl_headers);
    }

    curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, wolf_http_client_write_cb);
    curl_easy_setopt(curl, CURLOPT_WRITEDATA, (void *)&state.body);
    curl_easy_setopt(curl, CURLOPT_HEADERFUNCTION, wolf_http_client_header_cb);
    curl_easy_setopt(curl, CURLOPT_HEADERDATA, (void *)&state);
    curl_easy_setopt(curl, CURLOPT_USERAGENT, "wolf/1.0");
    curl_easy_setopt(curl, CURLOPT_TIMEOUT, 10L);
    curl_easy_setopt(curl, CURLOPT_CONNECTTIMEOUT, 5L);
    /* Fix #4: re-enable TLS peer verification — disabling it allows MITM on all
     * outbound HTTPS calls. If a custom CA is required, set CURLOPT_CAINFO instead. */
    curl_easy_setopt(curl, CURLOPT_SSL_VERIFYPEER, 1L);
    curl_easy_setopt(curl, CURLOPT_SSL_VERIFYHOST, 2L);

    res = curl_easy_perform(curl);
    long status_code = 0;
    if (res == CURLE_OK) {
        curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status_code);
    }

    if (curl_headers) curl_slist_free_all(curl_headers);
    curl_easy_cleanup(curl);

    wolf_http_response_t* h_res = (wolf_http_response_t*)wolf_req_alloc(sizeof(wolf_http_response_t));
    h_res->status = status_code;
    int64_t final_status = 0;
    if (res == CURLE_OK) {
        long response_code;
        curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &response_code);
        final_status = response_code;
    }

    /* Map C struct into a standard Wolf Map */
    void* map = wolf_map_create();
    wolf_map_set_int(map, "status", final_status);
    wolf_map_set_int(map, "error", (int64_t)res);
    
    if (state.body.data) {
        char* body_str = wolf_req_alloc(state.body.size + 1);
        memcpy(body_str, state.body.data, state.body.size);
        body_str[state.body.size] = '\0';
        free(state.body.data);
        wolf_map_set(map, "body", body_str);
    } else {
        wolf_map_set(map, "body", wolf_req_strdup(""));
    }

    /* We don't currently expose headers via the map for simplicity, but could be added */
    return map;
}

void* wolf_http_get(const char* url, void* headers_map) { return wolf_http_request("GET", url, NULL, headers_map); }
void* wolf_http_post(const char* url, const char* body, void* headers_map) { return wolf_http_request("POST", url, body, headers_map); }
void* wolf_http_put(const char* url, const char* body, void* headers_map) { return wolf_http_request("PUT", url, body, headers_map); }
void* wolf_http_delete(const char* url, void* headers_map) { return wolf_http_request("DELETE", url, NULL, headers_map); }
void* wolf_http_patch(const char* url, const char* body, void* headers_map) { return wolf_http_request("PATCH", url, body, headers_map); }

const char* wolf_http_client_res_body(void* res) {
    if (!res) return "";
    return ((wolf_http_response_t*)res)->body;
}

void* wolf_http_client_res_json(void* res) {
    if (!res) return NULL;
    return wolf_json_decode(((wolf_http_response_t*)res)->body);
}

int64_t wolf_http_client_res_status(void* res) {
    if (!res) return 0;
    wolf_map_t* m = NULL;
    if (wolf_is_tagged_value(res)) m = (wolf_map_t*)(((wolf_value_t*)res)->val.ptr);
    else m = (wolf_map_t*)res;
    if (!m) return 0;
    
    void* val_ptr = wolf_map_get(m, "status");
    if (!val_ptr) return 0;
    
    if (wolf_is_tagged_value(val_ptr)) {
        wolf_value_t* v = (wolf_value_t*)val_ptr;
        if (v->type == WOLF_TYPE_INT) return v->val.i;
    }
    return 0;
}

int64_t wolf_http_client_res_ok(void* res) {
    if (!res) return 0;
    int64_t s = ((wolf_http_response_t*)res)->status;
    return (s >= 200 && s <= 299) ? 1 : 0;
}

int64_t wolf_http_client_res_failed(void* res) {
    return !wolf_http_client_res_ok(res);
}

const char* wolf_http_client_res_header(void* res, const char* key) {
    if (!res) return "";
    wolf_http_response_t* hr = (wolf_http_response_t*)res;
    if (!hr->headers) return "";
    const char* val = wolf_map_get_str((wolf_map_t*)hr->headers, key);
    return val ? val : "";
}

/* ================================================================
 * No-op stubs for WOLF_HTTP_CLIENT_ENABLED=off
 * These let the LLVM emitter link wolf_http_request / wolf_http_get /
 * etc. without requiring libcurl in the final binary.
 * ================================================================ */
#else  /* !WOLF_HTTP_CLIENT_ENABLED */

void* wolf_http_request(const char* m, const char* u, const char* b, void* h)
    { (void)m; (void)u; (void)b; (void)h;
      fprintf(stderr, "[WOLF] wolf_http_request: HTTP client not compiled in "
                      "(rebuild with -DWOLF_HTTP_CLIENT_ENABLED)\n");
      return NULL; }
void* wolf_http_get(const char* u, void* h)               { (void)u; (void)h; return NULL; }
void* wolf_http_post(const char* u, const char* b, void* h){ (void)u; (void)b; (void)h; return NULL; }
void* wolf_http_put(const char* u, const char* b, void* h) { (void)u; (void)b; (void)h; return NULL; }
void* wolf_http_delete(const char* u, void* h)             { (void)u; (void)h; return NULL; }
void* wolf_http_patch(const char* u, const char* b, void* h){ (void)u; (void)b; (void)h; return NULL; }

const char* wolf_http_client_res_body(void* r)             { (void)r; return ""; }
void*       wolf_http_client_res_json(void* r)             { (void)r; return NULL; }
int64_t     wolf_http_client_res_status(void* r)           { (void)r; return 0; }
int64_t     wolf_http_client_res_ok(void* r)               { (void)r; return 0; }
int64_t     wolf_http_client_res_failed(void* r)           { (void)r; return 1; }
const char* wolf_http_client_res_header(void* r, const char* k) { (void)r; (void)k; return ""; }

#endif /* WOLF_HTTP_CLIENT_ENABLED */

#include <netdb.h>
#include <errno.h>

typedef struct {
    char hostname[256];
    char ip[INET_ADDRSTRLEN];
    int success;
    int main_waiting;
    pthread_mutex_t mutex;
    pthread_cond_t cond;
} wolf_dns_ctx_t;

static void* wolf_dns_worker(void* arg) {
    wolf_dns_ctx_t* ctx = (wolf_dns_ctx_t*)arg;
    struct addrinfo hints, *res;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_INET;
    
    int ret = getaddrinfo(ctx->hostname, NULL, &hints, &res);
    
    pthread_mutex_lock(&ctx->mutex);
    if (ctx->main_waiting) {
        if (ret == 0) {
            inet_ntop(res->ai_family, &((struct sockaddr_in *)res->ai_addr)->sin_addr, ctx->ip, sizeof(ctx->ip));
            ctx->success = 1;
        }
        ctx->main_waiting = 0;
        pthread_cond_signal(&ctx->cond);
        pthread_mutex_unlock(&ctx->mutex);
        if (ret == 0) freeaddrinfo(res);
    } else {
        /* Main thread timed out and left, we must free. */
        pthread_mutex_unlock(&ctx->mutex);
        pthread_mutex_destroy(&ctx->mutex);
        pthread_cond_destroy(&ctx->cond);
        free(ctx);
        if (ret == 0) freeaddrinfo(res);
    }
    return NULL;
}

const char* wolf_dns_lookup(const char* hostname) {
    if (!hostname || strlen(hostname) >= 256) return "";
    
    wolf_dns_ctx_t* ctx = (wolf_dns_ctx_t*)malloc(sizeof(wolf_dns_ctx_t));
    if (!ctx) return "";
    memset(ctx, 0, sizeof(wolf_dns_ctx_t));
    strncpy(ctx->hostname, hostname, 255);
    ctx->main_waiting = 1;
    pthread_mutex_init(&ctx->mutex, NULL);
    pthread_cond_init(&ctx->cond, NULL);
    
    pthread_t thread;
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
    
    if (pthread_create(&thread, &attr, wolf_dns_worker, ctx) != 0) {
        pthread_attr_destroy(&attr);
        pthread_mutex_destroy(&ctx->mutex);
        pthread_cond_destroy(&ctx->cond);
        free(ctx);
        return "";
    }
    pthread_attr_destroy(&attr);
    
    struct timespec ts;
    clock_gettime(CLOCK_REALTIME, &ts);
    ts.tv_sec += 2; /* 2 second timeout */
    
    pthread_mutex_lock(&ctx->mutex);
    while (ctx->main_waiting) {
        int rc = pthread_cond_timedwait(&ctx->cond, &ctx->mutex, &ts);
        if (rc == ETIMEDOUT && ctx->main_waiting) {
            ctx->main_waiting = 0; /* Tell worker to free it later */
            pthread_mutex_unlock(&ctx->mutex);
            return "";
        }
    }
    
    int success = ctx->success;
    char ip[INET_ADDRSTRLEN];
    if (success) { strncpy(ip, ctx->ip, INET_ADDRSTRLEN - 1); ip[INET_ADDRSTRLEN - 1] = '\0'; }
    
    pthread_mutex_unlock(&ctx->mutex);
    pthread_mutex_destroy(&ctx->mutex);
    pthread_cond_destroy(&ctx->cond);
    free(ctx);
    
    return success ? wolf_req_strdup(ip) : "";
}

/* --- STDLIB-07: Native OS Sockets (Pure Wolf Networking) --- */
int64_t wolf_socket_create(int64_t domain, int64_t type, int64_t protocol) {
    int fd = socket((int)domain, (int)type, (int)protocol);
    return (int64_t)fd;
}

int64_t wolf_socket_connect(int64_t fd, const char* host, int64_t port) {
    if (fd < 0 || !host) return -1;
    char port_str[16];
    snprintf(port_str, sizeof(port_str), "%lld", (long long)port);

    struct addrinfo hints, *res;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC; /* IPv4 or IPv6 */
    hints.ai_socktype = SOCK_STREAM;

    if (getaddrinfo(host, port_str, &hints, &res) != 0) {
        return -1;
    }

    int success = -1;
    struct addrinfo *p;
    for (p = res; p != NULL; p = p->ai_next) {
        if (connect((int)fd, p->ai_addr, p->ai_addrlen) == 0) {
            success = 0;
            break;
        }
    }
    freeaddrinfo(res);
    return success;
}

int64_t wolf_socket_send(int64_t fd, const char* data) {
    if (fd < 0 || !data) return -1;
    size_t len = strlen(data);
    ssize_t sent = send((int)fd, data, len, 0);
    return (int64_t)sent;
}

const char* wolf_socket_recv(int64_t fd, int64_t size) {
    if (fd < 0 || size <= 0) return "";
    char* buf = (char*)wolf_req_alloc((size_t)size + 1);
    ssize_t r = recv((int)fd, buf, (size_t)size, 0);
    if (r <= 0) return "";
    buf[r] = '\0';
    return buf;
}

void wolf_socket_close(int64_t fd) {
    if (fd >= 0) close((int)fd);
}

void* wolf_url_parse(const char* url) {
    if (!url) return NULL;
    wolf_map_t* m = (wolf_map_t*)wolf_map_create();
    char* u = wolf_req_strdup(url);
    char* scheme = ""; char* host = ""; char* port = "";
    char* path = ""; char* query = ""; char* fragment = "";

    char* p = strstr(u, "://");
    if (p) { *p = '\0'; scheme = u; host = p + 3; } else { host = u; }

    char* hash = strchr(host, '#');
    if (hash) { *hash = '\0'; fragment = hash + 1; }

    char* qmark = strchr(host, '?');
    if (qmark) { *qmark = '\0'; query = qmark + 1; }

    char* slash = strchr(host, '/');
    if (slash) { *slash = '\0'; path = slash + 1; }

    char* colon = strchr(host, ':');
    if (colon) { *colon = '\0'; port = colon + 1; }

    wolf_map_set(m, "scheme", wolf_req_strdup(scheme));
    wolf_map_set(m, "host", wolf_req_strdup(host));
    wolf_map_set(m, "port", wolf_req_strdup(port));
    
    if (slash) {
        size_t full_path_len = strlen(path) + 2;
        char* full_path = wolf_req_alloc(full_path_len);
        snprintf(full_path, full_path_len, "/%s", path);
        wolf_map_set(m, "path", full_path);
    } else {
        wolf_map_set(m, "path", wolf_req_strdup(""));
    }
    
    wolf_map_set(m, "query", wolf_req_strdup(query));
    wolf_map_set(m, "fragment", wolf_req_strdup(fragment));
    return m;
}

const char* wolf_url_encode(const char* s);
const char* wolf_build_query(void* map_ptr) {
    if (!map_ptr) return "";
    wolf_map_t* hm = NULL;
    if (wolf_is_tagged_value(map_ptr)) {
        wolf_value_t* vt = (wolf_value_t*)map_ptr;
        if (vt->type == WOLF_TYPE_MAP) hm = (wolf_map_t*)vt->val.ptr;
    } else {
        hm = (wolf_map_t*)map_ptr;
    }
    if (!hm || hm->size == 0) return "";

    wolf_strbuf_t* buf = wolf_strbuf_new();
    for (int64_t i = 0; i < hm->size; i++) {
        const char* k = hm->keys[i];
        const char* v = wolf_map_get_str(hm, k);
        if (k && v) {
            if (i > 0) wolf_strbuf_append(buf, "&");
            wolf_strbuf_append(buf, wolf_url_encode(k));
            wolf_strbuf_append(buf, "=");
            wolf_strbuf_append(buf, wolf_url_encode(v));
        }
    }
    return wolf_strbuf_take(buf);
}

#endif /* WOLF_HAS_HTTP_ENGINE — end of HTTP request/response API */

/* ========== Phase 1 Stdlib — Strings ========== */

const char* wolf_strtoupper(const char* s) { return wolf_string_upper(s); }
const char* wolf_strtolower(const char* s) { return wolf_string_lower(s); }

const char* wolf_ucfirst(const char* s) {
    if (!s || !*s) return s ? wolf_req_strdup(s) : wolf_req_strdup("");
    char* r = wolf_req_strdup(s);
    r[0] = (char)toupper((unsigned char)r[0]);
    return r;
}

const char* wolf_ucwords(const char* s) {
    if (!s) return wolf_req_strdup("");
    char* r = wolf_req_strdup(s);
    int cap = 1;
    for (int i = 0; r[i]; i++) {
        if (r[i]==' '||r[i]=='\t'||r[i]=='\n') cap=1;
        else if (cap) { r[i]=(char)toupper((unsigned char)r[i]); cap=0; }
    }
    return r;
}

const char* wolf_lcfirst(const char* s) {
    if (!s || !*s) return s ? wolf_req_strdup(s) : wolf_req_strdup("");
    char* r = wolf_req_strdup(s);
    r[0] = (char)tolower((unsigned char)r[0]);
    return r;
}

const char* wolf_trim(const char* s)  { return wolf_string_trim(s); }

const char* wolf_ltrim(const char* s) {
    if (!s) return wolf_req_strdup("");
    while (*s && isspace((unsigned char)*s)) s++;
    return wolf_req_strdup(s);
}

const char* wolf_rtrim(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len = strlen(s);
    while (len > 0 && isspace((unsigned char)s[len-1])) len--;
    char* r = (char*)wolf_req_alloc(len + 1);
    memcpy(r, s, len); r[len] = '\0';
    return r;
}

int wolf_str_contains(const char* s, const char* sub)    { return (!s||!sub) ? 0 : strstr(s,sub)!=NULL; }
int wolf_str_starts_with(const char* s, const char* pfx) { return (!s||!pfx) ? 0 : strncmp(s,pfx,strlen(pfx))==0; }
int wolf_str_ends_with(const char* s, const char* suf) {
    if (!s||!suf) return 0;
    size_t sl=strlen(s),ul=strlen(suf);
    if (ul>sl) return 0;
    return strcmp(s+sl-ul, suf)==0;
}

const char* wolf_str_replace(const char* find, const char* rep, const char* s) {
    if (!s||!find||!rep||!*find) return s ? wolf_req_strdup(s) : wolf_req_strdup("");
    size_t fl=strlen(find), rl=strlen(rep);
    int count=0;
    const char* p=s;
    while ((p=strstr(p,find))) { count++; p+=fl; }
    size_t new_len=strlen(s)+count*(rl-fl);
    char* result=(char*)wolf_req_alloc(new_len+1);
    char* w=result; p=s;
    while (*p) {
        if (strncmp(p,find,fl)==0) { memcpy(w,rep,rl); w+=rl; p+=fl; }
        else { *w++=*p++; }
    }
    *w='\0'; return result;
}

const char* wolf_str_repeat(const char* s, int64_t times) {
    if (!s || times <= 0) return wolf_req_strdup("");
    size_t sl = strlen(s);
    if (sl == 0) return wolf_req_strdup("");
    /* Fix #3: guard against integer overflow in sl*times and DoS via huge allocation.
     * Cap output at 64MB — if a caller genuinely needs more, they have a design problem. */
#define WOLF_STR_REPEAT_MAX (64UL * 1024UL * 1024UL)
    if ((uint64_t)sl > WOLF_STR_REPEAT_MAX / (uint64_t)times) {
        return wolf_req_strdup(""); /* would overflow or exceed cap */
    }
    size_t total = sl * (size_t)times;
    char* r = (char*)wolf_req_alloc(total + 1);
    if (!r) return wolf_req_strdup("");
    /* Use memcpy instead of O(n) strcat — safe and cache-friendly */
    for (size_t i = 0; i < (size_t)times; i++) memcpy(r + i * sl, s, sl);
    r[total] = '\0';
    return r;
}

const char* wolf_str_pad(const char* s, int64_t len, const char* pad) {
    if (!s) return wolf_req_strdup("");
    if (!pad||!*pad) pad=" ";
    size_t sl=strlen(s);
    if ((int64_t)sl>=len) return wolf_req_strdup(s);
    char* r=(char*)wolf_req_alloc(len+1);
    memcpy(r, s, sl);
    size_t pl=strlen(pad);
    for (size_t pos=sl; (int64_t)pos<len; pos++) r[pos]=pad[(pos-sl)%pl];
    r[len]='\0'; return r;
}

void* wolf_explode(const char* sep, const char* s) {
    void* result=wolf_array_create();
    if (!s||!sep||!*sep) return result;
    size_t sep_len=strlen(sep);
    const char* p=s;
    while (1) {
        const char* found=strstr(p,sep);
        if (!found) { if (*p) wolf_array_push(result,wolf_req_strdup(p)); break; }
        size_t chunk_len=found-p;
        if (chunk_len>0) {
            char* chunk=(char*)wolf_req_alloc(chunk_len+1);
            memcpy(chunk,p,chunk_len); chunk[chunk_len]='\0';
            wolf_array_push(result,chunk);
        }
        /* Advance beyond the delimiter; without this the same match repeats
         * forever and callers that split any matching string exhaust memory. */
        p = found + sep_len;
    }
    return result;
}

void* wolf_str_split(const char* s, const char* sep) {
    return wolf_explode(sep, s);
}

const char* wolf_implode(const char* sep, void* arr) {
    if (!arr) return wolf_req_strdup("");
    if (!sep) sep="";
    wolf_array_t* a=(wolf_array_t*)arr;
    if (a->length==0) return wolf_req_strdup("");
    size_t sep_len=strlen(sep), total=0;
    for (int64_t i=0;i<a->length;i++) {
        if (a->items[i]) total+=strlen((const char*)a->items[i]);
        if (i<a->length-1) total+=sep_len;
    }
    char* result=(char*)wolf_req_alloc(total+1);
    char* w=result;
    for (int64_t i=0;i<a->length;i++) {
        if (a->items[i]) { size_t l=strlen((const char*)a->items[i]); memcpy(w,a->items[i],l); w+=l; }
        if (i<a->length-1) { memcpy(w,sep,sep_len); w+=sep_len; }
    }
    *w='\0'; return result;
}

const char* wolf_substr(const char* s, int64_t start, int64_t len) {
    if (!s) return wolf_req_strdup("");
    size_t sl=strlen(s);
    if (start<0) start=(int64_t)sl+start;
    if (start<0) start=0;
    if ((size_t)start>=sl) return wolf_req_strdup("");
    if (len<0) len=(int64_t)sl-start+len;
    if (len<=0) return wolf_req_strdup("");
    if ((size_t)(start+len)>sl) len=(int64_t)sl-start;
    char* r=(char*)wolf_req_alloc(len+1);
    memcpy(r,s+start,len); r[len]='\0';
    return r;
}

int64_t wolf_strpos(const char* s, const char* sub) {
    if (!s||!sub) return -1;
    const char* p=strstr(s,sub);
    return p ? (int64_t)(p-s) : -1;
}

int64_t wolf_strrpos(const char* s, const char* sub) {
    if (!s||!sub) return -1;
    int64_t last=-1; size_t sl=strlen(sub);
    const char* p=s;
    while ((p=strstr(p,sub))) { last=(int64_t)(p-s); p+=sl; }
    return last;
}

int64_t wolf_str_word_count(const char* s) {
    if (!s) return 0;
    int64_t count=0; int in_word=0;
    while (*s) { if (isspace((unsigned char)*s)) in_word=0; else if (!in_word) { in_word=1; count++; } s++; }
    return count;
}

int64_t wolf_strcmp(const char* a, const char* b) {
    if (!a) a=""; if (!b) b="";
    return (int64_t)strcmp(a,b);
}

const char* wolf_nl2br(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s), nl=0;
    for (size_t i=0;i<len;i++) if (s[i]=='\n') nl++;
    char* r=(char*)wolf_req_alloc(len+nl*5+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        if (s[i]=='\n') { memcpy(w,"<br>\n",5); w+=5; } else *w++=s[i];
    }
    *w='\0'; return r;
}

const char* wolf_strip_tags(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s);
    char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    int in_tag=0;
    for (size_t i=0;i<len;i++) {
        if (s[i]=='<') in_tag=1;
        else if (s[i]=='>') in_tag=0;
        else if (!in_tag) *w++=s[i];
    }
    *w='\0'; return r;
}

const char* wolf_htmlspecialchars(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s);
    char* r=(char*)wolf_req_alloc(len*6+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        switch(s[i]) {
            case '&': memcpy(w,"&amp;",5); w+=5; break;
            case '<': memcpy(w,"&lt;",4);  w+=4; break;
            case '>': memcpy(w,"&gt;",4);  w+=4; break;
            case '"': memcpy(w,"&quot;",6);w+=6; break;
            case '\'':memcpy(w,"&#039;",6);w+=6; break;
            default:  *w++=s[i];
        }
    }
    *w='\0'; return r;
}

const char* wolf_addslashes(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s);
    char* r=(char*)wolf_req_alloc(len*2+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        if (s[i]=='\''||s[i]=='"'||s[i]=='\\') *w++='\\';
        *w++=s[i];
    }
    *w='\0'; return r;
}

const char* wolf_stripslashes(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s);
    char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        if (s[i]=='\\'&&i+1<len) { i++; *w++=s[i]; } else *w++=s[i];
    }
    *w='\0'; return r;
}

const char* wolf_sprintf(const char* fmt, ...) {
    if (!fmt) return wolf_req_strdup("");
    va_list args;
    va_start(args, fmt);
    int len = vsnprintf(NULL, 0, fmt, args);
    va_end(args);
    if (len < 0) return wolf_req_strdup("");
    char* r = (char*)wolf_req_alloc(len + 1);
    va_start(args, fmt);
    vsnprintf(r, len + 1, fmt, args);
    va_end(args);
    return r;
}

/* ================================================================ *
 * STDLIB-01 — Additional String Functions                          *
 * ================================================================ */

/* wolf_str_ireplace — case-insensitive string replace */
const char* wolf_str_ireplace(const char* find, const char* rep, const char* s) {
    if (!s || !find || !rep || !*find) return s ? wolf_req_strdup(s) : wolf_req_strdup("");
    size_t fl = strlen(find), rl = strlen(rep), sl = strlen(s);
    /* Build a lowercase copy of both s and find for comparison */
    char* s_low   = (char*)wolf_req_alloc(sl + 1);
    char* find_low = (char*)wolf_req_alloc(fl + 1);
    for (size_t i = 0; i < sl; i++) s_low[i]   = (char)tolower((unsigned char)s[i]);
    for (size_t i = 0; i < fl; i++) find_low[i] = (char)tolower((unsigned char)find[i]);
    s_low[sl] = '\0'; find_low[fl] = '\0';

    /* Count occurrences */
    int count = 0;
    const char* p = s_low;
    while ((p = strstr(p, find_low))) { count++; p += fl; }
    if (count == 0) return wolf_req_strdup(s);

    /* Build result using positions from lowercase search but chars from original */
    size_t new_len = sl + count * (rl > fl ? rl - fl : 0) + 1;
    char* result = (char*)wolf_req_alloc(new_len);
    char* w = result;
    const char* orig = s;
    const char* low  = s_low;
    while (*low) {
        const char* found = strstr(low, find_low);
        if (!found) {
            size_t rest = strlen(orig);
            memcpy(w, orig, rest);
            w += rest;
            break;
        }
        size_t prefix = found - low;
        memcpy(w, orig, prefix);
        w += prefix;
        memcpy(w, rep, rl);
        w += rl;
        orig += prefix + fl;
        low   = found  + fl;
    }
    *w = '\0';
    return result;
}

/* wolf_htmlspecialchars_decode — decode HTML entities back to chars */
const char* wolf_htmlspecialchars_decode(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len = strlen(s);
    char* r = (char*)wolf_req_alloc(len + 1);
    char* w = r;
    for (size_t i = 0; i < len; ) {
        if (s[i] == '&') {
            if (strncmp(s+i, "&amp;",  5) == 0) { *w++ = '&';  i += 5; }
            else if (strncmp(s+i, "&lt;",   4) == 0) { *w++ = '<';  i += 4; }
            else if (strncmp(s+i, "&gt;",   4) == 0) { *w++ = '>';  i += 4; }
            else if (strncmp(s+i, "&quot;", 6) == 0) { *w++ = '"';  i += 6; }
            else if (strncmp(s+i, "&#039;", 6) == 0) { *w++ = '\''; i += 6; }
            else { *w++ = s[i++]; }
        } else {
            *w++ = s[i++];
        }
    }
    *w = '\0';
    return r;
}

/* wolf_similar_text — returns similarity percentage (0.0–100.0) */
double wolf_similar_text(const char* a, const char* b) {
    if (!a || !b) return 0.0;
    size_t la = strlen(a), lb = strlen(b);
    if (la == 0 && lb == 0) return 100.0;
    if (la == 0 || lb == 0) return 0.0;

    /* Find longest common substring */
    size_t longest = 0, pos_a = 0, pos_b = 0;
    for (size_t i = 0; i < la; i++) {
        for (size_t j = 0; j < lb; j++) {
            size_t l = 0;
            while (i + l < la && j + l < lb && a[i+l] == b[j+l]) l++;
            if (l > longest) { longest = l; pos_a = i; pos_b = j; }
        }
    }
    if (longest == 0) return 0.0;

    double common = (double)longest;

    /* Recurse on the parts before and after the common substring */
    if (pos_a > 0 && pos_b > 0) {
        char* sub_a = (char*)wolf_req_alloc(pos_a + 1);
        char* sub_b = (char*)wolf_req_alloc(pos_b + 1);
        memcpy(sub_a, a, pos_a); sub_a[pos_a] = '\0';
        memcpy(sub_b, b, pos_b); sub_b[pos_b] = '\0';
        common += wolf_similar_text(sub_a, sub_b) * (double)(pos_a + pos_b) / 100.0;
    }
    size_t after_a = la - pos_a - longest;
    size_t after_b = lb - pos_b - longest;
    if (after_a > 0 && after_b > 0) {
        char* sub_a = (char*)wolf_req_alloc(after_a + 1);
        char* sub_b = (char*)wolf_req_alloc(after_b + 1);
        memcpy(sub_a, a + pos_a + longest, after_a); sub_a[after_a] = '\0';
        memcpy(sub_b, b + pos_b + longest, after_b); sub_b[after_b] = '\0';
        common += wolf_similar_text(sub_a, sub_b) * (double)(after_a + after_b) / 100.0;
    }

    return (common * 2.0 / (double)(la + lb)) * 100.0;
}

/* wolf_wordwrap — wrap string at word boundary */
const char* wolf_wordwrap(const char* s, int64_t width, const char* brk, int cut_long) {
    if (!s) return wolf_req_strdup("");
    if (!brk || !*brk) brk = "\n";
    if (width <= 0) width = 75;

    size_t sl = strlen(s), bl = strlen(brk);
    /* Worst case: every character gets a break inserted */
    char* result = (char*)wolf_req_alloc(sl * (bl + 1) + 1);
    char* w = result;

    size_t line_len = 0;
    const char* p = s;

    while (*p) {
        /* Find next word boundary */
        const char* word_end = p;
        while (*word_end && *word_end != ' ' && *word_end != '\n') word_end++;
        size_t word_len = word_end - p;

        if (*p == '\n') {
            /* Hard newline — reset line length */
            *w++ = '\n';
            line_len = 0;
            p++;
            continue;
        }

        if (word_len == 0) {
            /* Space */
            if (line_len > 0) {
                *w++ = ' ';
                line_len++;
            }
            p++;
            continue;
        }

        if (line_len > 0 && line_len + 1 + word_len > (size_t)width) {
            /* Word doesn't fit — insert break */
            memcpy(w, brk, bl); w += bl;
            line_len = 0;
        } else if (line_len > 0) {
            *w++ = ' ';
            line_len++;
        }

        if (cut_long && word_len > (size_t)width) {
            /* Cut long word */
            while (word_len > 0) {
                size_t space_left = (size_t)width - line_len;
                if (space_left == 0) {
                    memcpy(w, brk, bl); w += bl;
                    line_len = 0;
                    space_left = (size_t)width;
                }
                size_t chunk = word_len < space_left ? word_len : space_left;
                memcpy(w, p, chunk); w += chunk;
                p        += chunk;
                word_len -= chunk;
                line_len += chunk;
            }
        } else {
            memcpy(w, p, word_len); w += word_len;
            line_len += word_len;
            p        += word_len;
        }
    }
    *w = '\0';
    return result;
}

static const char wolf_hex_lower[] = "0123456789abcdef";
static const char wolf_hex_upper[] = "0123456789ABCDEF";

/* wolf_quoted_printable_encode — RFC 2045 quoted-printable encoding */
const char* wolf_quoted_printable_encode(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len = strlen(s);
    /* Worst case: every byte becomes =XX (3 chars) plus soft line breaks */
    char* r = (char*)wolf_req_alloc(len * 4 + 1);
    char* w = r;
    int line_len = 0;

    for (size_t i = 0; i < len; i++) {
        unsigned char c = (unsigned char)s[i];

        /* Soft line break at 75 chars */
        if (line_len >= 75) {
            *w++ = '='; *w++ = '\n';
            line_len = 0;
        }

        if (c == '\r' && i + 1 < len && s[i+1] == '\n') {
            *w++ = '\r'; *w++ = '\n';
            line_len = 0;
            i++; /* skip \n */
        } else if (c == '\n') {
            *w++ = '\n';
            line_len = 0;
        } else if (c == '\t' || (c >= 33 && c <= 126 && c != '=')) {
            *w++ = (char)c;
            line_len++;
        } else {
            /* Encode as =XX */
            if (line_len >= 73) { *w++ = '='; *w++ = '\n'; line_len = 0; }
            w[0]='='; w[1]=wolf_hex_upper[c>>4]; w[2]=wolf_hex_upper[c&0xf]; w+=3;
            line_len += 3;
        }
    }
    *w = '\0';
    return r;
}

/* ------------------------------------------------------------------ *
 * Regex — POSIX ERE via regex.h                                      *
 * ------------------------------------------------------------------ */

#if !defined(WOLF_FREESTANDING) && !defined(WOLF_COMPILER_TOOL)

/* Strip /pattern/flags delimiters, return flags via out_flags */
static char* wolf_regex_parse_pattern(const char* pat, int* out_flags) {
    *out_flags = REG_EXTENDED;
    if (!pat || pat[0] != '/') {
        /* No delimiters — treat as raw pattern */
        return wolf_req_strdup(pat ? pat : "");
    }
    /* Find closing delimiter */
    size_t len = strlen(pat);
    size_t close = len - 1;
    while (close > 0 && pat[close] != '/') close--;
    if (close == 0) return wolf_req_strdup(pat + 1); /* malformed */

    /* Extract pattern between first and last / */
    size_t plen = close - 1;
    char* p = (char*)wolf_req_alloc(plen + 1);
    memcpy(p, pat + 1, plen);
    p[plen] = '\0';

    /* Parse flags after closing / */
    for (size_t i = close + 1; i < len; i++) {
        if (pat[i] == 'i') *out_flags |= REG_ICASE;
    }
    return p;
}

int wolf_preg_match(const char* pattern, const char* s) {
    if (!pattern || !s) return 0;
    int flags;
    char* pat = wolf_regex_parse_pattern(pattern, &flags);
    regex_t re;
    if (regcomp(&re, pat, flags) != 0) return 0;
    int result = (regexec(&re, s, 0, NULL, 0) == 0) ? 1 : 0;
    regfree(&re);
    return result;
}

/* wolf_preg_match_captures — returns JSON array of capture groups for first match */
const char* wolf_preg_match_captures(const char* pattern, const char* s) {
    if (!pattern || !s) return wolf_req_strdup("[]");
    int flags;
    char* pat = wolf_regex_parse_pattern(pattern, &flags);
    regex_t re;
    if (regcomp(&re, pat, flags) != 0) return wolf_req_strdup("[]");

    /* Count subexpressions — re.re_nsub gives the count */
    size_t nmatch = re.re_nsub + 1; /* +1 for full match */
    regmatch_t* matches = (regmatch_t*)wolf_req_alloc(nmatch * sizeof(regmatch_t));

    /* Build JSON array of matches */
    size_t out_cap = 256;
    char* json = (char*)wolf_req_alloc(out_cap);
    char* out = json;
    if (regexec(&re, s, nmatch, matches, 0) == 0) {
        char* w = json;
        *w++ = '[';
        for (size_t i = 0; i < nmatch; i++) {
            if (i > 0) *w++ = ',';
            if (matches[i].rm_so < 0) {
                memcpy(w, "null", 4); w += 4;
            } else {
                size_t mlen = matches[i].rm_eo - matches[i].rm_so;
                /* Ensure space */
                size_t used = w - json;
                if (used + mlen + 4 >= out_cap) {
                    out_cap = (used + mlen + 4) * 2;
                    char* nj = (char*)wolf_req_alloc(out_cap);
                    memcpy(nj, json, used);
                    json = nj; w = json + used;
                }
                *w++ = '"';
                memcpy(w, s + matches[i].rm_so, mlen); w += mlen;
                *w++ = '"';
            }
        }
        *w++ = ']'; *w = '\0';
        out = json;
    } else {
        out = wolf_req_strdup("[]");
    }

    regfree(&re);
    return out;
}

/* wolf_preg_match_all — returns count of all non-overlapping matches */
int64_t wolf_preg_match_all(const char* pattern, const char* s) {
    if (!pattern || !s) return 0;
    int flags;
    char* pat = wolf_regex_parse_pattern(pattern, &flags);
    regex_t re;
    if (regcomp(&re, pat, flags) != 0) return 0;

    int64_t count = 0;
    const char* p = s;
    regmatch_t m;
    while (regexec(&re, p, 1, &m, 0) == 0) {
        count++;
        if (m.rm_eo == m.rm_so) p++; /* zero-length match — advance */
        else                     p += m.rm_eo;
        if (!*p) break;
    }
    regfree(&re);
    return count;
}

/* wolf_preg_replace — replace all matches of pattern with replacement */
const char* wolf_preg_replace(const char* pattern, const char* rep, const char* s) {
    if (!pattern || !s) return s ? wolf_req_strdup(s) : wolf_req_strdup("");
    if (!rep) rep = "";
    int flags;
    char* pat = wolf_regex_parse_pattern(pattern, &flags);
    regex_t re;
    if (regcomp(&re, pat, flags) != 0) return wolf_req_strdup(s);

    size_t sl = strlen(s), rl = strlen(rep);
    size_t out_cap = sl * 2 + rl + 64;
    char* result = (char*)wolf_req_alloc(out_cap);
    char* w = result;
    const char* p = s;
    regmatch_t m;

    while (*p && regexec(&re, p, 1, &m, 0) == 0) {
        size_t used = w - result;
        size_t prefix = (size_t)m.rm_so;
        size_t needed = used + prefix + rl + (strlen(p) - m.rm_eo) + 4;
        if (needed >= out_cap) {
            out_cap = needed * 2;
            char* nr = (char*)wolf_req_alloc(out_cap);
            memcpy(nr, result, used);
            result = nr; w = result + used;
        }
        /* Copy prefix */
        memcpy(w, p, prefix); w += prefix;
        /* Copy replacement */
        memcpy(w, rep, rl); w += rl;
        /* Advance past match */
        if (m.rm_eo == m.rm_so) {
            if (*p) *w++ = *p++; /* avoid infinite loop on zero-length match */
        } else {
            p += m.rm_eo;
        }
    }
    /* Copy remainder */
    size_t rest = strlen(p);
    memcpy(w, p, rest); w += rest;
    *w = '\0';

    regfree(&re);
    return result;
}

/* wolf_preg_split — split string by regex pattern, returns wolf array */
void* wolf_preg_split(const char* pattern, const char* s) {
    void* result = wolf_array_create();
    if (!pattern || !s) {
        wolf_array_push(result, wolf_req_strdup(s ? s : ""));
        return result;
    }
    int flags;
    char* pat = wolf_regex_parse_pattern(pattern, &flags);
    regex_t re;
    if (regcomp(&re, pat, flags) != 0) {
        wolf_array_push(result, wolf_req_strdup(s));
        return result;
    }

    const char* p = s;
    regmatch_t m;
    while (*p && regexec(&re, p, 1, &m, 0) == 0) {
        size_t chunk = (size_t)m.rm_so;
        char* part = (char*)wolf_req_alloc(chunk + 1);
        memcpy(part, p, chunk); part[chunk] = '\0';
        wolf_array_push(result, part);
        if (m.rm_eo == m.rm_so) p++;
        else                     p += m.rm_eo;
    }
    /* Push remainder */
    wolf_array_push(result, wolf_req_strdup(p));

    regfree(&re);
    return result;
}


#elif defined(WOLF_COMPILER_TOOL)
/* The compiler CLI does not use regex builtins, so avoid imposing POSIX regex
 * on Windows. These stubs satisfy the shared runtime emitter surface. */
int wolf_preg_match(const char* pattern, const char* s) {
    (void)pattern; (void)s; return 0;
}
const char* wolf_preg_match_captures(const char* pattern, const char* s) {
    (void)pattern; (void)s; return wolf_req_strdup("[]");
}
int64_t wolf_preg_match_all(const char* pattern, const char* s) {
    (void)pattern; (void)s; return 0;
}
const char* wolf_preg_replace(const char* pattern, const char* rep, const char* s) {
    (void)pattern; (void)rep; return wolf_req_strdup(s ? s : "");
}
void* wolf_preg_split(const char* pattern, const char* s) {
    (void)pattern;
    void* result = wolf_array_create();
    wolf_array_push(result, wolf_req_strdup(s ? s : ""));
    return result;
}
#endif /* regex support / compiler tool fallback */
/* ========== Math Extras ========== */

double wolf_deg2rad(double deg) { return deg * 3.14159265358979323846 / 180.0; }
double wolf_rad2deg(double rad) { return rad * 180.0 / 3.14159265358979323846; }
double wolf_clamp(double n, double mn, double mx) { return n<mn?mn:(n>mx?mx:n); }

/* ========== Phase 3 Stdlib — Math Additions ========== */
 
/* rand_float — cryptographically secure random float 0.0–1.0 */
#ifndef WOLF_FREESTANDING
double wolf_rand_float(void) {
    wolf_crypto_init();
    uint32_t rnd;
    randombytes_buf(&rnd, sizeof(rnd));
    return (double)rnd / (double)UINT32_MAX;
}
 
/* rand_secure — cryptographically secure random integer in [min, max] */
int64_t wolf_rand_secure(int64_t min, int64_t max) {
    if (min >= max) return min;
    wolf_crypto_init();
    uint64_t range = (uint64_t)(max - min) + 1;
    uint64_t rnd;
    randombytes_buf(&rnd, sizeof(rnd));
    return min + (int64_t)(rnd % range);
}
#endif /* WOLF_FREESTANDING */
 
/* wolf_math_pi already exists — add INF and NAN as functions
 * since Wolf doesn't have preprocessor constants yet */
double wolf_math_inf(void)  { return 1.0 / 0.0;  }
double wolf_math_nan(void)  { return 0.0 / 0.0;  }
int    wolf_is_nan(double v) { return v != v ? 1 : 0; }
int    wolf_is_inf(double v) { return (v == 1.0/0.0 || v == -1.0/0.0) ? 1 : 0; }
int    wolf_is_finite(double v) { return (!wolf_is_nan(v) && !wolf_is_inf(v)) ? 1 : 0; }
 
#if !defined(WOLF_MCU_MODE)
/* intdiv already exists — add log with base */
double wolf_math_log_base(double n, double base) {
    if (base <= 0.0 || base == 1.0) return 0.0;
    return log(n) / log(base);
}
 
/* hypot — hypotenuse */
double wolf_math_hypot(double a, double b) { return sqrt(a*a + b*b); }
#endif
 
/* ========== Type Casting ========== */

/* ========== Type Casting ========== */

int64_t wolf_intval(const char* s) {
    if (!s) return 0;
    if ((uintptr_t)s <= 4096) return (int64_t)(uintptr_t)s;
    if (wolf_is_tagged_value(s)) {
        wolf_value_t* v = (wolf_value_t*)s;
        if (v->type == WOLF_TYPE_INT) return v->val.i;
        if (v->type == WOLF_TYPE_FLOAT) return (int64_t)v->val.f;
        if (v->type == WOLF_TYPE_BOOL) return v->val.b ? 1 : 0;
        if (v->type == WOLF_TYPE_STRING) s = v->val.s;
        else return 0;
    }
    return s ? (int64_t)atoll(s) : 0;
}

int64_t wolf_equals(const char* left, const char* right) {
    if (left == right) return 1;
    if (!left || !right) return 0;

    wolf_value_t* leftValue = wolf_is_tagged_value((void*)left) ? (wolf_value_t*)left : NULL;
    wolf_value_t* rightValue = wolf_is_tagged_value((void*)right) ? (wolf_value_t*)right : NULL;
    if (leftValue && rightValue) {
        int leftNumeric = leftValue->type == WOLF_TYPE_INT || leftValue->type == WOLF_TYPE_FLOAT || leftValue->type == WOLF_TYPE_BOOL;
        int rightNumeric = rightValue->type == WOLF_TYPE_INT || rightValue->type == WOLF_TYPE_FLOAT || rightValue->type == WOLF_TYPE_BOOL;
        if (leftNumeric && rightNumeric) return wolf_floatval(left) == wolf_floatval(right);
        if (leftValue->type != rightValue->type) return 0;
        if (leftValue->type == WOLF_TYPE_STRING) {
            const char* a = leftValue->val.s ? leftValue->val.s : "";
            const char* b = rightValue->val.s ? rightValue->val.s : "";
            return strcmp(a, b) == 0;
        }
        return leftValue->val.ptr == rightValue->val.ptr;
    }
    if (leftValue) {
        if (leftValue->type == WOLF_TYPE_STRING) {
            const char* a = leftValue->val.s ? leftValue->val.s : "";
            return strcmp(a, right) == 0;
        }
        return 0;
    }
    if (rightValue) {
        if (rightValue->type == WOLF_TYPE_STRING) {
            const char* b = rightValue->val.s ? rightValue->val.s : "";
            return strcmp(left, b) == 0;
        }
        return 0;
    }
    return strcmp(left, right) == 0;
}

/* Compare dynamically boxed integer values without relying on a caller's
 * inferred LLVM operand type. Used by the self-hosted lexer EOF predicate. */
const char* wolf_int_gte(const char* left, const char* right) {
    return wolf_bool_to_string(wolf_intval(left) >= wolf_intval(right));
}

const char* wolf_is_ascii_digit(const char* codepoint) {
    int64_t c = wolf_intval(codepoint);
    return wolf_bool_to_string(c >= '0' && c <= '9');
}

const char* wolf_is_ascii_alpha(const char* codepoint) {
    int64_t c = wolf_intval(codepoint);
    return wolf_bool_to_string((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_');
}

const char* wolf_token_type_eq(const char* left, const char* right) {
    return wolf_bool_to_string(left && right && strcmp(left, right) == 0);
}

double wolf_floatval(const char* s) {
    if (!s) return 0.0;
    if ((uintptr_t)s <= 4096) return (double)(uintptr_t)s;
    if (wolf_is_tagged_value(s)) {
        wolf_value_t* v = (wolf_value_t*)s;
        if (v->type == WOLF_TYPE_FLOAT) return v->val.f;
        if (v->type == WOLF_TYPE_INT) return (double)v->val.i;
        if (v->type == WOLF_TYPE_BOOL) return v->val.b ? 1.0 : 0.0;
        if (v->type == WOLF_TYPE_STRING) s = v->val.s;
        else return 0.0;
    }
    return s ? atof(s) : 0.0;
}

const char* wolf_strval(int64_t n) { return wolf_int_to_string(n); }

int wolf_boolval(const char* s) {
    if (!s) return 0;
    if ((uintptr_t)s <= 4096) return (uintptr_t)s != 0;
    if (wolf_is_tagged_value(s)) {
        wolf_value_t* v = (wolf_value_t*)s;
        if (v->type == WOLF_TYPE_BOOL) return v->val.b ? 1 : 0;
        if (v->type == WOLF_TYPE_INT) return v->val.i != 0;
        if (v->type == WOLF_TYPE_FLOAT) return v->val.f != 0.0;
        if (v->type == WOLF_TYPE_STRING) s = v->val.s;
        else return 1;
    }
    if (!s || !*s || strcmp(s, "0") == 0 || strcmp(s, "false") == 0 || strcmp(s, "FALSE") == 0) return 0;
    return 1;
}

int64_t wolf_intdiv(int64_t a, int64_t b) { return b == 0 ? 0 : a / b; }
const char* wolf_gettype(const char* val) { return val ? "string" : "null"; }

int wolf_is_numeric(const char* s) {
    if (!s || (uintptr_t)s <= 4096) return 0;
    if (wolf_is_tagged_value(s)) {
        wolf_value_t* v = (wolf_value_t*)s;
        if (v->type == WOLF_TYPE_INT || v->type == WOLF_TYPE_FLOAT) return 1;
        if (v->type == WOLF_TYPE_STRING) s = v->val.s;
        else return 0;
    }
    if (!s || !*s) return 0;
    if (*s == '-' || *s == '+') s++;
    int has_dot = 0;
    while (*s) {
        if (*s == '.') { if (has_dot) return 0; has_dot = 1; }
        else if (!isdigit((unsigned char)*s)) return 0;
        s++;
    }
    return 1;
}

/* ========== STDLIB-09: Type Inspection & settype ========== */

/* Improved wolf_gettype — detects: "integer", "double", "boolean",
 * "NULL", "array" (starts with '['), "object" (starts with '{'),
 * "string" for everything else.                                  */
const char* wolf_typeof(const char* val) {
    if (!val)                              return wolf_req_strdup("NULL");
    if (*val == '[')                       return wolf_req_strdup("array");
    if (*val == '{')                       return wolf_req_strdup("object");
    if (strcmp(val, "true" )==0 ||
        strcmp(val, "false")==0)           return wolf_req_strdup("boolean");
    if (wolf_is_numeric(val)) {
        return strchr(val, '.') ? wolf_req_strdup("double")
                                : wolf_req_strdup("integer");
    }
    return wolf_req_strdup("string");
}

int wolf_is_string(const char* v) {
    if (!v) return 0;
    /* A string is anything that is not purely numeric, not a JSON structure,
     * and not a boolean literal.                                               */
    if (*v == '[' || *v == '{') return 0;
    if (strcmp(v,"true")==0 || strcmp(v,"false")==0) return 0;
    if (wolf_is_numeric(v)) return 0;
    return 1;
}
int wolf_is_int(const char* v) {
    return v && wolf_is_numeric(v) && !strchr(v, '.');
}
int wolf_is_float(const char* v) {
    return v && wolf_is_numeric(v) && strchr(v, '.') != NULL;
}
int wolf_is_bool(const char* v) {
    return v && (strcmp(v,"true")==0 || strcmp(v,"false")==0);
}
int wolf_is_null(const char* v) {
    return (!v || strcmp(v,"null")==0 || strcmp(v,"NULL")==0 || *v=='\0');
}
/* wolf_is_array: checks if the value is a JSON array string */
int wolf_is_array(const char* v) {
    return v && *v == '[';
}

/* wolf_settype(val, type_str) → converts a string value to the target type
 * and returns the new string representation.
 * Supported types: "int"/"integer", "float"/"double", "string", "bool"/"boolean"
 * This mirrors PHP's settype behaviour without pointer magic.                  */
const char* wolf_settype(const char* val, const char* type) {
    if (!val) val = "";
    if (!type || !*type) return wolf_req_strdup(val);

    if (strcmp(type,"int")==0 || strcmp(type,"integer")==0) {
        char buf[32];
        snprintf(buf, sizeof(buf), "%lld", (long long)atoll(val));
        return wolf_req_strdup(buf);
    }
    if (strcmp(type,"float")==0 || strcmp(type,"double")==0) {
        char buf[64];
        snprintf(buf, sizeof(buf), "%g", atof(val));
        return wolf_req_strdup(buf);
    }
    if (strcmp(type,"string")==0) {
        return wolf_req_strdup(val);
    }
    if (strcmp(type,"bool")==0 || strcmp(type,"boolean")==0) {
        return wolf_req_strdup(wolf_boolval(val) ? "true" : "false");
    }
    return wolf_req_strdup(val); /* unknown type — return as-is */
}



static const char b64_table[] =
    "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

const char* wolf_base64_encode(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s);
    size_t out_len=4*((len+2)/3);
    char* out=(char*)wolf_req_alloc(out_len+1); char* p=out;
    for (size_t i=0;i<len;i+=3) {
        uint32_t n=((uint32_t)(unsigned char)s[i])<<16;
        if (i+1<len) n|=((uint32_t)(unsigned char)s[i+1])<<8;
        if (i+2<len) n|=(uint32_t)(unsigned char)s[i+2];
        *p++=b64_table[(n>>18)&0x3F];
        *p++=b64_table[(n>>12)&0x3F];
        *p++=(i+1<len)?b64_table[(n>>6)&0x3F]:'=';
        *p++=(i+2<len)?b64_table[n&0x3F]:'=';
    }
    *p='\0'; return out;
}

static int b64_decode_char(char c) {
    if (c>='A'&&c<='Z') return c-'A';
    if (c>='a'&&c<='z') return c-'a'+26;
    if (c>='0'&&c<='9') return c-'0'+52;
    if (c=='+') return 62; if (c=='/') return 63; return -1;
}

const char* wolf_base64_decode(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s);
    char* out=(char*)wolf_req_alloc(len*3/4+1); char* p=out;
    for (size_t i=0;i<len;i+=4) {
        int a=b64_decode_char(s[i]),b=b64_decode_char(s[i+1]);
        int c=(i+2<len&&s[i+2]!='=')?b64_decode_char(s[i+2]):0;
        int d=(i+3<len&&s[i+3]!='=')?b64_decode_char(s[i+3]):0;
        if (a<0||b<0) break;
        *p++=(char)((a<<2)|(b>>4));
        if (s[i+2]!='=') *p++=(char)(((b&0xF)<<4)|(c>>2));
        if (s[i+3]!='=') *p++=(char)(((c&0x3)<<6)|d);
    }
    *p='\0'; return out;
}

const char* wolf_url_encode(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s);
    char* r=(char*)wolf_req_alloc(len*3+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        unsigned char c=(unsigned char)s[i];
        if (isalnum(c)||c=='-'||c=='_'||c=='.'||c=='~') *w++=c;
        else { w[0]='%'; w[1]=wolf_hex_upper[c>>4]; w[2]=wolf_hex_upper[c&0xf]; w+=3; }
    }
    *w='\0'; return r;
}

const char* wolf_url_decode(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s);
    char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        if (s[i]=='%'&&i+2<len) {
            char hex[3]={s[i+1],s[i+2],0};
            *w++=(char)strtol(hex,NULL,16); i+=2;
        } else if (s[i]=='+') { *w++=' '; }
        else { *w++=s[i]; }
    }
    *w='\0'; return r;
}

/* ================================================================ *
 * Wolf Crypto Layer                                                 *
 * Real implementations via libsodium + OpenSSL                     *
 * Linker flags: -lsodium -lssl -lcrypto                            *
 * ================================================================ */
 
#ifndef WOLF_FREESTANDING
void wolf_crypto_init(void) {
    if (sodium_init() < 0) {
        fprintf(stderr, "[WOLF-CRYPTO] libsodium init failed\n");
    }
}
 
/* --- Hashing --- */
 
static const char* wolf_evp_hash(const EVP_MD* md, const char* s) {
    if (!s) s = "";
    unsigned char digest[EVP_MAX_MD_SIZE];
    unsigned int  digest_len = 0;
    EVP_MD_CTX* ctx = EVP_MD_CTX_new();
    if (!ctx) return wolf_req_strdup("");
    EVP_DigestInit_ex(ctx, md, NULL);
    EVP_DigestUpdate(ctx, s, strlen(s));
    EVP_DigestFinal_ex(ctx, digest, &digest_len);
    EVP_MD_CTX_free(ctx);
    char* hex = (char*)wolf_req_alloc(digest_len * 2 + 1);
    for (unsigned int i = 0; i < digest_len; i++) {
        hex[i*2]   = wolf_hex_lower[digest[i] >> 4];
        hex[i*2+1] = wolf_hex_lower[digest[i] & 0xf];
    }
    hex[digest_len * 2] = '\0';
    return hex;
}

const char* wolf_md5(const char* s)    { return wolf_evp_hash(EVP_md5(),    s); }
const char* wolf_sha256(const char* s) { return wolf_evp_hash(EVP_sha256(), s); }
const char* wolf_sha512(const char* s) { return wolf_evp_hash(EVP_sha512(), s); }

/* Hash a complete file, including binary data. wolf_sha256() hashes a C
 * string and therefore stops at its first NUL; compiler executables need a
 * streaming file hash so cache keys change when any byte of the compiler does. */
const char* wolf_file_sha256(const char* path) {
    if (!path || !*path) return wolf_req_strdup("");
    FILE* file = fopen(path, "rb");
    if (!file) return wolf_req_strdup("");
    EVP_MD_CTX* ctx = EVP_MD_CTX_new();
    if (!ctx) { fclose(file); return wolf_req_strdup(""); }
    int ok = EVP_DigestInit_ex(ctx, EVP_sha256(), NULL) == 1;
    unsigned char buffer[16384];
    size_t read_count = 0;
    while (ok && (read_count = fread(buffer, 1, sizeof(buffer), file)) > 0) {
        ok = EVP_DigestUpdate(ctx, buffer, read_count) == 1;
    }
    if (ferror(file)) ok = 0;
    fclose(file);
    unsigned char digest[EVP_MAX_MD_SIZE];
    unsigned int digest_len = 0;
    if (ok) ok = EVP_DigestFinal_ex(ctx, digest, &digest_len) == 1;
    EVP_MD_CTX_free(ctx);
    if (!ok) return wolf_req_strdup("");
    char* hex = (char*)wolf_req_alloc(digest_len * 2 + 1);
    if (!hex) return wolf_req_strdup("");
    for (unsigned int i = 0; i < digest_len; i++) {
        hex[i * 2] = wolf_hex_lower[digest[i] >> 4];
        hex[i * 2 + 1] = wolf_hex_lower[digest[i] & 0xf];
    }
    hex[digest_len * 2] = '\0';
    return hex;
}
 
const char* wolf_hash(const char* algo, const char* s) {
    if (!algo) return wolf_req_strdup("");
    const EVP_MD* md = EVP_get_digestbyname(algo);
    if (!md) { fprintf(stderr, "[WOLF-CRYPTO] Unknown hash algo: %s\n", algo); return wolf_req_strdup(""); }
    return wolf_evp_hash(md, s);
}
 
const char* wolf_hash_hmac(const char* algo, const char* data, const char* key) {
    if (!algo || !data || !key) return wolf_req_strdup("");
    const EVP_MD* md = EVP_get_digestbyname(algo);
    if (!md) md = EVP_sha256();
    unsigned char digest[EVP_MAX_MD_SIZE];
    unsigned int  digest_len = 0;
    HMAC(md, key, strlen(key), (const unsigned char*)data, strlen(data), digest, &digest_len);
    char* hex = (char*)wolf_req_alloc(digest_len * 2 + 1);
    for (unsigned int i = 0; i < digest_len; i++) {
        hex[i*2]   = wolf_hex_lower[digest[i] >> 4];
        hex[i*2+1] = wolf_hex_lower[digest[i] & 0xf];
    }
    hex[digest_len * 2] = '\0';
    return hex;
}

int wolf_hash_equals(const char* known, const char* user) {
    if (!known || !user) return 0;
    size_t kl = strlen(known), ul = strlen(user);
    /* Fix #4: eliminate length-leak timing oracle.
     * The previous code returned 0 early on length mismatch, allowing an
     * attacker to distinguish "wrong length" from "wrong content" by measuring
     * response latency — leaking the expected signature length.
     * Fix: XOR lengths into a diff accumulator and ALWAYS run sodium_memcmp
     * over min(kl, ul) bytes. The result is 1 only if both length and content match. */
    unsigned char diff = (unsigned char)(kl ^ ul);
    size_t cmp_len = kl < ul ? kl : ul;
    if (cmp_len > 0) {
        diff |= (unsigned char)sodium_memcmp(known, user, cmp_len);
    }
    return diff == 0 ? 1 : 0;
}
 
/* --- Password Hashing — Argon2id --- */
 
const char* wolf_password_hash(const char* password) {
    if (!password) return wolf_req_strdup("");
    wolf_crypto_init();
    char* hash = (char*)wolf_req_alloc(crypto_pwhash_STRBYTES);
    /* Fix #5: upgrade from INTERACTIVE to MODERATE.
     * INTERACTIVE = 3 iterations, 64 MB — below OWASP 2023 minimum for server-side auth.
     * MODERATE    = 3 iterations, 256 MB — meets OWASP minimum (19 MB mem, 2 iter).
     * On a modern server, wolf_password_hash() blocks ~300-500ms. This is correct
     * behaviour for password hashing; it is called once per login, not per request. */
    if (crypto_pwhash_str(hash, password, strlen(password),
                          crypto_pwhash_OPSLIMIT_MODERATE,
                          crypto_pwhash_MEMLIMIT_MODERATE) != 0) {
        fprintf(stderr, "[WOLF-CRYPTO] Argon2id hashing failed\n");
        return wolf_req_strdup("");
    }
    return hash;
}
 
int wolf_password_verify(const char* password, const char* hash) {
    if (!password || !hash) return 0;
    wolf_crypto_init();
    return crypto_pwhash_str_verify(hash, password, strlen(password)) == 0 ? 1 : 0;
}
 
int wolf_password_needs_rehash(const char* hash) {
    if (!hash) return 1;
    wolf_crypto_init();
    /* Fix #5: check against MODERATE (matches wolf_password_hash upgrade) */
    return crypto_pwhash_str_needs_rehash(hash,
               crypto_pwhash_OPSLIMIT_MODERATE,
               crypto_pwhash_MEMLIMIT_MODERATE) == 1 ? 1 : 0;
}
 
/* --- Symmetric Encryption — XSalsa20-Poly1305 --- */
 
/* Fix #8: Key derivation helper — HKDF via crypto_auth_hmacsha256.
 * SHA-256(key) collapses low-entropy keys to ~39 bits effective entropy.
 * HKDF with a fixed salt + context label is safe for both machine secrets
 * and user-derived keys (callers using passwords should pre-hash with Argon2).
 * Output: 32 bytes written to derived_key (crypto_secretbox_KEYBYTES). */
static void wolf_derive_key_hkdf(const char* key, unsigned char* derived_key) {
    /* HKDF-Extract: PRK = HMAC-SHA256(salt, key)
     * Use a fixed, public salt — not secret, just ensures domain separation. */
    static const unsigned char salt[32] = {
        'W','O','L','F','_','K','D','F','_','S','A','L','T','_','v','1',
        0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0
    };
    unsigned char prk[crypto_auth_hmacsha256_BYTES];
    crypto_auth_hmacsha256_state st;
    crypto_auth_hmacsha256_init(&st, salt, sizeof(salt));
    crypto_auth_hmacsha256_update(&st, (const unsigned char*)key, strlen(key));
    crypto_auth_hmacsha256_final(&st, prk);

    /* HKDF-Expand: OKM = HMAC-SHA256(PRK, info || 0x01)
     * info = "wolf_encrypt_v1" for domain separation from other uses. */
    static const unsigned char info[] = "wolf_encrypt_v1";
    crypto_auth_hmacsha256_init(&st, prk, sizeof(prk));
    crypto_auth_hmacsha256_update(&st, info, sizeof(info) - 1);
    unsigned char counter = 0x01;
    crypto_auth_hmacsha256_update(&st, &counter, 1);
    unsigned char okm[crypto_auth_hmacsha256_BYTES];
    crypto_auth_hmacsha256_final(&st, okm);

    /* crypto_secretbox_KEYBYTES = 32 = crypto_auth_hmacsha256_BYTES */
    memcpy(derived_key, okm, crypto_secretbox_KEYBYTES);
}

const char* wolf_encrypt(const char* data, const char* key) {
    if (!data || !key) return wolf_req_strdup("");
    wolf_crypto_init();
    unsigned char derived_key[crypto_secretbox_KEYBYTES];
    /* Fix #8: HKDF key derivation — replaces single-pass SHA-256 */
    wolf_derive_key_hkdf(key, derived_key);
    unsigned char nonce[crypto_secretbox_NONCEBYTES];
    randombytes_buf(nonce, sizeof(nonce));
    size_t data_len = strlen(data);
    size_t cipher_len = data_len + crypto_secretbox_MACBYTES;
    unsigned char* cipher = (unsigned char*)wolf_req_alloc(cipher_len);
    if (crypto_secretbox_easy(cipher, (const unsigned char*)data, data_len, nonce, derived_key) != 0)
        return wolf_req_strdup("");
    size_t blob_len = crypto_secretbox_NONCEBYTES + cipher_len;
    unsigned char* blob = (unsigned char*)wolf_req_alloc(blob_len);
    memcpy(blob, nonce, crypto_secretbox_NONCEBYTES);
    memcpy(blob + crypto_secretbox_NONCEBYTES, cipher, cipher_len);
    size_t b64_len = sodium_base64_encoded_len(blob_len, sodium_base64_VARIANT_ORIGINAL);
    char* b64 = (char*)wolf_req_alloc(b64_len);
    sodium_bin2base64(b64, b64_len, blob, blob_len, sodium_base64_VARIANT_ORIGINAL);
    return b64;
}
 
const char* wolf_decrypt(const char* data, const char* key) {
    if (!data || !key) return wolf_req_strdup("");
    wolf_crypto_init();
    unsigned char derived_key[crypto_secretbox_KEYBYTES];
    /* Fix #8: HKDF key derivation — replaces single-pass SHA-256 */
    wolf_derive_key_hkdf(key, derived_key);
    size_t b64_maxdec = strlen(data) * 3 / 4 + 4;
    unsigned char* blob = (unsigned char*)wolf_req_alloc(b64_maxdec);
    size_t blob_len = 0;
    if (sodium_base642bin(blob, b64_maxdec, data, strlen(data), NULL, &blob_len, NULL,
                          sodium_base64_VARIANT_ORIGINAL) != 0)
        return wolf_req_strdup("");
    if (blob_len < crypto_secretbox_NONCEBYTES + crypto_secretbox_MACBYTES)
        return wolf_req_strdup("");
    unsigned char* nonce  = blob;
    unsigned char* cipher = blob + crypto_secretbox_NONCEBYTES;
    size_t cipher_len     = blob_len - crypto_secretbox_NONCEBYTES;
    size_t plain_len      = cipher_len - crypto_secretbox_MACBYTES;
    char* plain = (char*)wolf_req_alloc(plain_len + 1);
    if (crypto_secretbox_open_easy((unsigned char*)plain, cipher, cipher_len,
                                   nonce, derived_key) != 0)
        return wolf_req_strdup("");
    plain[plain_len] = '\0';
    return plain;
}
 
/* --- Random / Token Generation --- */
 
const char* wolf_rand_bytes(int64_t length) {
    if (length <= 0) return wolf_req_strdup("");
    wolf_crypto_init();
    unsigned char* buf = (unsigned char*)wolf_req_alloc(length);
    randombytes_buf(buf, length);
    char* hex = (char*)wolf_req_alloc(length * 2 + 1);
    for (int64_t i = 0; i < length; i++) {
        hex[i*2]   = wolf_hex_lower[buf[i] >> 4];
        hex[i*2+1] = wolf_hex_lower[buf[i] & 0xf];
    }
    hex[length * 2] = '\0';
    return hex;
}

const char* wolf_rand_hex(int64_t length) {
    if (length <= 0) return wolf_req_strdup("");
    wolf_crypto_init();
    unsigned char* buf = (unsigned char*)wolf_req_alloc(length);
    randombytes_buf(buf, length);
    char* hex = (char*)wolf_req_alloc(length * 2 + 1);
    for (int64_t i = 0; i < length; i++) {
        hex[i*2]   = wolf_hex_lower[buf[i] >> 4];
        hex[i*2+1] = wolf_hex_lower[buf[i] & 0xf];
    }
    hex[length * 2] = '\0';
    return hex;
}
 
const char* wolf_rand_token(void) {
    wolf_crypto_init();
    unsigned char buf[32];
    randombytes_buf(buf, sizeof(buf));
    size_t b64_len = sodium_base64_encoded_len(sizeof(buf),
                         sodium_base64_VARIANT_URLSAFE_NO_PADDING);
    char* token = (char*)wolf_req_alloc(b64_len);
    sodium_bin2base64(token, b64_len, buf, sizeof(buf),
                      sodium_base64_VARIANT_URLSAFE_NO_PADDING);
    return token;
}
 
/* --- ID Generation --- */
 
const char* wolf_uuid_v4(void) {
    wolf_crypto_init();
    unsigned char rnd[16];
    randombytes_buf(rnd, sizeof(rnd));
    rnd[6] = (rnd[6] & 0x0F) | 0x40;
    rnd[8] = (rnd[8] & 0x3F) | 0x80;
    char* r = (char*)wolf_req_alloc(37);
    snprintf(r, 37,
        "%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
        rnd[0],rnd[1],rnd[2],rnd[3],rnd[4],rnd[5],rnd[6],rnd[7],
        rnd[8],rnd[9],rnd[10],rnd[11],rnd[12],rnd[13],rnd[14],rnd[15]);
    return r;
}
 
const char* wolf_uuid_v7(void) {
    wolf_crypto_init();
    struct timespec ts; clock_gettime(CLOCK_REALTIME, &ts);
    uint64_t ms = (uint64_t)ts.tv_sec * 1000ULL + (uint64_t)ts.tv_nsec / 1000000ULL;
    unsigned char rnd[10]; randombytes_buf(rnd, sizeof(rnd));
    unsigned char uuid[16];
    uuid[0]=(ms>>40)&0xFF; uuid[1]=(ms>>32)&0xFF; uuid[2]=(ms>>24)&0xFF;
    uuid[3]=(ms>>16)&0xFF; uuid[4]=(ms>>8)&0xFF;  uuid[5]=ms&0xFF;
    uuid[6]=(rnd[0]&0x0F)|0x70; uuid[7]=rnd[1];
    uuid[8]=(rnd[2]&0x3F)|0x80; uuid[9]=rnd[3];
    memcpy(uuid+10, rnd+4, 6);
    char* r = (char*)wolf_req_alloc(37);
    snprintf(r, 37,
        "%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
        uuid[0],uuid[1],uuid[2],uuid[3],uuid[4],uuid[5],uuid[6],uuid[7],
        uuid[8],uuid[9],uuid[10],uuid[11],uuid[12],uuid[13],uuid[14],uuid[15]);
    return r;
}
 
const char* wolf_nanoid(int64_t size) {
    wolf_crypto_init();
    if (size <= 0) size = 21;
    static const char alphabet[] =
        "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_-";
    unsigned char* rnd = (unsigned char*)wolf_req_alloc(size);
    randombytes_buf(rnd, size);
    char* id = (char*)wolf_req_alloc(size + 1);
    for (int64_t i = 0; i < size; i++) id[i] = alphabet[rnd[i] & 63];
    id[size] = '\0';
    return id;
}
 
const char* wolf_custom_id(const char* prefix, int64_t entropy) {
    if (!prefix) prefix = "";
    if (entropy <= 0) entropy = 12;
    const char* nano = wolf_nanoid(entropy);
    size_t total = strlen(prefix) + 1 + strlen(nano) + 1;
    char* id = (char*)wolf_req_alloc(total);
    snprintf(id, total, "%s_%s", prefix, nano);
    return id;
}
 
/* --- Encoding --- */
 
const char* wolf_base64_url_encode(const char* s) {
    if (!s) return wolf_req_strdup("");
    wolf_crypto_init();
    size_t len = strlen(s);
    size_t b64_len = sodium_base64_encoded_len(len, sodium_base64_VARIANT_URLSAFE_NO_PADDING);
    char* out = (char*)wolf_req_alloc(b64_len);
    sodium_bin2base64(out, b64_len, (const unsigned char*)s, len,
                      sodium_base64_VARIANT_URLSAFE_NO_PADDING);
    return out;
}
 
const char* wolf_base64_url_decode(const char* s) {
    if (!s) return wolf_req_strdup("");
    wolf_crypto_init();
    size_t max_len = strlen(s) * 3 / 4 + 4;
    unsigned char* buf = (unsigned char*)wolf_req_alloc(max_len + 1);
    size_t bin_len = 0;
    if (sodium_base642bin(buf, max_len, s, strlen(s), NULL, &bin_len, NULL,
                          sodium_base64_VARIANT_URLSAFE_NO_PADDING) != 0)
        return wolf_req_strdup("");
    buf[bin_len] = '\0';
    return (const char*)buf;
}
 
const char* wolf_hex_encode(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len = strlen(s);
    char* hex = (char*)wolf_req_alloc(len * 2 + 1);
    sodium_bin2hex(hex, len * 2 + 1, (const unsigned char*)s, len);
    return hex;
}
 
const char* wolf_hex_decode(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t hex_len = strlen(s);
    size_t bin_max = hex_len / 2 + 1;
    unsigned char* bin = (unsigned char*)wolf_req_alloc(bin_max + 1);
    size_t bin_len = 0;
    if (sodium_hex2bin(bin, bin_max, s, hex_len, NULL, &bin_len, NULL) != 0)
        return wolf_req_strdup("");
    bin[bin_len] = '\0';
    return (const char*)bin;
}
 
/* --- JWT — HMAC-SHA256 --- */
 
static const char* wolf_b64url(const unsigned char* data, size_t len) {
    wolf_crypto_init();
    size_t b64_len = sodium_base64_encoded_len(len, sodium_base64_VARIANT_URLSAFE_NO_PADDING);
    char* out = (char*)wolf_req_alloc(b64_len);
    sodium_bin2base64(out, b64_len, data, len, sodium_base64_VARIANT_URLSAFE_NO_PADDING);
    return out;
}
 
const char* wolf_jwt_encode(const char* payload, const char* secret) {
    if (!payload || !secret) return wolf_req_strdup("");
    wolf_crypto_init();
    const char* header_json = "{\"alg\":\"HS256\",\"typ\":\"JWT\"}";
    const char* header_b64  = wolf_b64url((const unsigned char*)header_json, strlen(header_json));
    const char* payload_b64 = wolf_b64url((const unsigned char*)payload, strlen(payload));
    size_t signing_len = strlen(header_b64) + 1 + strlen(payload_b64) + 1;
    char* signing_input = (char*)wolf_req_alloc(signing_len);
    snprintf(signing_input, signing_len, "%s.%s", header_b64, payload_b64);
    unsigned char sig[EVP_MAX_MD_SIZE]; unsigned int sig_len = 0;
    HMAC(EVP_sha256(), secret, strlen(secret),
         (const unsigned char*)signing_input, strlen(signing_input),
         sig, &sig_len);
    const char* sig_b64 = wolf_b64url(sig, sig_len);
    size_t token_len = strlen(header_b64) + 1 + strlen(payload_b64) + 1 + strlen(sig_b64) + 1;
    char* token = (char*)wolf_req_alloc(token_len);
    snprintf(token, token_len, "%s.%s.%s", header_b64, payload_b64, sig_b64);
    return token;
}
 
const char* wolf_jwt_decode(const char* token, const char* secret) {
    if (!token || !secret) return NULL;
    wolf_crypto_init();
    const char* dot1 = strchr(token, '.');
    if (!dot1) return NULL;
    const char* dot2 = strchr(dot1 + 1, '.');
    if (!dot2) return NULL;
    size_t header_len  = dot1 - token;
    size_t payload_len = dot2 - dot1 - 1;
    size_t sig_len     = strlen(dot2 + 1);
    char* header_b64  = (char*)wolf_req_alloc(header_len  + 1);
    char* payload_b64 = (char*)wolf_req_alloc(payload_len + 1);
    char* sig_b64     = (char*)wolf_req_alloc(sig_len     + 1);
    memcpy(header_b64,  token,    header_len);  header_b64[header_len]   = '\0';
    memcpy(payload_b64, dot1 + 1, payload_len); payload_b64[payload_len] = '\0';
    memcpy(sig_b64,     dot2 + 1, sig_len);     sig_b64[sig_len]         = '\0';
    size_t signing_len = header_len + 1 + payload_len + 1;
    char* signing_input = (char*)wolf_req_alloc(signing_len);
    snprintf(signing_input, signing_len, "%s.%s", header_b64, payload_b64);
    unsigned char expected_sig[EVP_MAX_MD_SIZE]; unsigned int expected_sig_len = 0;
    HMAC(EVP_sha256(), secret, strlen(secret),
         (const unsigned char*)signing_input, strlen(signing_input),
         expected_sig, &expected_sig_len);
    const char* expected_b64 = wolf_b64url(expected_sig, expected_sig_len);
    if (!wolf_hash_equals(expected_b64, sig_b64)) return NULL;
    size_t max_dec = payload_len * 3 / 4 + 4;
    unsigned char* decoded = (unsigned char*)wolf_req_alloc(max_dec + 1);
    size_t dec_len = 0;
    if (sodium_base642bin(decoded, max_dec, payload_b64, payload_len, NULL, &dec_len, NULL,
                          sodium_base64_VARIANT_URLSAFE_NO_PADDING) != 0)
        return NULL;
    decoded[dec_len] = '\0';
    return (const char*)decoded;
}
 
const char* wolf_jwt_decode_unverified(const char* token) {
    if (!token) return NULL;
    wolf_crypto_init();
    const char* dot1 = strchr(token, '.');
    if (!dot1) return NULL;
    const char* dot2 = strchr(dot1 + 1, '.');
    if (!dot2) return NULL;
    size_t payload_len = dot2 - dot1 - 1;
    size_t max_dec = payload_len * 3 / 4 + 4;
    unsigned char* decoded = (unsigned char*)wolf_req_alloc(max_dec + 1);
    size_t dec_len = 0;
    if (sodium_base642bin(decoded, max_dec, dot1 + 1, payload_len, NULL, &dec_len, NULL,
                          sodium_base64_VARIANT_URLSAFE_NO_PADDING) != 0)
        return NULL;
    decoded[dec_len] = '\0';
    return (const char*)decoded;
}
 
int wolf_jwt_expired(const char* token) {
    if (!token) return 1;
    const char* payload = wolf_jwt_decode_unverified(token);
    if (!payload) return 1;
    const char* exp_field = strstr(payload, "\"exp\":");
    if (!exp_field) return 0;
    exp_field += 6;
    while (*exp_field == ' ') exp_field++;
    int64_t exp = (int64_t)atoll(exp_field);
    return wolf_time_now() > exp ? 1 : 0;
}
 
/* --- Curve25519 ECDH --- */
 
const char* wolf_curve25519_keypair(void) {
    wolf_crypto_init();
    unsigned char pk[crypto_box_PUBLICKEYBYTES];
    unsigned char sk[crypto_box_SECRETKEYBYTES];
    crypto_box_keypair(pk, sk);
    char* pk_hex = (char*)wolf_req_alloc(crypto_box_PUBLICKEYBYTES * 2 + 1);
    char* sk_hex = (char*)wolf_req_alloc(crypto_box_SECRETKEYBYTES * 2 + 1);
    sodium_bin2hex(pk_hex, crypto_box_PUBLICKEYBYTES * 2 + 1, pk, crypto_box_PUBLICKEYBYTES);
    sodium_bin2hex(sk_hex, crypto_box_SECRETKEYBYTES * 2 + 1, sk, crypto_box_SECRETKEYBYTES);
    size_t out_len = strlen(pk_hex) + strlen(sk_hex) + 32;
    char* out = (char*)wolf_req_alloc(out_len);
    snprintf(out, out_len, "{\"public\":\"%s\",\"secret\":\"%s\"}", pk_hex, sk_hex);
    return out;
}
 
const char* wolf_curve25519_shared(const char* my_secret_hex, const char* their_public_hex) {
    if (!my_secret_hex || !their_public_hex) return wolf_req_strdup("");
    wolf_crypto_init();
    unsigned char sk[crypto_box_SECRETKEYBYTES];
    unsigned char pk[crypto_box_PUBLICKEYBYTES];
    unsigned char shared[crypto_scalarmult_BYTES];
    size_t sk_len = 0, pk_len = 0;
    sodium_hex2bin(sk, sizeof(sk), my_secret_hex,    strlen(my_secret_hex),    NULL, &sk_len, NULL);
    sodium_hex2bin(pk, sizeof(pk), their_public_hex, strlen(their_public_hex), NULL, &pk_len, NULL);
    if (crypto_scalarmult(shared, sk, pk) != 0) return wolf_req_strdup("");
    char* hex = (char*)wolf_req_alloc(crypto_scalarmult_BYTES * 2 + 1);
    sodium_bin2hex(hex, crypto_scalarmult_BYTES * 2 + 1, shared, crypto_scalarmult_BYTES);
    return hex;
}
 
/* --- RSA Sign / Verify --- */
 
const char* wolf_sign(const char* data, const char* privkey_pem) {
    if (!data || !privkey_pem) {
        WOLF_LOG("[WOLF-CRYPTO] sign error: missing data or key\n");
        return wolf_req_strdup("");
    }
    wolf_crypto_init();
    BIO* bio = BIO_new_mem_buf(privkey_pem, -1);
    EVP_PKEY* pkey = PEM_read_bio_PrivateKey(bio, NULL, NULL, NULL);
    BIO_free(bio);
    if (!pkey) {
        WOLF_LOG("[WOLF-CRYPTO] sign error: failed to read private key\n");
        return wolf_req_strdup("");
    }
    EVP_MD_CTX* ctx = EVP_MD_CTX_new();
    if (!ctx) {
        EVP_PKEY_free(pkey);
        WOLF_LOG("[WOLF-CRYPTO] sign error: failed to create MD context\n");
        return wolf_req_strdup("");
    }
    if (EVP_DigestSignInit(ctx, NULL, EVP_sha256(), NULL, pkey) <= 0) {
        EVP_MD_CTX_free(ctx);
        EVP_PKEY_free(pkey);
        WOLF_LOG("[WOLF-CRYPTO] sign error: DigestSignInit failed\n");
        return wolf_req_strdup("");
    }
    if (EVP_DigestSignUpdate(ctx, data, strlen(data)) <= 0) {
        EVP_MD_CTX_free(ctx);
        EVP_PKEY_free(pkey);
        WOLF_LOG("[WOLF-CRYPTO] sign error: DigestSignUpdate failed\n");
        return wolf_req_strdup("");
    }
    size_t sig_len = 0;
    EVP_DigestSignFinal(ctx, NULL, &sig_len);
    unsigned char* sig = (unsigned char*)wolf_req_alloc(sig_len);
    if (!sig) {
        EVP_MD_CTX_free(ctx);
        EVP_PKEY_free(pkey);
        return wolf_req_strdup("");
    }
    if (EVP_DigestSignFinal(ctx, sig, &sig_len) <= 0) {
        EVP_MD_CTX_free(ctx);
        EVP_PKEY_free(pkey);
        WOLF_LOG("[WOLF-CRYPTO] sign error: DigestSignFinal failed\n");
        return wolf_req_strdup("");
    }
    EVP_MD_CTX_free(ctx);
    EVP_PKEY_free(pkey);
    return wolf_b64url(sig, sig_len);
}
 
int wolf_verify(const char* data, const char* signature_b64, const char* pubkey_pem) {
    if (!data || !signature_b64 || !pubkey_pem) {
        WOLF_LOG("[WOLF-CRYPTO] verify error: missing arguments\n");
        return 0;
    }
    wolf_crypto_init();
    BIO* bio = BIO_new_mem_buf(pubkey_pem, -1);
    EVP_PKEY* pkey = PEM_read_bio_PUBKEY(bio, NULL, NULL, NULL);
    BIO_free(bio);
    if (!pkey) {
        WOLF_LOG("[WOLF-CRYPTO] verify error: failed to read public key\n");
        return 0;
    }
    size_t sig_max = strlen(signature_b64) * 3 / 4 + 4;
    unsigned char* sig = (unsigned char*)wolf_req_alloc(sig_max);
    if (!sig) {
        EVP_PKEY_free(pkey);
        return 0;
    }
    size_t sig_len = 0;
    if (sodium_base642bin(sig, sig_max, signature_b64, strlen(signature_b64), NULL, &sig_len, NULL,
                      sodium_base64_VARIANT_URLSAFE_NO_PADDING) != 0) {
        EVP_PKEY_free(pkey);
        WOLF_LOG("[WOLF-CRYPTO] verify error: base64 decode failed\n");
        return 0;
    }
    EVP_MD_CTX* ctx = EVP_MD_CTX_new();
    if (!ctx) {
        EVP_PKEY_free(pkey);
        return 0;
    }
    if (EVP_DigestVerifyInit(ctx, NULL, EVP_sha256(), NULL, pkey) <= 0) {
        EVP_MD_CTX_free(ctx);
        EVP_PKEY_free(pkey);
        WOLF_LOG("[WOLF-CRYPTO] verify error: DigestVerifyInit failed\n");
        return 0;
    }
    if (EVP_DigestVerifyUpdate(ctx, data, strlen(data)) <= 0) {
        EVP_MD_CTX_free(ctx);
        EVP_PKEY_free(pkey);
        return 0;
    }
    int result = EVP_DigestVerifyFinal(ctx, sig, sig_len) == 1 ? 1 : 0;
    EVP_MD_CTX_free(ctx);
    EVP_PKEY_free(pkey);
    return result;
}
#endif /* WOLF_FREESTANDING */
 
/* ========== Output & Debugging ========== */

void wolf_dump(const char* val) {
    if (val) printf("[dump] string(%zu) \"%s\"\n", strlen(val), val);
    else printf("[dump] NULL\n");
}
void wolf_dd(const char* val) { wolf_dump(val); exit(0); }
void wolf_log_info(const char* msg)    { if (msg) fprintf(stderr,"[INFO] %s\n",msg); }
void wolf_log_warning(const char* msg) { if (msg) fprintf(stderr,"[WARN] %s\n",msg); }
/* ================================================================ *
 * Error Handling (Phase 4)
 * ================================================================ */
__thread const char* wolf_tl_error = NULL;
__thread const char* wolf_qb_last_error = NULL;

void wolf_throw(const char* msg) {
    wolf_tl_error = msg;
}

const char* wolf_get_error(void) {
    const char* err = wolf_tl_error;
    wolf_tl_error = NULL; /* consumed */
    return err;
}

int wolf_has_error(void) {
    return wolf_tl_error != NULL;
}

void wolf_clear_error(void) {
    wolf_tl_error = NULL;
}

void wolf_log_error(const char* msg)   { if (msg) fprintf(stderr,"[ERROR] %s\n",msg); }

const char* wolf_json_pretty(const char* json) {
    return json ? wolf_req_strdup(json) : wolf_req_strdup("null");
}

/* ========== STDLIB-10 — Wolf-Specific Utilities ========== */

/* ---- Money ----
 * All money functions work in cents (int64) to avoid floating-point errors.
 * wolf_money_format(cents, symbol) → "$12.34"
 * Arithmetic functions return new cent values.                             */
const char* wolf_money_format(int64_t cents, const char* symbol) {
    if (!symbol) symbol = "$";
    int64_t abs_cents = cents < 0 ? -cents : cents;
    int64_t whole = abs_cents / 100;
    int64_t frac  = abs_cents % 100;
    char buf[64];
    snprintf(buf, sizeof(buf), "%s%s%lld.%02lld",
             cents < 0 ? "-" : "",
             symbol,
             (long long)whole,
             (long long)frac);
    return wolf_req_strdup(buf);
}
int64_t wolf_money_add(int64_t a, int64_t b)      { return a + b; }
int64_t wolf_money_subtract(int64_t a, int64_t b)  { return a - b; }
int64_t wolf_money_multiply(int64_t cents, double factor) {
    return (int64_t)((double)cents * factor + 0.5);
}
int64_t wolf_money_divide(int64_t cents, double divisor) {
    if (divisor == 0.0) return 0;
    return (int64_t)((double)cents / divisor + 0.5);
}
int64_t wolf_money_percentage(int64_t cents, double pct) {
    return (int64_t)((double)cents * pct / 100.0 + 0.5);
}

/* ---- Pluralise ----
 * wolf_pluralise(word, count) → singular or plural form.
 * Handles English irregulars and common suffix rules.             */
const char* wolf_pluralise(const char* word, int64_t count) {
    if (!word) return wolf_req_strdup("");
    if (count == 1) return wolf_req_strdup(word);

    /* Irregulars */
    static const char* irregulars[][2] = {
        {"man","men"},{"woman","women"},{"child","children"},
        {"person","people"},{"tooth","teeth"},{"foot","feet"},
        {"mouse","mice"},{"goose","geese"},{"ox","oxen"},
        {"leaf","leaves"},{"knife","knives"},{"life","lives"},
        {"wolf","wolves"},{"shelf","shelves"},{"half","halves"},
        {"calf","calves"},{"loaf","loaves"},
        {NULL,NULL}
    };
    for (int i = 0; irregulars[i][0]; i++) {
        if (strcasecmp(word, irregulars[i][0]) == 0)
            return wolf_req_strdup(irregulars[i][1]);
    }

    size_t len = strlen(word);
    if (len == 0) return wolf_req_strdup(word);

    char last  = word[len-1];
    char last2 = len >= 2 ? word[len-2] : '\0';

    /* -s, -x, -z, -ch, -sh → +es */
    if (last=='s'||last=='x'||last=='z'||
        (last=='h'&&(last2=='c'||last2=='s'))) {
        char* r = (char*)wolf_req_alloc(len+3);
        memcpy(r, word, len);
        r[len]='e'; r[len+1]='s'; r[len+2]='\0';
        return r;
    }
    /* -y (preceded by consonant) → -ies */
    if (last=='y' && last2 && !strchr("aeiouAEIOU", last2)) {
        char* r = (char*)wolf_req_alloc(len+3);
        memcpy(r, word, len-1);
        memcpy(r+len-1, "ies", 4);
        return r;
    }
    /* default → +s */
    char* r = (char*)wolf_req_alloc(len+2);
    memcpy(r, word, len);
    r[len]='s'; r[len+1]='\0';
    return r;
}

/* ---- Phone Format ----
 * wolf_phone_format(number, region) → normalised E.164-ish string.
 * African-first: strips leading 0, prepends country code for known regions.
 * region examples: "NG" (Nigeria +234), "GH" (Ghana +233), "KE" (Kenya +254),
 *                  "ZA" (South Africa +27), "US" (+1), "" (passthrough)       */
const char* wolf_phone_format(const char* number, const char* region) {
    if (!number) return wolf_req_strdup("");
    /* Strip all spaces, dashes, parentheses */
    char clean[32];
    int ci = 0;
    for (const char* p = number; *p && ci < 30; p++) {
        if (isdigit((unsigned char)*p) || (*p=='+' && ci==0))
            clean[ci++] = *p;
    }
    clean[ci] = '\0';

    /* If already E.164 format (starts with +), return as-is */
    if (clean[0] == '+') return wolf_req_strdup(clean);

    /* Remove leading zero */
    const char* digits = clean;
    if (*digits == '0') digits++;

    static const struct { const char* code; const char* prefix; } regions[] = {
        {"NG","234"},{"GH","233"},{"KE","254"},{"ZA","27"},{"TZ","255"},
        {"UG","256"},{"RW","250"},{"ET","251"},{"SN","221"},{"CI","225"},
        {"US","1"},{"GB","44"},{"IN","91"},{"AU","61"},{"CA","1"},
        {NULL,NULL}
    };

    const char* prefix = "";
    if (region && *region) {
        for (int i = 0; regions[i].code; i++) {
            if (strcasecmp(region, regions[i].code)==0) {
                prefix = regions[i].prefix;
                break;
            }
        }
    }

    char out[48];
    if (*prefix)
        snprintf(out, sizeof(out), "+%s%s", prefix, digits);
    else
        snprintf(out, sizeof(out), "+%s", digits);
    return wolf_req_strdup(out);
}

/* ---- log_debug ----
 * Only prints when the WOLF_DEBUG environment variable is set.
 * Safe under freestanding (getenv is stdlib — guarded).          */
#ifndef WOLF_FREESTANDING
void wolf_log_debug(const char* msg) {
    if (msg && getenv("WOLF_DEBUG")) fprintf(stderr, "[DEBUG] %s\n", msg);
}
#else
void wolf_log_debug(const char* msg) { (void)msg; }
#endif

/* ---- retry ----
 * wolf_retry_wrap: abstract wrapper — callers check an int result.
 * The actual "retry a closure" pattern requires closures (Phase 4).
 * For now: wolf_retry_sleep(attempts, delay_ms) — backs off and
 * returns the attempt count, useful for manual retry loops.
 * Example:
 *   $ok = false
 *   for ($i = 0; $i < 3; $i++) {
 *       $ok = some_op()
 *       if ($ok) { break }
 *       retry_sleep(1, 200)   // sleep 200ms
 *   }                                                            */
void wolf_retry_sleep(int64_t attempt, int64_t delay_ms) {
#ifndef WOLF_FREESTANDING
    int64_t sleep_ms = delay_ms;
    /* Exponential backoff: delay * 2^attempt, capped at 30s */
    for (int64_t i = 0; i < attempt && sleep_ms < 30000; i++) sleep_ms *= 2;
    struct timespec ts = { sleep_ms / 1000, (sleep_ms % 1000) * 1000000L };
    nanosleep(&ts, NULL);
#else
    (void)attempt; (void)delay_ms;
#endif
}

void* wolf_json_decode(const char* json) {
    if (!json) return wolf_map_create();
    while (*json && (*json==' '||*json=='\t'||*json=='\n')) json++;

    if (*json == '[') {
        void* arr = wolf_array_create();
        json++;
        while (*json) {
            while (*json&&(*json==' '||*json=='\t'||*json=='\n'||*json==',')) json++;
            if (*json==']') break;
            if (*json=='"') {
                json++;
                size_t vcap=256; char* val=(char*)wolf_req_alloc(vcap); int vi=0;
                while (*json&&*json!='"') {
                    if ((size_t)vi>=vcap-8) { size_t old_vcap=vcap; vcap*=2; char* nv=(char*)json_decode_realloc(val,old_vcap,vcap); if(!nv){break;} val=nv; }
                    if (*json=='\\'&&*(json+1)) {
                        json++;
                        switch(*json) {
                            case 'n': val[vi++]='\n'; break; case 't': val[vi++]='\t'; break;
                            case 'r': val[vi++]='\r'; break; case '"': val[vi++]='"';  break;
                            case '\\':val[vi++]='\\'; break; case '/': val[vi++]='/';  break;
                            case 'u': {
                                json++; unsigned int cp=0;
                                for(int ci=0;ci<4&&*json;ci++,json++){cp<<=4;char hx=*json;if(hx>='0'&&hx<='9')cp|=(hx-'0');else if(hx>='a'&&hx<='f')cp|=(hx-'a'+10);else if(hx>='A'&&hx<='F')cp|=(hx-'A'+10);}
                                json--;
                                if(cp>=0xD800&&cp<=0xDBFF&&json[1]=='\\'&&json[2]=='u') {
                                    json+=3; unsigned int low_cp=0;
                                    for(int ci=0;ci<4&&*json;ci++,json++){low_cp<<=4;char hx=*json;if(hx>='0'&&hx<='9')low_cp|=(hx-'0');else if(hx>='a'&&hx<='f')low_cp|=(hx-'a'+10);else if(hx>='A'&&hx<='F')low_cp|=(hx-'A'+10);}
                                    json--;
                                    if(low_cp>=0xDC00&&low_cp<=0xDFFF) cp=0x10000+((cp-0xD800)<<10)+(low_cp-0xDC00);
                                }
                                if((size_t)vi>=vcap-8){ size_t old_vcap=vcap; vcap*=2; char* nv=(char*)json_decode_realloc(val,old_vcap,vcap); if(!nv){break;} val=nv; }
                                if(cp<0x80){val[vi++]=(char)cp;}else if(cp<0x800){val[vi++]=(char)(0xC0|(cp>>6));val[vi++]=(char)(0x80|(cp&0x3F));}else if(cp<0x10000){val[vi++]=(char)(0xE0|(cp>>12));val[vi++]=(char)(0x80|((cp>>6)&0x3F));val[vi++]=(char)(0x80|(cp&0x3F));}else{val[vi++]=(char)(0xF0|(cp>>18));val[vi++]=(char)(0x80|((cp>>12)&0x3F));val[vi++]=(char)(0x80|((cp>>6)&0x3F));val[vi++]=(char)(0x80|(cp&0x3F));}
                                break;
                            }
                            default: val[vi++]=*json; break;
                        }
                    } else { val[vi++]=*json; }
                    json++;
                }
                if (val) val[vi]='\0';
                if (*json=='"') json++;
                wolf_value_t* sv=wolf_val_make(WOLF_TYPE_STRING);
                sv->val.s=val?wolf_req_strdup(val):wolf_req_strdup("");
                wolf_array_push(arr,sv);
            } else if (*json=='{') {
                const char* start=json; int depth=0;
                while(*json){if(*json=='{')depth++;else if(*json=='}'){depth--;if(depth==0){json++;break;}}json++;}
                char* nested=strndup(start,json-start); wolf_array_push(arr,wolf_json_decode(nested)); free(nested);
            } else if (*json=='[') {
                const char* start=json; int depth=0;
                while(*json){if(*json=='[')depth++;else if(*json==']'){depth--;if(depth==0){json++;break;}}json++;}
                char* nested=strndup(start,json-start); wolf_array_push(arr,wolf_json_decode(nested)); free(nested);
            } else if (*json=='t'&&strncmp(json,"true",4)==0) {
                json+=4; wolf_value_t* v=wolf_val_make(WOLF_TYPE_BOOL); v->val.b=1; wolf_array_push(arr,v);
            } else if (*json=='f'&&strncmp(json,"false",5)==0) {
                json+=5; wolf_value_t* v=wolf_val_make(WOLF_TYPE_BOOL); v->val.b=0; wolf_array_push(arr,v);
            } else if (*json=='n'&&strncmp(json,"null",4)==0) {
                json+=4; wolf_array_push(arr,NULL);
            } else {
                char num[64]={0}; int ni=0,is_float=0;
                if(*json=='-') num[ni++]=*json++;
                while(*json&&((*json>='0'&&*json<='9')||*json=='.')&&ni<63){if(*json=='.') is_float=1; num[ni++]=*json++;}
                wolf_value_t* v=wolf_val_make(is_float?WOLF_TYPE_FLOAT:WOLF_TYPE_INT);
                if(is_float) v->val.f=atof(num); else v->val.i=atoll(num);
                wolf_array_push(arr,v);
            }
        }
        return arr;
    }

    if (*json != '{') return wolf_map_create();

    void* map = wolf_map_create();
    json++;

    while (*json) {
        while (*json&&(*json==' '||*json=='\t'||*json=='\n'||*json==',')) json++;
        if (*json=='}') break;
        if (*json!='"') break;
        json++;

        size_t key_cap=256; char* key=(char*)wolf_req_alloc(key_cap); if(!key) break;
        int ki=0;
        while (*json&&*json!='"') {
            if((size_t)ki>=key_cap-1){size_t old_sz=key_cap;key_cap*=2;char* nk=(char*)json_decode_realloc(key,old_sz,key_cap);if(!nk){free(key);break;}key=nk;}
            key[ki++]=*json++;
        }
        key[ki]='\0';
        if (*json=='"') json++;
        while (*json&&(*json==' '||*json=='\t'||*json==':')) json++;

        if (*json=='"') {
            json++;
            size_t val_cap=256; char* val=(char*)wolf_req_alloc(val_cap); if(!val){break;} int vi=0;
            while (*json&&*json!='"') {
                if((size_t)vi>=val_cap-8){size_t old_sz=val_cap;val_cap*=2;char* nv=(char*)json_decode_realloc(val,old_sz,val_cap);if(!nv){free(val);val=NULL;break;}val=nv;}
                if(*json=='\\'&&*(json+1)){
                    json++;
                    switch(*json){
                        case 'n':val[vi++]='\n';break; case 't':val[vi++]='\t';break;
                        case 'r':val[vi++]='\r';break; case '"':val[vi++]='"'; break;
                        case '\\':val[vi++]='\\';break; case '/':val[vi++]='/'; break;
                        case 'u': {
                            json++; unsigned int cp=0;
                            for(int ci=0;ci<4&&*json;ci++,json++){cp<<=4;char hx=*json;if(hx>='0'&&hx<='9')cp|=(hx-'0');else if(hx>='a'&&hx<='f')cp|=(hx-'a'+10);else if(hx>='A'&&hx<='F')cp|=(hx-'A'+10);}
                            json--;
                            if(cp>=0xD800&&cp<=0xDBFF&&json[1]=='\\'&&json[2]=='u') {
                                json+=3; unsigned int low_cp=0;
                                for(int ci=0;ci<4&&*json;ci++,json++){low_cp<<=4;char hx=*json;if(hx>='0'&&hx<='9')low_cp|=(hx-'0');else if(hx>='a'&&hx<='f')low_cp|=(hx-'a'+10);else if(hx>='A'&&hx<='F')low_cp|=(hx-'A'+10);}
                                json--;
                                if(low_cp>=0xDC00&&low_cp<=0xDFFF) cp=0x10000+((cp-0xD800)<<10)+(low_cp-0xDC00);
                            }
                            if((size_t)vi>=val_cap-8){size_t old_sz=val_cap;val_cap*=2;char* nv=(char*)json_decode_realloc(val,old_sz,val_cap);if(!nv){free(val);val=NULL;break;}val=nv;}
                            if(cp<0x80){val[vi++]=(char)cp;}else if(cp<0x800){val[vi++]=(char)(0xC0|(cp>>6));val[vi++]=(char)(0x80|(cp&0x3F));}else if(cp<0x10000){val[vi++]=(char)(0xE0|(cp>>12));val[vi++]=(char)(0x80|((cp>>6)&0x3F));val[vi++]=(char)(0x80|(cp&0x3F));}else{val[vi++]=(char)(0xF0|(cp>>18));val[vi++]=(char)(0x80|((cp>>12)&0x3F));val[vi++]=(char)(0x80|((cp>>6)&0x3F));val[vi++]=(char)(0x80|(cp&0x3F));}
                            break;
                        }
                        default: val[vi++]=*json; break;
                    }
                } else { val[vi++]=*json; }
                json++;
            }
            if(val) val[vi]='\0';
            if(*json=='"') json++;
            wolf_value_t* sv=wolf_val_make(WOLF_TYPE_STRING);
            sv->val.s=(val&&vi>0)?wolf_req_strdup(val):wolf_req_strdup("");
            wolf_map_set(map,key,sv);
        } else if (*json=='t'&&strncmp(json,"true",4)==0)  { json+=4; wolf_map_set_bool(map,key,1); }
        else if (*json=='f'&&strncmp(json,"false",5)==0)   { json+=5; wolf_map_set_bool(map,key,0); }
        else if (*json=='n'&&strncmp(json,"null",4)==0)    { json+=4; wolf_map_set(map,key,NULL); }
        else if (*json=='[') {
            const char* start=json; int depth=0;
            while(*json){if(*json=='[')depth++;else if(*json==']'){depth--;if(depth==0){json++;break;}}json++;}
            char* nested=strndup(start,json-start);
            wolf_value_t* v=wolf_val_make(WOLF_TYPE_ARRAY); v->val.ptr=wolf_json_decode(nested);
            free(nested); wolf_map_set(map,key,v);
        } else if (*json=='{') {
            int depth=0; const char* start=json;
            while(*json){if(*json=='{')depth++;else if(*json=='}'){depth--;if(depth==0){json++;break;}}json++;}
            char* nested=strndup(start,json-start);
            wolf_map_set(map,key,wolf_json_decode(nested)); free(nested);
        } else {
            char num[64]={0}; int ni=0,is_float=0;
            if(*json=='-') num[ni++]=*json++;
            while(*json&&((*json>='0'&&*json<='9')||*json=='.')&&ni<63){if(*json=='.') is_float=1; num[ni++]=*json++;}
            if(is_float) wolf_map_set_float(map,key,atof(num));
            else         wolf_map_set_int(map,key,atoll(num));
        }
    }
    return map;
}

/* ========== Phase 3 Stdlib — Date/Time Extras ========== */

int64_t wolf_time_ms(void) {
    struct timespec ts; clock_gettime(CLOCK_REALTIME,&ts);
    return (int64_t)(ts.tv_sec*1000LL+ts.tv_nsec/1000000LL);
}
int64_t wolf_time_ns(void) {
    struct timespec ts; clock_gettime(CLOCK_REALTIME,&ts);
    return (int64_t)(ts.tv_sec*1000000000LL+ts.tv_nsec);
}
int64_t wolf_mktime(int64_t hour,int64_t min,int64_t sec,int64_t mon,int64_t day,int64_t year) {
    struct tm t={0};
    t.tm_hour=(int)hour; t.tm_min=(int)min; t.tm_sec=(int)sec;
    t.tm_mon=(int)mon-1; t.tm_mday=(int)day; t.tm_year=(int)year-1900; t.tm_isdst=-1;
    return (int64_t)mktime(&t);
}
int64_t wolf_date_diff(int64_t ts1, int64_t ts2) { return ts2>ts1?ts2-ts1:ts1-ts2; }
const char* wolf_date_format(int64_t timestamp, const char* format) { return wolf_time_date(format,timestamp); }
int64_t wolf_day_of_week(int64_t timestamp) {
    time_t t=(time_t)timestamp; struct tm* info=localtime(&t);
    return (int64_t)info->tm_wday;
}
int64_t wolf_days_in_month(int64_t month, int64_t year) {
    int days_per_month[]={31,28,31,30,31,30,31,31,30,31,30,31};
    if(month<1||month>12) return 0;
    int d=days_per_month[month-1];
    if(month==2&&(year%4==0&&(year%100!=0||year%400==0))) d=29;
    return (int64_t)d;
}
int64_t wolf_is_leap_year(int64_t year) {
    return (year%4==0&&(year%100!=0||year%400==0));
}
int64_t wolf_strtotime(const char* str) {
    if (!str) return 0;
    struct tm t={0};
    if (sscanf(str,"%d-%d-%d %d:%d:%d",&t.tm_year,&t.tm_mon,&t.tm_mday,&t.tm_hour,&t.tm_min,&t.tm_sec)>=3)
        { t.tm_year-=1900; t.tm_mon-=1; t.tm_isdst=-1; return (int64_t)mktime(&t); }
    if (sscanf(str,"%d-%d-%d",&t.tm_year,&t.tm_mon,&t.tm_mday)==3)
        { t.tm_year-=1900; t.tm_mon-=1; t.tm_isdst=-1; return (int64_t)mktime(&t); }
    if (strcmp(str,"now")==0) return (int64_t)time(NULL);
    if (strcmp(str,"today")==0) { time_t now=time(NULL); struct tm* tn=localtime(&now); tn->tm_hour=tn->tm_min=tn->tm_sec=0; return (int64_t)mktime(tn); }
    if (strcmp(str,"tomorrow")==0) return (int64_t)time(NULL)+86400;
    if (strcmp(str,"yesterday")==0) return (int64_t)time(NULL)-86400;
    int n;
    if (sscanf(str,"+%d days",&n)==1)  return (int64_t)time(NULL)+n*86400;
    if (sscanf(str,"-%d days",&n)==1)  return (int64_t)time(NULL)-n*86400;
    if (sscanf(str,"+%d hours",&n)==1) return (int64_t)time(NULL)+n*3600;
    if (sscanf(str,"-%d hours",&n)==1) return (int64_t)time(NULL)-n*3600;
    return 0;
}

/* ========== Phase 3 Stdlib — Validation ========== */

int wolf_is_email(const char* s) {
    if (!s) return 0;
    const char* at=strchr(s,'@');
    if (!at||at==s) return 0;
    const char* dot=strchr(at,'.');
    if (!dot||dot==at+1||*(dot+1)=='\0') return 0;
    for (const char* p=s;*p;p++) if (isspace((unsigned char)*p)) return 0;
    return 1;
}
int wolf_is_url(const char* s) {
    if (!s) return 0;
    return (strncmp(s,"http://",7)==0||strncmp(s,"https://",8)==0||strncmp(s,"ftp://",6)==0);
}
int wolf_is_phone(const char* s) {
    if (!s) return 0;
    const char* p=s; if (*p=='+') p++;
    int digits=0;
    while (*p) { if(isdigit((unsigned char)*p)) digits++; else if(*p!=' '&&*p!='-'&&*p!='('&&*p!=')') return 0; p++; }
    return digits>=7&&digits<=15;
}
int wolf_is_uuid(const char* s) {
    if (!s||strlen(s)!=36) return 0;
    for (int i=0;i<36;i++) {
        if (i==8||i==13||i==18||i==23) { if(s[i]!='-') return 0; }
        else if (!isxdigit((unsigned char)s[i])) return 0;
    }
    return 1;
}
int wolf_is_json(const char* s) {
    if (!s||!*s) return 0;
    while (isspace((unsigned char)*s)) s++;
    return *s=='{'||*s=='[';
}
int wolf_is_ip(const char* s) {
    if (!s) return 0;
    int parts=0,val=0,has_digit=0;
    while (*s) {
        if (isdigit((unsigned char)*s)) { val=val*10+(*s-'0'); has_digit=1; if(val>255) return 0; }
        else if (*s=='.') { if(!has_digit) return 0; parts++; val=0; has_digit=0; }
        else return 0;
        s++;
    }
    return has_digit&&parts==3;
}
int wolf_is_alpha(const char* s) {
    if (!s||!*s) return 0;
    while (*s) { if(!isalpha((unsigned char)*s)) return 0; s++; }
    return 1;
}
int wolf_is_alpha_num(const char* s) {
    if (!s||!*s) return 0;
    while (*s) { if(!isalnum((unsigned char)*s)) return 0; s++; }
    return 1;
}

/* ========== Phase 3 Stdlib — File System ========== */

int wolf_file_exists(const char* path) {
    path = wolf_value_unwrap_string((void*)path);
    if (!path) return 0;
#ifdef _WIN32
    WCHAR* wide = wolf_utf8_to_utf16(path);
    struct _stat64 info;
    return wide && _wstat64(wide, &info) == 0 && (info.st_mode & _S_IFREG) != 0;
#else
    struct stat info;
    return stat(path, &info) == 0 && S_ISREG(info.st_mode);
#endif
}
const char* wolf_file_read(const char* path) {
    if (!path) return wolf_req_strdup("");
    FILE* f=fopen(path,"rb"); if(!f) return wolf_req_strdup("");
    fseek(f,0,SEEK_END); long size=ftell(f); fseek(f,0,SEEK_SET);
    char* buf=(char*)wolf_req_alloc(size+1);
    fread(buf,1,size,f); buf[size]='\0'; fclose(f);
    return buf;
}
int wolf_file_write(const char* path, const char* data) {
    if (!path||!data) return 0;
    FILE* f=fopen(path,"wb"); if(!f) return 0;
    fwrite(data,1,strlen(data),f); fclose(f); return 1;
}
/* Write a validated, even-length hexadecimal byte string as a binary file.
 * Used by Wolf's direct machine-code emitter; decoding/output is runtime I/O,
 * while instruction selection and ELF layout remain implemented in Wolf. */
int wolf_file_write_hex(const char* path, const char* hex_data) {
    if (!path || !hex_data) return 0;
    size_t n = strlen(hex_data);
    if ((n & 1u) != 0) return 0;
    size_t temp_capacity = strlen(path) + 64;
    char* temp_path = (char*)malloc(temp_capacity);
    if (!temp_path) return 0;
#ifdef _WIN32
    unsigned long process_id = (unsigned long)_getpid();
#else
    unsigned long process_id = (unsigned long)getpid();
#endif
    FILE* f = NULL;
    for (unsigned long attempt = 0; attempt < 100 && !f; ++attempt) {
        snprintf(temp_path, temp_capacity, "%s.tmp.%lu.%lu", path, process_id,
                 (unsigned long)time(NULL) + attempt);
        f = fopen(temp_path, "wbx");
        if (!f && errno != EEXIST) { free(temp_path); return 0; }
    }
    if (!f) { free(temp_path); return 0; }
    for (size_t i = 0; i < n; i += 2) {
        unsigned char byte = 0;
        for (size_t j = 0; j < 2; ++j) {
            unsigned char c = (unsigned char)hex_data[i + j];
            unsigned char v;
            if (c >= '0' && c <= '9') v = (unsigned char)(c - '0');
            else if (c >= 'a' && c <= 'f') v = (unsigned char)(c - 'a' + 10);
            else if (c >= 'A' && c <= 'F') v = (unsigned char)(c - 'A' + 10);
            else { fclose(f); remove(temp_path); free(temp_path); return 0; }
            byte = (unsigned char)((byte << 4) | v);
        }
        if (fputc(byte, f) == EOF) { fclose(f); remove(temp_path); free(temp_path); return 0; }
    }
    if (fclose(f) != 0) { remove(temp_path); free(temp_path); return 0; }
#if !defined(_WIN32)
    if (chmod(temp_path, 0755) != 0) { remove(temp_path); free(temp_path); return 0; }
    int publish_ok = rename(temp_path, path) == 0;
#else
    int publish_ok = MoveFileExA(temp_path, path,
        MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH) != 0;
#endif
    if (!publish_ok) remove(temp_path);
    free(temp_path);
    return publish_ok;
}

/* wolf_file_save — decodes a base64 data blob and writes raw binary to path.
 * Usage: $ok = wolf_file_save("/uploads/avatar.jpg", $meta["data"])
 * This is the Wolf_File::Save companion to wolf_http_req_file(). */
int wolf_file_save(const char* path, const char* b64_data) {
    if (!path || !b64_data || !*b64_data) return 0;
    if (strchr(path, '\0') != path + strlen(path)) return 0;
    if (strcmp(path, wolf_file_basename(path)) != 0) return 0;
    /* Base64 decode */
    size_t b64_len = strlen(b64_data);
    size_t out_max = (b64_len * 3) / 4 + 4;
    unsigned char* out = (unsigned char*)wolf_req_alloc(out_max);
    size_t out_len = 0;
    static const char b64_inv[256] = {
        ['+'] = 62, ['/'] = 63,
        ['0']=52,['1']=53,['2']=54,['3']=55,['4']=56,
        ['5']=57,['6']=58,['7']=59,['8']=60,['9']=61,
        ['A']=0,['B']=1,['C']=2,['D']=3,['E']=4,['F']=5,['G']=6,
        ['H']=7,['I']=8,['J']=9,['K']=10,['L']=11,['M']=12,
        ['N']=13,['O']=14,['P']=15,['Q']=16,['R']=17,['S']=18,
        ['T']=19,['U']=20,['V']=21,['W']=22,['X']=23,['Y']=24,['Z']=25,
        ['a']=26,['b']=27,['c']=28,['d']=29,['e']=30,['f']=31,['g']=32,
        ['h']=33,['i']=34,['j']=35,['k']=36,['l']=37,['m']=38,
        ['n']=39,['o']=40,['p']=41,['q']=42,['r']=43,['s']=44,
        ['t']=45,['u']=46,['v']=47,['w']=48,['x']=49,['y']=50,['z']=51,
    };
    for (size_t i = 0; i + 3 < b64_len; i += 4) {
        uint32_t n =  ((uint32_t)(unsigned char)b64_inv[(unsigned char)b64_data[i]])   << 18
                    | ((uint32_t)(unsigned char)b64_inv[(unsigned char)b64_data[i+1]]) << 12
                    | ((uint32_t)(unsigned char)b64_inv[(unsigned char)b64_data[i+2]]) << 6
                    |  (uint32_t)(unsigned char)b64_inv[(unsigned char)b64_data[i+3]];
        out[out_len++] = (n >> 16) & 0xFF;
        if (b64_data[i+2] != '=') out[out_len++] = (n >> 8) & 0xFF;
        if (b64_data[i+3] != '=') out[out_len++] =  n       & 0xFF;
    }
    /* Write raw bytes */
    FILE* f = fopen(path, "wb");
    if (!f) return 0;
    size_t written = fwrite(out, 1, out_len, f);
    fclose(f);
    return (int)(written == out_len);
}
int wolf_file_append(const char* path, const char* data) {
    if (!path||!data) return 0;
    FILE* f=fopen(path,"ab"); if(!f) return 0;
    fwrite(data,1,strlen(data),f); fclose(f); return 1;
}
int wolf_file_delete(const char* path) { return path&&remove(path)==0; }
void* wolf_file_replace(const char* source, const char* destination) {
    if (!source || !destination) return wolf_val_int(0);
#ifdef _WIN32
    WCHAR* wSource = wolf_utf8_to_utf16(source);
    WCHAR* wDestination = wolf_utf8_to_utf16(destination);
    return wolf_val_int((wSource && wDestination && MoveFileExW(wSource, wDestination,
        MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)) ? 1 : 0);
#else
    return wolf_val_int(rename(source, destination) == 0);
#endif
}
void* wolf_dir_remove_empty(const char* path) {
    if (!path) return wolf_val_int(0);
#ifdef _WIN32
    WCHAR* wide = wolf_utf8_to_utf16(path);
    return wolf_val_int(wide && _wrmdir(wide) == 0);
#else
    return wolf_val_int(rmdir(path) == 0);
#endif
}
const char* wolf_build_temp_dir(const char* parent) {
    if (!parent || !*parent) parent = ".";
    for (int attempt = 0; attempt < 8; ++attempt) {
        const char* id = wolf_uuid_v4();
        char short_id[9];
        memcpy(short_id, id, 8);
        short_id[8] = '\0';
        size_t need = strlen(parent) + sizeof(short_id) + 8;
        char* candidate = (char*)wolf_req_alloc(need);
        snprintf(candidate, need, "%s%s.w%s", parent,
                 (parent[strlen(parent)-1] == '/' || parent[strlen(parent)-1] == '\\') ? "" : "/", short_id);
#ifdef _WIN32
        WCHAR* wide = wolf_utf8_to_utf16(candidate);
        if (wide && CreateDirectoryW(wide, NULL)) return candidate;
        if (GetLastError() != ERROR_ALREADY_EXISTS) return NULL;
#else
        if (mkdir(candidate, 0700) == 0) return candidate;
        if (errno != EEXIST) return NULL;
#endif
    }
    return NULL;
}
int64_t wolf_file_size(const char* path) {
    if (!path) return -1;
    FILE* f=fopen(path,"rb"); if(!f) return -1;
    fseek(f,0,SEEK_END); long size=ftell(f); fclose(f); return (int64_t)size;
}
const char* wolf_file_extension(const char* path) {
    if (!path) return wolf_req_strdup("");
    const char* dot=strrchr(path,'.'); if(!dot||dot==path) return wolf_req_strdup("");
    return wolf_req_strdup(dot+1);
}
const char* wolf_file_basename(const char* path) {
    path = wolf_value_unwrap_string((void*)path);
    if (!path) return wolf_req_strdup("");
    const char* slash = strrchr(path, '/');
    const char* bslash = strrchr(path, '\\');
    const char* last = (slash > bslash) ? slash : bslash;
    if (!last) return wolf_req_strdup(path);
    return wolf_req_strdup(last + 1);
}
const char* wolf_file_dirname(const char* path) {
    if (!path) return wolf_req_strdup("");
    const char* slash=strrchr(path,'/'); if(!slash) return wolf_req_strdup(".");
    size_t len=slash-path; char* r=(char*)wolf_req_alloc(len+1); memcpy(r,path,len); r[len]='\0';
    return r;
}
int wolf_dir_exists(const char* path) {
    if (!path) return 0;
#ifdef WOLF_FREESTANDING
    return 0;
#else
    struct stat st; return (stat(path,&st)==0&&S_ISDIR(st.st_mode));
#endif
}

/* Return whether a path is rooted on the current host. This validates path
 * syntax only; it does not require the destination to exist. */
int wolf_path_is_absolute(const char* path) {
    if (!path || !*path) return 0;
#ifdef _WIN32
    if (isalpha((unsigned char)path[0]) && path[1] == '\\' &&
        (path[2] == '\\' || path[2] == '/')) return 1;
    return (path[0] == '\\' || path[0] == '/') &&
           (path[1] == '\\' || path[1] == '/');
#else
    return path[0] == '/';
#endif
}

/* Resolve an existing path to one stable, absolute spelling for comparisons.
 * This keeps project discovery from compiling the entry source twice when the
 * CLI spells it relatively and the directory walk finds it absolutely. */
const char* wolf_path_canonicalize(const char* path) {
    if (!path || !*path) return NULL;

    char* resolved = NULL;
#ifdef _WIN32
    DWORD required = GetFullPathNameA(path, 0, NULL, NULL);
    if (required == 0) return NULL;
    size_t capacity = (size_t)required + 1;
    char* buffer = (char*)malloc(capacity);
    if (!buffer) return NULL;
    DWORD written = GetFullPathNameA(path, (DWORD)capacity, buffer, NULL);
    if (written == 0 || (size_t)written >= capacity) {
        free(buffer);
        return NULL;
    }
    resolved = buffer;
#else
    resolved = realpath(path, NULL);
    if (!resolved) return NULL;
#endif

    size_t length = strlen(resolved);
    char* result = (char*)wolf_req_alloc(length + 1);
    if (!result) {
        free(resolved);
        return NULL;
    }
    memcpy(result, resolved, length + 1);
    free(resolved);
    return result;
}

const char* wolf_host_target(void) {
#ifdef _WIN32
    const char* os = "windows";
#elif defined(__APPLE__)
    const char* os = "darwin";
#elif defined(__linux__)
    const char* os = "linux";
#else
    const char* os = "unknown";
#endif
#if defined(_M_X64) || defined(__x86_64__)
    const char* arch = "amd64";
#elif defined(_M_ARM64) || defined(__aarch64__)
    const char* arch = "arm64";
#elif defined(_M_IX86) || defined(__i386__)
    const char* arch = "386";
#elif defined(__arm__) || defined(_M_ARM)
    const char* arch = "arm";
#else
    const char* arch = "unknown";
#endif
    size_t need = strlen(os) + strlen(arch) + 2;
    char* target = (char*)wolf_req_alloc(need);
    if (!target) return "unknown/unknown";
    snprintf(target, need, "%s/%s", os, arch);
    return target;
}

/* ========== STDLIB-07 — File System Extensions ========== */

/* wolf_file_copy(src, dst) → 1 on success, 0 on failure.
 * POSIX: reads src in binary chunks and writes to dst.
 * Does NOT use OS-specific syscopy; fully portable.             */
int wolf_file_copy(const char* src, const char* dst) {
    if (!src || !dst) return 0;
    FILE* in = fopen(src, "rb");
    if (!in) return 0;
    FILE* out = fopen(dst, "wb");
    if (!out) { fclose(in); return 0; }
    char buf[65536];
    size_t n;
    int ok = 1;
    while ((n = fread(buf, 1, sizeof(buf), in)) > 0) {
        if (fwrite(buf, 1, n, out) != n) { ok = 0; break; }
    }
    if (ferror(in) || fflush(out) != 0) ok = 0;
    if (fclose(in) != 0) ok = 0;
    if (fclose(out) != 0) ok = 0;
#ifndef _WIN32
    /* Installing a compiler must preserve its execute bits on Unix. */
    if (ok) {
        struct stat info;
        if (stat(src, &info) != 0 || chmod(dst, info.st_mode & 0777) != 0) ok = 0;
    }
#endif
    if (!ok) remove(dst);
    return ok;
}

/* wolf_file_move(src, dst) → 1 on success, 0 on failure.
 * Uses rename() first (O(1) on same FS), falls back to copy+delete
 * for cross-filesystem moves (when rename returns EXDEV).          */
int wolf_file_move(const char* src, const char* dst) {
    if (!src || !dst) return 0;
    if (rename(src, dst) == 0) return 1;
    if (errno == EXDEV) {
        if (!wolf_file_copy(src, dst)) return 0;
        return (remove(src) == 0) ? 1 : 0;
    }
    return 0;
}

/* wolf_dir_create(path) → 1 on success (including if dir already exists).
 * Creates all intermediate directories (equivalent to mkdir -p).   */
int wolf_dir_create(const char* path) {
    if (!path || !*path) return 0;
#ifdef WOLF_FREESTANDING
    return 0;
#else
    char tmp[4096];
    snprintf(tmp, sizeof(tmp), "%s", path);
    size_t len = strlen(tmp);
    if (tmp[len - 1] == '/' || tmp[len - 1] == '\\') tmp[len - 1] = '\0';
#ifdef _WIN32
    char* first_component = tmp + 1;
    if (isalpha((unsigned char)tmp[0]) && tmp[1] == ':' &&
        (tmp[2] == '/' || tmp[2] == '\\')) first_component = tmp + 3;
    for (char* p = first_component; *p; p++) {
#else
    for (char* p = tmp + 1; *p; p++) {
#endif
        if (*p == '/' || *p == '\\') {
            char sep = *p;
            *p = '\0';
#ifdef _WIN32
            WCHAR* wTmp = wolf_utf8_to_utf16(tmp);
            if (_wmkdir(wTmp) != 0 && errno != EEXIST) return 0;
#else
            if (mkdir(tmp, 0755) != 0 && errno != EEXIST) return 0;
#endif
            *p = sep;
        }
    }
#ifdef _WIN32
    WCHAR* wTmp2 = wolf_utf8_to_utf16(tmp);
    return (_wmkdir(wTmp2) == 0 || errno == EEXIST) ? 1 : 0;
#else
    return (mkdir(tmp, 0755) == 0 || errno == EEXIST) ? 1 : 0;
#endif
#endif
}

/* wolf_path_dir(path) - returns directory of path, arena-allocated. */
const char* wolf_path_dir(const char* path) {
    if (!path) return NULL;
    const char* last_slash = strrchr(path, '/');
#ifdef _WIN32
    const char* last_backslash = strrchr(path, '\\');
    if (last_backslash > last_slash) last_slash = last_backslash;
#endif
    if (!last_slash) return "."; // No slash, it's just a file in current dir
    
    size_t len = last_slash - path;
    if (len == 0) return "/"; // Root directory
    
    char* out = (char*)wolf_req_alloc(len + 1);
    memcpy(out, path, len);
    out[len] = '\0';
    return out;
}

/* wolf_path_join(a, b) — smart slash joining, arena-allocated. */
const char* wolf_path_join(const char* a, const char* b) {
    if (!a) a = "";
    if (!b) b = "";
#ifdef _WIN32
    char sep = '\\';
#else
    char sep = '/';
#endif
    size_t la = strlen(a), lb = strlen(b);
    int needs_slash = (la > 0 && a[la-1] != '/' && a[la-1] != '\\' && (lb == 0 || (b[0] != '/' && b[0] != '\\')));
    char* r = (char*)wolf_req_alloc(la + lb + 2);
    memcpy(r, a, la);
    if (needs_slash) r[la++] = sep;
    memcpy(r + la, b, lb);
    r[la + lb] = '\0';
    return r;
}

/* wolf_scan_dir(path) → JSON array of filenames (excluding . and ..).
 * Returns "[]" on error or empty directory.
 * Uses POSIX opendir/readdir — wraps in #ifndef WOLF_FREESTANDING.  */
#ifndef WOLF_FREESTANDING
#ifndef _WIN32
#include <dirent.h>
#endif
const char* wolf_scan_dir(const char* path) {
    if (!path) return wolf_req_strdup("[]");
    
    /* Build JSON array incrementally in a large arena buffer */
    char* buf = (char*)wolf_req_alloc(65536);
    size_t pos = 0;
    buf[pos++] = '[';
    int first = 1;

#ifdef _WIN32
    WIN32_FIND_DATAW findFileData;
    char searchPath[4096];
    snprintf(searchPath, sizeof(searchPath), "%s\\*", path);
    WCHAR* wSearchPath = wolf_utf8_to_utf16(searchPath);
    HANDLE hFind = FindFirstFileW(wSearchPath, &findFileData);
    if (hFind != INVALID_HANDLE_VALUE) {
        do {
            if (wcscmp(findFileData.cFileName, L".") == 0 || wcscmp(findFileData.cFileName, L"..") == 0)
                continue;
            if (!first) buf[pos++] = ',';
            first = 0;
            buf[pos++] = '"';
            char* utf8Name = wolf_utf16_to_utf8(findFileData.cFileName);
            const char* name = utf8Name;
            while (*name) {
                if (*name == '"' || *name == '\\') buf[pos++] = '\\';
                buf[pos++] = *name++;
                if (pos > 65000) break;
            }
            buf[pos++] = '"';
        } while (FindNextFileW(hFind, &findFileData) != 0);
        FindClose(hFind);
    }
#else
    DIR* dir = opendir(path);
    if (dir) {
        struct dirent* entry;
        while ((entry = readdir(dir)) != NULL) {
            if (strcmp(entry->d_name, ".") == 0 || strcmp(entry->d_name, "..") == 0)
                continue;
            if (!first) buf[pos++] = ',';
            first = 0;
            /* JSON-quote the filename */
            buf[pos++] = '"';
            const char* name = entry->d_name;
            while (*name) {
                if (*name == '"' || *name == '\\') buf[pos++] = '\\';
                buf[pos++] = *name++;
                if (pos > 65000) break; /* safety — truncate on huge dirs */
            }
            buf[pos++] = '"';
        }
        closedir(dir);
    }
#endif
    buf[pos++] = ']';
    buf[pos] = '\0';
    return buf;
}
#else
const char* wolf_scan_dir(const char* path) { (void)path; return wolf_req_strdup("[]"); }
#endif /* WOLF_FREESTANDING */

#ifndef WOLF_FREESTANDING
static int wolf_compare_strings(const void* a, const void* b) {
    const char* str_a = *(const char**)a;
    const char* str_b = *(const char**)b;
    return strcmp(str_a, str_b);
}
#endif

void* wolf_file_list_dir(const char* path) {
    void* arr = wolf_array_create();
    if (!path) return arr;
#ifndef WOLF_FREESTANDING
#ifdef _WIN32
    WIN32_FIND_DATAA findFileData;
    char searchPath[4096];
    snprintf(searchPath, sizeof(searchPath), "%s\\*", path);
    HANDLE hFind = FindFirstFileA(searchPath, &findFileData);
    if (hFind != INVALID_HANDLE_VALUE) {
        do {
            if (strcmp(findFileData.cFileName, ".") == 0 || strcmp(findFileData.cFileName, "..") == 0)
                continue;
            wolf_array_push(arr, wolf_req_strdup(findFileData.cFileName));
        } while (FindNextFileA(hFind, &findFileData) != 0);
        FindClose(hFind);
    }
#else
    DIR* dir = opendir(path);
    if (dir) {
        struct dirent* entry;
        while ((entry = readdir(dir)) != NULL) {
            if (strcmp(entry->d_name, ".") == 0 || strcmp(entry->d_name, "..") == 0)
                continue;
            wolf_array_push(arr, wolf_req_strdup(entry->d_name));
        }
        closedir(dir);
    }
#endif
    // Enforce alphabetical sorting for deterministic cross-platform behavior
    wolf_array_t* warr = (wolf_array_t*)arr;
    if (warr->length > 1) {
        qsort(warr->items, warr->length, sizeof(void*), wolf_compare_strings);
    }
#endif
    return arr;
}

/* ========== Phase 3 Stdlib — Slug & Truncate ========== */

const char* wolf_slug(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s); char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        unsigned char c=(unsigned char)s[i];
        if (isalnum(c)) *w++=(char)tolower(c);
        else if (c==' '||c=='_') { if(w>r&&*(w-1)!='-') *w++='-'; }
    }
    if (w>r&&*(w-1)=='-') w--;
    *w='\0'; return r;
}

const char* wolf_truncate(const char* s, int64_t len, const char* suffix) {
    if (!s) return wolf_req_strdup("");
    if (!suffix) suffix="...";
    size_t sl=strlen(s);
    if ((int64_t)sl<=len) return wolf_req_strdup(s);
    size_t suf_len=strlen(suffix);
    int64_t cut=len-(int64_t)suf_len; if(cut<0) cut=0;
    char* r=(char*)wolf_req_alloc(cut+suf_len+1);
    memcpy(r,s,cut); memcpy(r+cut,suffix,suf_len); r[cut+suf_len]='\0';
    return r;
}

/* ========== Sanitization Functions ========== */

const char* wolf_sanitize_string(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s); char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    int in_tag=0;
    for (size_t i=0;i<len;i++) {
        if(s[i]=='<'){in_tag=1;continue;} if(s[i]=='>'){in_tag=0;continue;}
        if(!in_tag&&s[i]!='\''&&s[i]!='"') *w++=s[i];
    }
    *w='\0'; return r;
}
const char* wolf_sanitize_email(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s); char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        unsigned char c=(unsigned char)s[i];
        if(isalnum(c)||c=='@'||c=='.'||c=='_'||c=='-'||c=='+') *w++=s[i];
    }
    *w='\0'; return r;
}
const char* wolf_sanitize_url(const char* s) {
    if (!s) return wolf_req_strdup("");
    size_t len=strlen(s); char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    for (size_t i=0;i<len;i++) {
        unsigned char c=(unsigned char)s[i];
        if(isalnum(c)||c==':'||c=='/'||c=='.'||c=='-'||c=='_'||c=='~'||c=='?'||c=='#'||
           c=='['||c==']'||c=='@'||c=='!'||c=='$'||c=='&'||c=='\''||c=='('||c==')'||
           c=='*'||c=='+'||c==','||c==';'||c=='='||c=='%') *w++=s[i];
    }
    *w='\0'; return r;
}
const char* wolf_sanitize_int(const char* s) {
    if (!s) return wolf_req_strdup("0");
    size_t len=strlen(s); char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    for (size_t i=0;i<len;i++)
        if(isdigit((unsigned char)s[i])||(i==0&&s[i]=='-')) *w++=s[i];
    *w='\0';
    if(w==r) return wolf_req_strdup("0");
    return r;
}
const char* wolf_sanitize_float(const char* s) {
    if (!s) return wolf_req_strdup("0");
    size_t len=strlen(s); char* r=(char*)wolf_req_alloc(len+1); char* w=r;
    int has_dot=0;
    for (size_t i=0;i<len;i++) {
        if(isdigit((unsigned char)s[i])||(i==0&&s[i]=='-')) *w++=s[i];
        else if(s[i]=='.'&&!has_dot) { *w++=s[i]; has_dot=1; }
    }
    *w='\0';
    if(w==r) return wolf_req_strdup("0");
    return r;
}


/* --- STDLIB-04: Date Object Implementation --- */

static int wolf_parse_iso_datetime(const char* str, struct tm* out, int with_time) {
    int year = 0, month = 0, day = 0;
    int hour = 0, minute = 0, second = 0, consumed = 0;
    int fields;
    if (with_time) {
        fields = sscanf(str, "%4d-%2d-%2dT%2d:%2d:%2d%n",
                        &year, &month, &day, &hour, &minute, &second, &consumed);
        if (fields != 6) return 0;
    } else {
        fields = sscanf(str, "%4d-%2d-%2d%n", &year, &month, &day, &consumed);
        if (fields != 3) return 0;
    }
    if (str[consumed] != '\0' || month < 1 || month > 12 || day < 1 || day > 31 ||
        hour < 0 || hour > 23 || minute < 0 || minute > 59 || second < 0 || second > 60) {
        return 0;
    }
    memset(out, 0, sizeof(*out));
    out->tm_year = year - 1900;
    out->tm_mon = month - 1;
    out->tm_mday = day;
    out->tm_hour = hour;
    out->tm_min = minute;
    out->tm_sec = second;
    out->tm_isdst = -1;
    return 1;
}

int64_t wolf_date_create(const char* str) {
    if (!str || !*str) return 0;
    
    /* Try parsing as a pure timestamp first */
    char* endptr;
    int64_t ts = strtoll(str, &endptr, 10);
    if (*endptr == '\0') return ts;

    /* Try parsing ISO-8601: YYYY-MM-DD */
    struct tm tm;
    if (wolf_parse_iso_datetime(str, &tm, 0)) {
        return (int64_t)mktime(&tm);
    }
    
    /* Try parsing ISO-8601 with time: YYYY-MM-DDTHH:MM:SS */
    if (wolf_parse_iso_datetime(str, &tm, 1)) {
        return (int64_t)mktime(&tm);
    }

    return 0;
}

int64_t wolf_date_add_days(int64_t ts, int64_t days) {
    return ts + (days * 86400);
}

int64_t wolf_date_add_months(int64_t ts, int64_t months) {
    time_t t = (time_t)ts;
    struct tm* tm = localtime(&t);
    if (!tm) return ts;

    int total_months = tm->tm_mon + (int)months;
    tm->tm_year += total_months / 12;
    tm->tm_mon = total_months % 12;
    if (tm->tm_mon < 0) {
        tm->tm_mon += 12;
        tm->tm_year -= 1;
    }

    return (int64_t)mktime(tm);
}

int64_t wolf_date_diff_days(int64_t ts1, int64_t ts2) {
    return (ts2 - ts1) / 86400;
}

int wolf_date_is_past(int64_t ts) {
    return ts < (int64_t)time(NULL);
}

int wolf_date_is_future(int64_t ts) {
    return ts > (int64_t)time(NULL);
}

const char* wolf_date_to_iso(int64_t ts) {
    time_t t = (time_t)ts;
    struct tm* tm = gmtime(&t); /* UTC for ISO strings */
    if (!tm) return "";

    char buf[64];
    strftime(buf, sizeof(buf), "%Y-%m-%dT%H:%M:%SZ", tm);
    return wolf_req_strdup(buf);
}

/* ========== Validation Rules Engine (STDLIB-08) ========== */

typedef struct {
    wolf_map_t* data;      /* input data map */
    wolf_map_t* errors;    /* field → error message */
    wolf_map_t* validated; /* only fields that passed */
} wolf_validator_t;

/* Forward declarations */
static void wolf_validate_field(wolf_validator_t* v, const char* field,
                                const char* value, const char* rules_str,
                                wolf_map_t* data);

static const char* wolf_map_get_str(wolf_map_t* m, const char* key) {
    if (!m || !key) return NULL;
    for (int64_t i = 0; i < m->size; i++) {
        if (strcmp(m->keys[i], key) == 0) {
            void* val = m->values[i];
            if (!val) return NULL;
            /* Handle tagged wolf_value_t */
            if (wolf_is_tagged_value(val)) {
                wolf_value_t* v = (wolf_value_t*)val;
                if (v->type == WOLF_TYPE_STRING) return v->val.s;
                if (v->type == WOLF_TYPE_INT) {
                    char* buf = wolf_req_alloc(32);
                    snprintf(buf, 32, "%lld", (long long)v->val.i);
                    return buf;
                }
                if (v->type == WOLF_TYPE_NULL) return NULL;
                return (const char*)val;
            }
            return (const char*)val;
        }
    }
    return NULL;
}

void* wolf_validate(void* data_ptr, void* rules_ptr) {
    wolf_validator_t* v = (wolf_validator_t*)wolf_req_alloc(sizeof(wolf_validator_t));
    v->data      = (wolf_map_t*)wolf_req_alloc(0); /* just a typed handle */
    v->errors    = (wolf_map_t*)wolf_map_create();
    v->validated = (wolf_map_t*)wolf_map_create();

    wolf_map_t* data  = (wolf_map_t*)data_ptr;
    wolf_map_t* rules = (wolf_map_t*)rules_ptr;
    if (!data || !rules) return v;

    v->data = data;

    for (int64_t i = 0; i < rules->size; i++) {
        const char* field      = rules->keys[i];
        const char* rules_str  = wolf_map_get_str(rules, field);
        const char* value      = wolf_map_get_str(data, field);
        wolf_validate_field(v, field, value ? value : "", rules_str ? rules_str : "", data);
    }

    return v;
}

int wolf_validator_passes(void* v_ptr) {
    if (!v_ptr) return 0;
    wolf_validator_t* v = (wolf_validator_t*)v_ptr;
    return v->errors->size == 0;
}

const char* wolf_validator_errors(void* v_ptr) {
    if (!v_ptr) return "{}";
    wolf_validator_t* v = (wolf_validator_t*)v_ptr;
    return wolf_json_encode(v->errors);
}

void* wolf_validator_validated(void* v_ptr) {
    if (!v_ptr) return wolf_map_create();
    wolf_validator_t* v = (wolf_validator_t*)v_ptr;
    return v->validated;
}

/* Internal: validate a single field against its pipe-separated rules */
static void wolf_validate_field(wolf_validator_t* v, const char* field,
                                const char* value, const char* rules_str,
                                wolf_map_t* data) {
    /* Split rule string by | */
    char* rules_copy = wolf_req_strdup(rules_str);
    int is_nullable  = 0;
    int is_required  = 0;

    /* First pass: check nullable/required to decide blank handling */
    char* tmp = wolf_req_strdup(rules_str);
    char* tok = strtok(tmp, "|");
    while (tok) {
        if (strcmp(tok, "nullable") == 0) is_nullable = 1;
        if (strcmp(tok, "required") == 0) is_required = 1;
        tok = strtok(NULL, "|");
    }

    int empty = (!value || strlen(value) == 0);

    if (empty && is_nullable && !is_required) {
        /* nullable + not required + empty = pass with no validated entry */
        return;
    }

    /* Second pass: run each rule */
    char* tok2 = strtok(rules_copy, "|");
    while (tok2) {
        const char* rule = tok2;

        if (strcmp(rule, "required") == 0) {
            if (empty) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field is required."));
                return;
            }

        } else if (strcmp(rule, "nullable") == 0) {
            /* already handled above */

        } else if (strcmp(rule, "string") == 0) {
            /* any non-null value is a string in Wolf's dynamic world */

        } else if (strcmp(rule, "integer") == 0) {
            if (!wolf_is_numeric(value) || strchr(value, '.') != NULL) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field must be an integer."));
                return;
            }

        } else if (strcmp(rule, "float") == 0 || strcmp(rule, "numeric") == 0) {
            if (!wolf_is_numeric(value)) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field must be a number."));
                return;
            }

        } else if (strcmp(rule, "bool") == 0 || strcmp(rule, "boolean") == 0) {
            if (strcmp(value, "0") != 0 && strcmp(value, "1") != 0 &&
                strcasecmp(value, "true") != 0 && strcasecmp(value, "false") != 0) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field must be a boolean."));
                return;
            }

        } else if (strcmp(rule, "email") == 0) {
            if (!wolf_is_email(value)) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field must be a valid email address."));
                return;
            }

        } else if (strcmp(rule, "url") == 0) {
            if (!wolf_is_url(value)) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field must be a valid URL."));
                return;
            }

        } else if (strcmp(rule, "uuid") == 0) {
            if (!wolf_is_uuid(value)) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field must be a valid UUID."));
                return;
            }

        } else if (strcmp(rule, "alpha") == 0) {
            if (!wolf_is_alpha(value)) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field must only contain letters."));
                return;
            }

        } else if (strcmp(rule, "alpha_num") == 0) {
            if (!wolf_is_alpha_num(value)) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field must only contain letters and numbers."));
                return;
            }

        } else if (strncmp(rule, "min:", 4) == 0) {
            long n = atol(rule + 4);
            if (wolf_is_numeric(value)) {
                if (atof(value) < (double)n) {
                    char* msg = wolf_req_alloc(80);
                    snprintf(msg, 80, "The field must be at least %ld.", n);
                    wolf_map_set(v->errors, field, (void*)msg);
                    return;
                }
            } else {
                if ((long)strlen(value) < n) {
                    char* msg = wolf_req_alloc(80);
                    snprintf(msg, 80, "The field must be at least %ld characters.", n);
                    wolf_map_set(v->errors, field, (void*)msg);
                    return;
                }
            }

        } else if (strncmp(rule, "max:", 4) == 0) {
            long n = atol(rule + 4);
            if (wolf_is_numeric(value)) {
                if (atof(value) > (double)n) {
                    char* msg = wolf_req_alloc(80);
                    snprintf(msg, 80, "The field must not exceed %ld.", n);
                    wolf_map_set(v->errors, field, (void*)msg);
                    return;
                }
            } else {
                if ((long)strlen(value) > n) {
                    char* msg = wolf_req_alloc(80);
                    snprintf(msg, 80, "The field must not exceed %ld characters.", n);
                    wolf_map_set(v->errors, field, (void*)msg);
                    return;
                }
            }

        } else if (strncmp(rule, "between:", 8) == 0) {
            char* range = wolf_req_strdup(rule + 8);
            char* comma = strchr(range, ',');
            if (comma) {
                *comma = '\0';
                double lo = atof(range);
                double hi = atof(comma + 1);
                double fv = atof(value);
                if (fv < lo || fv > hi) {
                    char* msg = wolf_req_alloc(80);
                    snprintf(msg, 80, "The field must be between %.0f and %.0f.", lo, hi);
                    wolf_map_set(v->errors, field, (void*)msg);
                    return;
                }
            }

        } else if (strncmp(rule, "in:", 3) == 0) {
            char* list = wolf_req_strdup(rule + 3);
            int found = 0;
            char* item = strtok(list, ",");
            while (item) {
                if (strcmp(item, value) == 0) { found = 1; break; }
                item = strtok(NULL, ",");
            }
            if (!found) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The selected value is invalid."));
                return;
            }

        } else if (strncmp(rule, "not_in:", 7) == 0) {
            char* list = wolf_req_strdup(rule + 7);
            int found = 0;
            char* item = strtok(list, ",");
            while (item) {
                if (strcmp(item, value) == 0) { found = 1; break; }
                item = strtok(NULL, ",");
            }
            if (found) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The selected value is not allowed."));
                return;
            }

        } else if (strcmp(rule, "confirmed") == 0) {
            size_t conf_key_len = strlen(field) + 14;
            char* conf_key = wolf_req_alloc(conf_key_len);
            snprintf(conf_key, conf_key_len, "%s_confirmation", field);
            const char* conf_val = wolf_map_get_str(data, conf_key);
            if (!conf_val || strcmp(value, conf_val) != 0) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field confirmation does not match."));
                return;
            }

        } else if (strncmp(rule, "regex:", 6) == 0) {
            const char* pattern = rule + 6;
            if (!wolf_preg_match(pattern, value)) {
                wolf_map_set(v->errors, field,
                    (void*)wolf_req_strdup("The field format is invalid."));
                return;
            }
        }
        /* unknown rules are silently skipped for forward compatibility */

        tok2 = strtok(NULL, "|");
    }

    /* All rules passed — add to validated map */
    wolf_map_set(v->validated, field, (void*)wolf_req_strdup(value));
}

/* ========== Query Builder (DB-01) ========== */
#ifndef WOLF_FREESTANDING

/* Fix N1: safe identifier validation to prevent SQL injection in column/table names */
static const char* wolf_qb_safe_column(const char* key) {
    if (!key || key[0] == '\0') return "wolf_invalid_identifier_dropped";
    if (!isalpha((unsigned char)key[0]) && key[0] != '_') return "wolf_invalid_identifier_dropped";
    for (int i = 1; key[i] != '\0'; i++) {
        if (!isalnum((unsigned char)key[i]) && key[i] != '_') return "wolf_invalid_identifier_dropped";
    }
    return key;
}

#define WOLF_QB_MAX_WHERE  32
#define WOLF_QB_MAX_COL    64

#define WOLF_QB_MAX_WITH   8   /* max eager-loaded relations per query */

typedef struct {
    /* relation name as it appears in the result (e.g. "author") */
    char* relation_name;
    /* FK column on the parent table (e.g. "user_id") */
    char* local_key;
    /* related table name (e.g. "users") */
    char* related_table;
    /* PK column on the related table (e.g. "id") */
    char* related_key;
} wolf_qb_relation_t;

typedef struct {
    void*   conn;
    char*   table;
    /* WHERE clauses */
    int     where_count;
    char*   where_col[WOLF_QB_MAX_WHERE];
    char*   where_val[WOLF_QB_MAX_WHERE];
    char*   where_op [WOLF_QB_MAX_WHERE];  /* "=", ">=", "<=", "!=", "LIKE" */
    /* ORDER BY */
    char*   order_col;
    char*   order_dir;   /* "ASC" or "DESC" */
    /* LIMIT / OFFSET */
    int64_t limit_n;
    int64_t offset_n;
    /* DB-02: Eager loading relations */
    int                 with_count;
    wolf_qb_relation_t  with_rels[WOLF_QB_MAX_WITH];
    /* BUG-052: poisoned flag — set when any QB operation detects a NULL conn
     * or NULL-conn escape. All execute functions check this and abort early.
     * Prevents silent empty-string WHERE clauses from reaching the database. */
    int                 poisoned;
} wolf_qb_t;

/* Build SQL FROM + WHERE + ORDER BY + LIMIT */
static char* wolf_qb_build_select(wolf_qb_t* qb) {
    wolf_strbuf_t* sb = wolf_strbuf_new();
    wolf_strbuf_append(sb, "SELECT * FROM ");
    wolf_strbuf_append(sb, qb->table);

    if (qb->where_count > 0) {
        wolf_strbuf_append(sb, " WHERE ");
        for (int i = 0; i < qb->where_count; i++) {
            if (i > 0) wolf_strbuf_append(sb, " AND ");
            wolf_strbuf_append(sb, qb->where_col[i]);
            wolf_strbuf_append(sb, " ");
            wolf_strbuf_append(sb, qb->where_op[i]);
            wolf_strbuf_append(sb, " '");
            wolf_strbuf_append(sb, qb->where_val[i]);
            wolf_strbuf_append(sb, "'");
        }
    }
    if (qb->order_col) {
        wolf_strbuf_append(sb, " ORDER BY ");
        wolf_strbuf_append(sb, qb->order_col);
        wolf_strbuf_append(sb, " ");
        wolf_strbuf_append(sb, qb->order_dir ? qb->order_dir : "ASC");
    }
    if (qb->limit_n > 0) {
        char buf[32];
        snprintf(buf, sizeof(buf), " LIMIT %lld", (long long)qb->limit_n);
        wolf_strbuf_append(sb, buf);
    }
    if (qb->offset_n > 0) {
        char buf[32];
        snprintf(buf, sizeof(buf), " OFFSET %lld", (long long)qb->offset_n);
        wolf_strbuf_append(sb, buf);
    }
    return wolf_strbuf_take(sb);
}

void* wolf_qb_create(void* conn, const char* table) {
    wolf_qb_t* qb = (wolf_qb_t*)wolf_req_alloc(sizeof(wolf_qb_t));
    qb->conn        = conn;
    qb->table       = wolf_req_strdup(wolf_qb_safe_column(table ? table : ""));
    qb->where_count = 0;
    qb->order_col   = NULL;
    qb->order_dir   = NULL;
    qb->limit_n     = 0;
    qb->offset_n    = 0;
    qb->with_count  = 0;
    /* BUG-052: Pre-poison QBs created with NULL conn so any later execute
     * fails fast rather than silently producing malformed SQL. */
    qb->poisoned    = (conn == NULL) ? 1 : 0;
    if (qb->poisoned) {
        if (wolf_current_res_id != -1) {
            wolf_http_res_status(wolf_current_res_id, 500);
            wolf_http_res_write(wolf_current_res_id, "{\"error\":\"db_pool_exhausted\"}");
        }
        wolf_throw("[WOLF-QB] wolf_qb_create: NULL connection — QB poisoned, all operations will abort");
    }
    return qb;
}

void* wolf_qb_with(void* qb_ptr, const char* rel_name, const char* local_key, const char* rel_table, const char* rel_key) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    if (!qb || !rel_name || !local_key || !rel_table || !rel_key) return qb_ptr;
    if (qb->with_count >= WOLF_QB_MAX_WITH) return qb_ptr;
    int i = qb->with_count++;
    qb->with_rels[i].relation_name = wolf_req_strdup(rel_name);
    qb->with_rels[i].local_key     = wolf_req_strdup(wolf_qb_safe_column(local_key));
    qb->with_rels[i].related_table = wolf_req_strdup(wolf_qb_safe_column(rel_table));
    qb->with_rels[i].related_key   = wolf_req_strdup(wolf_qb_safe_column(rel_key));
    return qb_ptr;
}

void* wolf_qb_where(void* qb_ptr, const char* col, const char* val, const char* op) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    if (!qb || !col) return qb_ptr;
    /* BUG-052: abort early — do not accumulate WHERE clauses on a poisoned QB.
     * This prevents silent empty-string values from building up and eventually
     * being interpolated into a live SQL query. */
    if (qb->poisoned) {
        return qb_ptr;
    }
    if (qb->where_count >= WOLF_QB_MAX_WHERE) return qb_ptr;
    int i = qb->where_count++;
    qb->where_col[i] = wolf_req_strdup(wolf_qb_safe_column(col));
    /* Escape at ingestion time — where_val[] always stores safe, escaped strings.
     * wolf_qb_build_select, wolf_qb_update, wolf_qb_delete, and wolf_qb_paginate
     * all read from this array and interpolate it directly; they do not need to
     * know about the connection or escaping logic. Invariant: where_val[] is clean. */
    qb->where_val[i] = wolf_db_escape(qb->conn, val ? val : "");
    /* BUG-052: Propagate poisoned state if wolf_db_escape detected a NULL conn
     * at escape time (wolf_throw() will have been called — check error flag). */
    if (wolf_has_error()) {
        qb->poisoned = 1;
        fprintf(stderr, "[WOLF-QB] wolf_qb_where: wolf_db_escape set error — QB poisoned\n");
        return qb_ptr;
    }
    qb->where_op [i] = wolf_req_strdup((op && strlen(op) > 0) ? op : "=");
    return qb_ptr;
}

void* wolf_qb_order_by(void* qb_ptr, const char* col, const char* dir) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    if (!qb || !col) return qb_ptr;
    qb->order_col = wolf_req_strdup(wolf_qb_safe_column(col));
    qb->order_dir = wolf_req_strdup((dir && strlen(dir) > 0) ? dir : "ASC");
    return qb_ptr;
}

void* wolf_qb_limit(void* qb_ptr, int64_t n) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    if (!qb) return qb_ptr;
    qb->limit_n = n;
    return qb_ptr;
}

void* wolf_qb_offset(void* qb_ptr, int64_t n) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    if (!qb) return qb_ptr;
    qb->offset_n = n;
    return qb_ptr;
}

void* wolf_qb_get(void* qb_ptr) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    /* BUG-052: abort on poisoned QB or NULL conn */
    if (!qb || !qb->conn || qb->poisoned || wolf_qb_last_error) {
        if (wolf_current_res_id != -1) {
            wolf_http_res_status(wolf_current_res_id, 500);
            wolf_http_res_write(wolf_current_res_id, "{\"error\":\"db_pool_exhausted\"}");
        }
        wolf_qb_last_error = NULL;
        return wolf_array_create();
    }

    /* 1. Fetch parent rows */
    char* sql = wolf_qb_build_select(qb);
    void* stmt = wolf_db_prepare(qb->conn, sql);
    wolf_db_execute(stmt);
    void* results_ptr = wolf_db_fetch_all(stmt);
    
    if (qb->with_count == 0 || !results_ptr) return results_ptr;
    wolf_array_t* parents = (wolf_array_t*)results_ptr;
    if (parents->length == 0) return results_ptr;

    /* 2. Process eager eager relations */
    for (int i = 0; i < qb->with_count; i++) {
        wolf_qb_relation_t* rel = &qb->with_rels[i];
        
        /* 2a. Gather unique FKs from parent rows (O(N)) */
        wolf_map_t* unique_keys = (wolf_map_t*)wolf_map_create();
        for (int64_t j = 0; j < parents->length; j++) {
            wolf_map_t* row = (wolf_map_t*)parents->items[j];
            const char* val = wolf_map_get_str(row, rel->local_key);
            if (val && *val) wolf_map_set(unique_keys, val, (void*)"1");
        }
        if (unique_keys->size == 0) continue;

        /* 2b. Build batched SELECT ... IN query */
        wolf_strbuf_t* sb = wolf_strbuf_new();
        wolf_strbuf_append(sb, "SELECT * FROM ");
        wolf_strbuf_append(sb, rel->related_table);
        wolf_strbuf_append(sb, " WHERE ");
        wolf_strbuf_append(sb, rel->related_key);
        wolf_strbuf_append(sb, " IN (");
        
        for (int64_t k = 0; k < unique_keys->size; k++) {
            if (k > 0) wolf_strbuf_append(sb, ", ");
            wolf_strbuf_append(sb, "'");
            wolf_strbuf_append(sb, unique_keys->keys[k]);
            wolf_strbuf_append(sb, "'");
        }
        wolf_strbuf_append(sb, ")");

        /* 2c. Fetch child rows in one query */
        char* child_sql = wolf_strbuf_take(sb);
        void* child_stmt = wolf_db_prepare(qb->conn, child_sql);
        wolf_db_execute(child_stmt);
        void* children_ptr = wolf_db_fetch_all(child_stmt);
        if (!children_ptr) continue;
        wolf_array_t* children = (wolf_array_t*)children_ptr;

        /* 2d. Zip related children back onto the parent row maps */
        for (int64_t j = 0; j < parents->length; j++) {
            wolf_map_t* row = (wolf_map_t*)parents->items[j];
            const char* p_val = wolf_map_get_str(row, rel->local_key);
            void* group = wolf_array_create();
            
            if (p_val && *p_val) {
                for (int64_t c = 0; c < children->length; c++) {
                    wolf_map_t* c_row = (wolf_map_t*)children->items[c];
                    const char* c_val = wolf_map_get_str(c_row, rel->related_key);
                    if (c_val && strcmp(p_val, c_val) == 0) {
                        wolf_array_push(group, (void*)c_row);
                    }
                }
            }
            wolf_map_set(row, rel->relation_name, group);
        }
    }
    return results_ptr;
}

void* wolf_qb_first(void* qb_ptr) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    /* BUG-052: abort on poisoned QB */
    if (!qb || !qb->conn || qb->poisoned || wolf_qb_last_error) {
        fprintf(stderr, "[WOLF-QB] wolf_qb_first: aborted — QB poisoned or no connection\n");
        if (wolf_current_res_id != -1) {
            wolf_http_res_status(wolf_current_res_id, 500);
            wolf_http_res_write(wolf_current_res_id, "{\"error\":\"db_pool_exhausted\"}");
        }
        wolf_qb_last_error = NULL;
        return NULL;
    }
    qb->limit_n = 1;
    void* results_ptr = wolf_qb_get(qb_ptr);
    if (!results_ptr) return NULL;
    wolf_array_t* parents = (wolf_array_t*)results_ptr;
    if (parents->length == 0) return NULL;
    return parents->items[0];
}

int64_t wolf_qb_insert(void* qb_ptr, void* data_ptr) {
    wolf_qb_t* qb   = (wolf_qb_t*)qb_ptr;
    wolf_map_t* data = (wolf_map_t*)data_ptr;
    /* BUG-052: abort on poisoned QB */
    if (!qb || !qb->conn || qb->poisoned || wolf_qb_last_error || !data || data->size == 0) {
        if (qb && qb->poisoned)
            fprintf(stderr, "[WOLF-QB] wolf_qb_insert: aborted — QB poisoned (NULL conn)\n");
        if (wolf_current_res_id != -1) {
            wolf_http_res_status(wolf_current_res_id, 500);
            wolf_http_res_write(wolf_current_res_id, "{\"error\":\"db_pool_exhausted\"}");
        }
        wolf_qb_last_error = NULL;
        return 0;
    }

    wolf_strbuf_t* sb = wolf_strbuf_new();
    wolf_strbuf_append(sb, "INSERT INTO ");
    wolf_strbuf_append(sb, qb->table);
    wolf_strbuf_append(sb, " (");

    for (int64_t i = 0; i < data->size; i++) {
        if (i > 0) wolf_strbuf_append(sb, ", ");
        wolf_strbuf_append(sb, wolf_qb_safe_column(data->keys[i]));
    }
    wolf_strbuf_append(sb, ") VALUES (");
    for (int64_t i = 0; i < data->size; i++) {
        if (i > 0) wolf_strbuf_append(sb, ", ");
        wolf_strbuf_append(sb, "'");
        const char* val = wolf_map_get_str(data, data->keys[i]);
        /* INSERT/UPDATE values are escaped here at construction time, not at ingestion,
         * because they enter via an arbitrary map rather than a single controlled entry point.
         * BUG-054: check wolf_has_error() after each escape — if conn was invalidated between
         * QB creation and execute, wolf_db_escape() will wolf_throw() and we must abort. */
        wolf_strbuf_append(sb, wolf_db_escape(qb->conn, val ? val : ""));
        if (wolf_has_error()) {
            fprintf(stderr, "[WOLF-QB] wolf_qb_insert: escape error on column '%s' — aborting INSERT\n",
                    data->keys[i] ? data->keys[i] : "?");
            return 0;
        }
        wolf_strbuf_append(sb, "'");
    }
    wolf_strbuf_append(sb, ")");

    char* sql = wolf_strbuf_take(sb);
    void* stmt = wolf_db_prepare(qb->conn, sql);
    wolf_db_execute(stmt);
    return wolf_db_last_insert_id(qb->conn);
}

int64_t wolf_qb_update(void* qb_ptr, void* data_ptr) {
    wolf_qb_t* qb   = (wolf_qb_t*)qb_ptr;
    wolf_map_t* data = (wolf_map_t*)data_ptr;
    /* BUG-052: abort on poisoned QB */
    if (!qb || !qb->conn || qb->poisoned || wolf_qb_last_error || !data || data->size == 0) {
        if (qb && qb->poisoned)
            fprintf(stderr, "[WOLF-QB] wolf_qb_update: aborted — QB poisoned (NULL conn)\n");
        if (wolf_current_res_id != -1) {
            wolf_http_res_status(wolf_current_res_id, 500);
            wolf_http_res_write(wolf_current_res_id, "{\"error\":\"db_pool_exhausted\"}");
        }
        wolf_qb_last_error = NULL;
        return 0;
    }

    wolf_strbuf_t* sb = wolf_strbuf_new();
    wolf_strbuf_append(sb, "UPDATE ");
    wolf_strbuf_append(sb, qb->table);
    wolf_strbuf_append(sb, " SET ");
    for (int64_t i = 0; i < data->size; i++) {
        if (i > 0) wolf_strbuf_append(sb, ", ");
        wolf_strbuf_append(sb, wolf_qb_safe_column(data->keys[i]));
        wolf_strbuf_append(sb, " = '");
        const char* val = wolf_map_get_str(data, data->keys[i]);
        /* INSERT/UPDATE values are escaped here at construction time, not at ingestion,
         * because they enter via an arbitrary map rather than a single controlled entry point.
         * BUG-054: check wolf_has_error() after each escape. */
        wolf_strbuf_append(sb, wolf_db_escape(qb->conn, val ? val : ""));
        if (wolf_has_error()) {
            fprintf(stderr, "[WOLF-QB] wolf_qb_update: escape error on column '%s' — aborting UPDATE\n",
                    data->keys[i] ? data->keys[i] : "?");
            return 0;
        }
        wolf_strbuf_append(sb, "'");
    }
    if (qb->where_count > 0) {
        wolf_strbuf_append(sb, " WHERE ");
        for (int i = 0; i < qb->where_count; i++) {
            if (i > 0) wolf_strbuf_append(sb, " AND ");
            wolf_strbuf_append(sb, qb->where_col[i]);
            wolf_strbuf_append(sb, " = '");
            wolf_strbuf_append(sb, qb->where_val[i]);
            wolf_strbuf_append(sb, "'");
        }
    }

    char* sql = wolf_strbuf_take(sb);
    void* stmt = wolf_db_prepare(qb->conn, sql);
    wolf_db_execute(stmt);
    return wolf_db_row_count(stmt);
}

int64_t wolf_qb_delete(void* qb_ptr) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    /* BUG-052: abort on poisoned QB — a NULL-conn delete must never reach the DB */
    if (!qb || !qb->conn || qb->poisoned || wolf_qb_last_error) {
        if (qb && qb->poisoned)
            fprintf(stderr, "[WOLF-QB] wolf_qb_delete: aborted — QB poisoned (NULL conn)\n");
        if (wolf_current_res_id != -1) {
            wolf_http_res_status(wolf_current_res_id, 500);
            wolf_http_res_write(wolf_current_res_id, "{\"error\":\"db_pool_exhausted\"}");
        }
        wolf_qb_last_error = NULL;
        return 0;
    }

    wolf_strbuf_t* sb = wolf_strbuf_new();
    wolf_strbuf_append(sb, "DELETE FROM ");
    wolf_strbuf_append(sb, qb->table);
    if (qb->where_count > 0) {
        wolf_strbuf_append(sb, " WHERE ");
        for (int i = 0; i < qb->where_count; i++) {
            if (i > 0) wolf_strbuf_append(sb, " AND ");
            wolf_strbuf_append(sb, qb->where_col[i]);
            wolf_strbuf_append(sb, " = '");
            wolf_strbuf_append(sb, qb->where_val[i]);
            wolf_strbuf_append(sb, "'");
        }
    }

    char* sql = wolf_strbuf_take(sb);
    void* stmt = wolf_db_prepare(qb->conn, sql);
    wolf_db_execute(stmt);
    return wolf_db_row_count(stmt);
}

void* wolf_qb_paginate(void* qb_ptr, int64_t page, int64_t per_page) {
    wolf_qb_t* qb = (wolf_qb_t*)qb_ptr;
    /* BUG-052: abort on poisoned QB */
    if (!qb || !qb->conn || qb->poisoned) {
        if (qb && qb->poisoned)
            fprintf(stderr, "[WOLF-QB] wolf_qb_paginate: aborted — QB poisoned (NULL conn)\n");
        return wolf_map_create();
    }
    if (page < 1) page = 1;
    if (per_page < 1) per_page = 10;

    /* COUNT query */
    wolf_strbuf_t* csb = wolf_strbuf_new();
    wolf_strbuf_append(csb, "SELECT COUNT(*) AS cnt FROM ");
    wolf_strbuf_append(csb, qb->table);
    if (qb->where_count > 0) {
        wolf_strbuf_append(csb, " WHERE ");
        for (int i = 0; i < qb->where_count; i++) {
            if (i > 0) wolf_strbuf_append(csb, " AND ");
            wolf_strbuf_append(csb, qb->where_col[i]);
            wolf_strbuf_append(csb, " = '");
            wolf_strbuf_append(csb, qb->where_val[i]);
            wolf_strbuf_append(csb, "'");
        }
    }
    char* count_sql = wolf_strbuf_take(csb);
    void* cstmt = wolf_db_prepare(qb->conn, count_sql);
    wolf_db_execute(cstmt);
    void* count_row = wolf_db_fetch_one(cstmt);
    int64_t total = 0;
    if (count_row) {
        const char* cnt_str = wolf_map_get_str((wolf_map_t*)count_row, "cnt");
        if (!cnt_str) cnt_str = wolf_map_get_str((wolf_map_t*)count_row, "count(*)");
        if (!cnt_str) cnt_str = wolf_map_get_str((wolf_map_t*)count_row, "COUNT(*)");
        if (cnt_str) total = atoll(cnt_str);
    }

	int64_t last_page = (total + per_page - 1) / per_page;
	if (last_page < 1) last_page = 1;

	/* Data query */
	qb->limit_n  = per_page;
	qb->offset_n = (page - 1) * per_page;
	void* data = wolf_qb_get(qb_ptr);

	/* Build result map */
	void* result = wolf_map_create();
	wolf_map_set(result, "data", data);
	wolf_map_set_int(result, "total",    total);
	wolf_map_set_int(result, "page",     page);
	wolf_map_set_int(result, "per_page", per_page);
	wolf_map_set_int(result, "last_page", last_page);
	return result;
}

#endif /* WOLF_FREESTANDING */
/* ================================================================ *
 * Telemetry & Observability (Phase 7)
 * ================================================================ */
#include <stdatomic.h>

/* BSS allocation - satisfies Sentinel */
wolf_metric_t wolf_metrics_registry[WOLF_MAX_METRICS]; /* Zero-initialized lock-free hash map */

static unsigned int wolf_hash_str(const char* str) {
	unsigned int hash = 5381;
	int c;
	while ((c = *str++)) hash = ((hash << 5) + hash) + c;
	return hash;
}

void wolf_metrics_increment(const char* metric_name) {
	if (!metric_name) return;
	unsigned int h = wolf_hash_str(metric_name);
	
	for (int probe = 0; probe < WOLF_MAX_METRICS; probe++) {
		int idx = (h + probe) % WOLF_MAX_METRICS;
		const char* expected = NULL;
		const char* current = atomic_load(&wolf_metrics_registry[idx].key_ptr);
		
		if (current == metric_name || (current && strncmp(current, metric_name, 63) == 0)) {
			atomic_fetch_add(&wolf_metrics_registry[idx].count, 1);
			return;
		}
		
		if (!current) {
			if (atomic_compare_exchange_strong(&wolf_metrics_registry[idx].key_ptr, &expected, metric_name)) {
				strncpy(wolf_metrics_registry[idx].name, metric_name, 63);
				wolf_metrics_registry[idx].name[63] = '\0';
				atomic_fetch_add(&wolf_metrics_registry[idx].count, 1);
				return;
			}
			/* Another thread beat us; re-check */
			current = atomic_load(&wolf_metrics_registry[idx].key_ptr);
			if (current == metric_name || (current && strncmp(current, metric_name, 63) == 0)) {
				atomic_fetch_add(&wolf_metrics_registry[idx].count, 1);
				return;
			}
		}
	}
}

void wolf_metrics_gauge(const char* metric_name, double value) {
	/* Simplified for now */
	wolf_metrics_increment(metric_name);
}

void wolf_metrics_histogram(const char* metric_name, double value) {
	wolf_metrics_increment(metric_name);
}

void wolf_trace_start(const char* span_name) {
	wolf_metrics_increment(span_name);
}

void wolf_trace_end(const char* span_name) {
}

/* ================================================================ *
 * Concurrency: Let It Crash (Phase 4)
 * ================================================================ */
#ifndef WOLF_FREESTANDING

#define WOLF_MAX_SUPERVISORS 128
typedef struct {
	void (*handler)(void);
	const char* strategy;
	int64_t max_retries;
	void* arena;
} supervise_ctx_t;

static supervise_ctx_t wolf_supervisors[WOLF_MAX_SUPERVISORS];
static _Atomic int wolf_supervisors_lock = 0;

static void* supervise_thread_func(void* arg) {
	supervise_ctx_t* ctx = (supervise_ctx_t*)arg;
	int64_t retries = 0;
	while (retries < ctx->max_retries) {
		ctx->handler();
		retries++;
		
		if (ctx->strategy && strcmp(ctx->strategy, "exponential") == 0) {
			wolf_system_sleep(1 << retries); // simple exponential backoff
		} else {
			wolf_system_sleep(1);
		}
	}
	void* arena = ctx->arena;
	while (atomic_exchange(&wolf_supervisors_lock, 1)) {} // spin
	ctx->handler = NULL;
	atomic_store(&wolf_supervisors_lock, 0);
	
	wolf_req_arena_unref_task(arena);
	return NULL;
}

static __thread int wolf_yield_counter = 0;
void wolf_thread_yield(void) {
	if (++wolf_yield_counter >= 1024) {
		wolf_yield_counter = 0;
		sched_yield();
	}
}

void wolf_spawn_supervised_thread(void* handler, const char* strategy, int64_t max_retries) {
	if (!handler) return;
	
	wolf_req_arena_ref();
	void* arena = wolf_req_arena_get_current();
	
	supervise_ctx_t* ctx = NULL;
	while (atomic_exchange(&wolf_supervisors_lock, 1)) {} // spin
	for (int i = 0; i < WOLF_MAX_SUPERVISORS; i++) {
		if (wolf_supervisors[i].handler == NULL) {
			ctx = &wolf_supervisors[i];
			ctx->handler = (void (*)(void))handler;
			ctx->strategy = strategy;
			ctx->max_retries = max_retries;
			ctx->arena = arena;
			break;
		}
	}
	atomic_store(&wolf_supervisors_lock, 0);
	if (!ctx) return;
	
	pthread_t tid;
	pthread_attr_t attr;
	pthread_attr_init(&attr);
	pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
	pthread_create(&tid, &attr, supervise_thread_func, ctx);
	pthread_attr_destroy(&attr);
}

#else

void wolf_spawn_supervised_thread(void* handler, const char* strategy, int64_t max_retries) {
	/* No-op in freestanding bare-metal environments (no pthread) */
}

void wolf_thread_yield(void) {
	/* No-op */
}

#endif

/* ================================================================ *
 * Closures & First-Class Functions                                 *
 * ================================================================ */

wolf_closure_t* wolf_closure_create(void* fn, int64_t env_count) {
    wolf_closure_t* c = (wolf_closure_t*)wolf_req_alloc(sizeof(wolf_closure_t));
    /* Fix #10: stamp magic cookie for platform-independent validity check */
    c->magic     = WOLF_CLOSURE_MAGIC;
    c->fn        = fn;
    c->env_count = env_count;
    if (env_count > 0) {
        c->env = (void**)wolf_req_alloc(sizeof(void*) * env_count);
    } else {
        c->env = NULL;
    }
    return c;
}

void wolf_closure_set_env(wolf_closure_t* c, int64_t index, void* ptr) {
    if (c && c->env && index >= 0 && index < c->env_count) {
        c->env[index] = ptr;
    }
}

void* wolf_closure_get_env(wolf_closure_t* c, int64_t index) {
    if (c && c->env && index >= 0 && index < c->env_count) {
        return c->env[index];
    }
    return NULL;
}

void* wolf_closure_get_fn(wolf_closure_t* c) {
    return c ? c->fn : NULL;
}

/* ================================================================ *
 * Pub/Sub (LANG-05)                                                *
 * ================================================================ */

typedef struct wolf_sub {
    const char* topic;
    wolf_closure_t* closure;
    struct wolf_sub* next;
} wolf_sub_t;

static __thread wolf_sub_t* wolf_tl_subscriptions = NULL;

void wolf_subscribe(const char* topic, wolf_closure_t* closure) {
    if (!topic || !closure) return;
    wolf_sub_t* sub = (wolf_sub_t*)wolf_req_alloc(sizeof(wolf_sub_t));
    sub->topic = wolf_req_strdup(topic);
    sub->closure = closure;
    sub->next = wolf_tl_subscriptions;
    wolf_tl_subscriptions = sub;
}

void wolf_publish(const char* topic, void* data) {
    if (!topic) return;
    wolf_sub_t* current = wolf_tl_subscriptions;
    while (current) {
        if (strcmp(current->topic, topic) == 0) {
            void* (*fn)(wolf_closure_t*, void*) = (void* (*)(wolf_closure_t*, void*))wolf_closure_get_fn(current->closure);
            if (fn) {
                fn(current->closure, data);
            }
        }
        current = current->next;
    }
}

/* ================================================================ *
 * Host Shell (HMR & Developer Server)                              *
 * ================================================================ */
#ifdef WOLF_HOST_SHELL
#include <dlfcn.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>

static void* current_app_lib = NULL;
static int (*wolf_app_main)(int, char**) = NULL;

static void reload_app_library(int signo) {
    (void)signo;
    if (current_app_lib) {
        fprintf(stderr, "[WOLF-HOST] HMR: Unloading previous app.so\n");
        dlclose(current_app_lib);
    }
    
    const char* so_path = getenv("WOLF_APP_SO_PATH");
    if (!so_path) so_path = "./app.so";
    
    fprintf(stderr, "[WOLF-HOST] HMR: Loading %s\n", so_path);
    current_app_lib = dlopen(so_path, RTLD_NOW | RTLD_GLOBAL);
    if (!current_app_lib) {
        fprintf(stderr, "[WOLF-HOST] HMR Error: %s\n", dlerror());
        return;
    }
    
    wolf_app_main = (int (*)(int, char**))dlsym(current_app_lib, "wolf_app_main");
    if (!wolf_app_main) {
        fprintf(stderr, "[WOLF-HOST] HMR Error: could not find wolf_app_main in app.so\n");
        return;
    }
    
    fprintf(stderr, "[WOLF-HOST] HMR: Successfully loaded app.so\n");
    /* In script mode, we just re-run it on reload */
    /* In API mode, the host shell runs the engine, and the handlers are in app.so */
#if !defined(WOLF_BUILD_TARGET_API)
    wolf_app_main(wolf_argc(), (char**)wolf_argv(0)); /* Need to pass args properly if stored globally */
#endif
}

int main(int argc, char** argv) {
    wolf_init_args(argc, argv);
    
    struct sigaction sa;
    sa.sa_handler = reload_app_library;
    sigemptyset(&sa.sa_mask);
    sa.sa_flags = SA_RESTART;
    if (sigaction(SIGUSR1, &sa, NULL) == -1) {
        perror("sigaction");
        exit(1);
    }
    
    /* Load initial application */
    reload_app_library(0);
    
#if defined(WOLF_BUILD_TARGET_API)
    fprintf(stderr, "[WOLF-HOST] API Mode: Listening for HTTP connections (HMR active)...\n");
    /* Phase 2 HMR for API mode expects wolf_http_engine to call wolf_app_main or a proxy handler */
    /* For now, just call wolf_app_main to let it start the server (if the user script calls serve()) */
    if (wolf_app_main) {
        wolf_app_main(argc, argv);
    }
    
    /* If the app exits or serve() blocks, we stay alive to handle SIGUSR1? 
       Actually, serve() blocks. The engine must handle the pause. */
    while (!__atomic_load_n(&wolf_shutdown_requested, __ATOMIC_ACQUIRE)) {
        pause(); /* Wait for signals */
    }
#else
    fprintf(stderr, "[WOLF-HOST] Script execution finished. Waiting for file changes (HMR active)...\n");
    while (1) {
        pause(); /* Wait for SIGUSR1 to reload script */
    }
#endif
    return 0;
}
#endif
int wolf_get_active_requests(void) { return wolf_active_requests; }

int64_t wolf_system_exec(const char* cmd) {
    if (!cmd) return -1;
    return (int64_t)system(cmd);
}

const char* wolf_string_concat_n(int count, ...) {
    va_list args;
    va_start(args, count);
    size_t total_len = 0;
    for (int i = 0; i < count; i++) {
        const char* s = va_arg(args, const char*);
        if (s) total_len += strlen(s);
    }
    va_end(args);

    char* result = (char*)wolf_req_alloc(total_len + 1);
    char* ptr = result;
    
    va_start(args, count);
    for (int i = 0; i < count; i++) {
        const char* s = va_arg(args, const char*);
        if (s) {
            size_t l = strlen(s);
            memcpy(ptr, s, l);
            ptr += l;
        }
    }
    va_end(args);
    *ptr = '\0';
    return result;
}
#if WOLF_HAS_HTTP_ENGINE && !defined(WOLF_FREESTANDING) && !defined(WOLF_COMPILER_TOOL)
#include "wolf_cgi.c"
#elif defined(WOLF_FREESTANDING)
#include "wolf_mcu_stubs.h"
#endif
