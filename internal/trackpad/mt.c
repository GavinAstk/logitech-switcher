// Trackpad touch-down listener via the private MultitouchSupport
// framework, loaded at runtime with dlopen so no SDK stubs are needed
// (same route kivy has used for a decade). The contact callback fires for
// every frame with contacts; we only emit an edge on finger-down with a
// debounce so a long scroll/sweep is one event, not one per frame.
#include "mt.h"

#include <CoreFoundation/CFArray.h>
#include <ApplicationServices/ApplicationServices.h>
#include <CoreFoundation/CFRunLoop.h>
#include <dlfcn.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <stdatomic.h>
#include <time.h>

// goOnTouch is defined in Go (//export). Called from the MT callback thread.
extern void goOnTouch(void);

// Real signature (kivy et al.): (device, Finger**, numFingers, ...). Extra
// trailing args newer systems append are harmless under AAPCS64.
typedef void (*MTContactCB)(int device, void *fingers, int numFingers, float totalDistance, double timeStamp);

static CFArrayRef (*pMTDeviceCreateList)(void);
static void (*pMTRegisterContactFrameCallback)(void *dev, MTContactCB cb);
static int (*pMTDeviceStart)(void *dev, int mode);

static char g_err[256];
static atomic_llong g_last_fire_ms; // ms monotonic
static _Atomic long g_frames;
static _Atomic long g_contacts_seen;
static _Atomic int g_ndev = -1;
static _Atomic int g_start_rc = 0;

const char *mt_last_err(void) { return g_err; }
void mt_stats(long *frames, long *contacts) {
    if (frames) *frames = atomic_load(&g_frames);
    if (contacts) *contacts = atomic_load(&g_contacts_seen);
}
void mt_diag(int *ndev, int *start_rc) {
    if (ndev) *ndev = atomic_load(&g_ndev);
    if (start_rc) *start_rc = atomic_load(&g_start_rc);
}

static long long now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long long)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

#define DEBOUNCE_MS 250

static void contact_cb(int device, void *fingers, int numFingers, float totalDistance, double timeStamp) {
    (void)device; (void)fingers; (void)totalDistance; (void)timeStamp;
    g_frames++;
    if (numFingers > 0) g_contacts_seen++;
    if (numFingers <= 0) return;
    long long now = now_ms();
    long long prev = atomic_load_explicit(&g_last_fire_ms, memory_order_relaxed);
    if (now - prev < DEBOUNCE_MS) return;
    atomic_store_explicit(&g_last_fire_ms, now, memory_order_relaxed);
    goOnTouch();
}

static void register_all(void) {
    CFArrayRef list = pMTDeviceCreateList();
    if (!list) {
        snprintf(g_err, sizeof g_err, "MTDeviceCreateList returned NULL");
        return;
    }
    atomic_store(&g_ndev, (int)CFArrayGetCount(list));
    for (CFIndex i = 0; i < CFArrayGetCount(list); i++) {
        void *dev = (void *)CFArrayGetValueAtIndex(list, i);
        pMTRegisterContactFrameCallback(dev, contact_cb);
        g_start_rc = pMTDeviceStart(dev, 0);
    }
}

// MT binds contact callbacks to the runloop of the thread that calls
// MTDeviceStart. The worker thread therefore registers AND runs a runloop —
// and every re-register MUST also run there (see watchdog): calling
// register_all() from a thread without a runloop silently strands every
// callback (observed: after one watchdog re-arm the trackpad delivered
// nothing until process restart).
static CFRunLoopRef g_worker_loop;
static CFRunLoopSourceRef g_rearm_src;

static void rearm_cb(void *info) {
    (void)info;
    register_all();
    fprintf(stderr, "trackpad: re-armed contact callbacks on worker runloop\n");
    fflush(stderr);
}

static void *worker(void *arg) {
    (void)arg;
    g_worker_loop = CFRunLoopGetCurrent();
    CFRunLoopSourceContext ctx = {0};
    ctx.perform = rearm_cb;
    g_rearm_src = CFRunLoopSourceCreate(NULL, 0, &ctx);
    if (g_rearm_src)
        CFRunLoopAddSource(g_worker_loop, g_rearm_src, kCFRunLoopCommonModes);
    register_all();
    CFRunLoopRun();
    return NULL;
}

static int load_framework(void) {
    static const char *path =
        "/System/Library/PrivateFrameworks/MultitouchSupport.framework/MultitouchSupport";
    void *h = dlopen(path, RTLD_NOW);
    if (!h) {
        snprintf(g_err, sizeof g_err, "dlopen MultitouchSupport: %s", dlerror());
        return -1;
    }
    pMTDeviceCreateList = dlsym(h, "MTDeviceCreateList");
    pMTRegisterContactFrameCallback = dlsym(h, "MTRegisterContactFrameCallback");
    pMTDeviceStart = dlsym(h, "MTDeviceStart");
    if (!pMTDeviceCreateList || !pMTRegisterContactFrameCallback || !pMTDeviceStart) {
        snprintf(g_err, sizeof g_err, "dlsym failed: MT symbols missing");
        return -1;
    }
    return 0;
}

// Liveness watchdog: MT deliveries die silently — after long uptime/sleep
// cycles, and (observed 2026-12-06, repeatedly: once per keyboard arrival,
// ~21x/day) every time this process opens an IOHID device handle for the
// MX KEYS switch: the MT contact stream stops while the user keeps
// touching the trackpad. Proof of starvation: the HID system recorded NEW
// input (CGEventSourceSecondsSinceLastEventType went backwards) while
// g_frames did not move. Cure: signal the worker's runloop source so IT
// re-registers; re-registering here would strand callbacks on this
// runloop-less thread. A false positive (user only used the mouse) costs
// one idempotent re-register, so the heuristic is rate-limited to 60s —
// and independently, an unconditional re-arm runs every 10 minutes: the
// heuristic needs OTHER input to detect the death (a user tapping a dead
// trackpad only produces trackpad events), so the periodic arm bounds the
// dead zone at 10 minutes even when nothing else moves. No synthetic
// touch nudge — that would swap the keyboard by itself.
static void *watchdog(void *arg) {
    (void)arg;
    time_t last_idle_reset = 0;
    time_t last_periodic = time(NULL);
    double last_idle = CGEventSourceSecondsSinceLastEventType(
        kCGEventSourceStateHIDSystemState, kCGAnyInputEventType);
    long last_frames = atomic_load(&g_frames);
    for (;;) {
        sleep(30);
        double idle = CGEventSourceSecondsSinceLastEventType(
            kCGEventSourceStateHIDSystemState, kCGAnyInputEventType);
        long frames = atomic_load(&g_frames);
        time_t now = time(NULL);
        int starved = (idle < last_idle && frames == last_frames);
        int due = (now - last_idle_reset > 60);
        int periodic = (now - last_periodic > 600);
        if ((starved && due) || periodic) {
            fprintf(stderr, "trackpad watchdog: %s; signalling re-arm\n",
                    periodic ? "periodic re-arm (MT dies whenever the HID handle opens)"
                             : "system input seen with zero MT frames");
            fflush(stderr);
            last_idle_reset = now;
            if (periodic) last_periodic = now;
            if (g_rearm_src) {
                CFRunLoopSourceSignal(g_rearm_src);
                CFRunLoopWakeUp(g_worker_loop);
            } else {
                register_all(); // worker never started: no runloop to target
            }
        }
        last_idle = idle;
        last_frames = frames;
    }
    return NULL;
}

int mt_watch_start(void) {
    g_err[0] = 0;
    if (load_framework() != 0) return -1;
    if (getenv("MT_DIAG_MAIN")) {
        // Diagnostic: register on the CALLING thread (Go main, which the
        // probe LockOSThread'd) to replicate the pure-C probe layout. The
        // caller must park that thread in mt_run_main_loop().
        register_all(); // diag thread is parked by the caller
        return 0;
    }
    pthread_t t;
    if (pthread_create(&t, NULL, worker, NULL) != 0) {
        snprintf(g_err, sizeof g_err, "pthread_create failed");
        return -1;
    }
    pthread_detach(t);
    pthread_t wd;
    if (pthread_create(&wd, NULL, watchdog, NULL) == 0) pthread_detach(wd);
    return 0;
}

void mt_run_main_loop(void) { CFRunLoopRun(); }
