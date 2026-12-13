// mxkb.c — HID++ 2.0 ChangeHost (0x1814) against a Logitech MX Keys over
// BLE-direct IOHID. Synchronous: open device, resolve feature index via
// IRoot, setCurrentHost. A successful switch is NEVER answered (the device
// leaves the bus mid-transaction), so success = "write accepted"; the caller
// confirms via presence polling (device vanishes from this host).
//
// Permission model: IOHIDManagerOpen on Logitech vendor devices may need
// Input Monitoring TCC on macOS — grant it to the Go binary (ad-hoc
// codesign keeps the grant stable across rebuilds).
#include "mxkb.h"

#include <CoreFoundation/CoreFoundation.h>
#include <IOKit/hid/IOHIDManager.h>
#include <IOKit/hidsystem/IOHIDLib.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <pthread.h>

#define VID_LOGI 0x046D
#define SW_ID    0x0A
#define FEAT_CHANGE_HOST 0x1814
#define RID_LONG 0x11
#define RLEN     20

static char g_err[MX_ERRLEN];
static char g_name[128];

// g_mgr lives for the process lifetime: closing the manager invalidates the
// device refs we hand out between calls.
static IOHIDManagerRef g_mgr;

static void seterr(const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(g_err, MX_ERRLEN, fmt, ap);
    va_end(ap);
}

const char *mx_last_err(void) { return g_err; }
const char *mx_last_name(void) { return g_name; }

// IOHIDManager maintains its device set asynchronously through a mach port
// attached when the manager is scheduled on a run loop. Without a run loop,
// CopyDevices freezes at whatever was enumerable when the manager opened —
// a BLE keyboard that leaves for another host and re-arrives later never
// shows up again for the process lifetime. Go hosts have no run loop, so
// park one on a dedicated detached thread.
static IOHIDManagerRef g_rl_mgr;
static pthread_once_t g_rl_once = PTHREAD_ONCE_INIT;

static void *mx_runloop_thread(void *arg) {
    IOHIDManagerRef mgr = (IOHIDManagerRef)arg;
    IOHIDManagerScheduleWithRunLoop(mgr, CFRunLoopGetCurrent(), kCFRunLoopCommonModes);
    CFRunLoopRun();
    return NULL;
}

static void mx_start_runloop(void) {
    pthread_t th;
    if (pthread_create(&th, NULL, mx_runloop_thread, g_rl_mgr) == 0)
        pthread_detach(th);
}

static IOHIDManagerRef manager(void) {
    if (g_mgr) return g_mgr;
    g_mgr = IOHIDManagerCreate(kCFAllocatorDefault, kIOHIDOptionsTypeNone);
    if (!g_mgr) { seterr("IOHIDManagerCreate failed"); return NULL; }
    int32_t vid = VID_LOGI;
    CFNumberRef vidnum = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &vid);
    CFMutableDictionaryRef match = CFDictionaryCreateMutable(
        kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    CFDictionarySetValue(match, CFSTR(kIOHIDVendorIDKey), vidnum);
    IOHIDManagerSetDeviceMatching(g_mgr, match);
    CFRelease(vidnum);
    CFRelease(match);
    kern_return_t okr = IOHIDManagerOpen(g_mgr, kIOHIDOptionsTypeNone);
    if (okr != kIOReturnSuccess) {
        CFRelease(g_mgr);
        g_mgr = NULL;
        seterr("IOHIDManagerOpen kr=0x%x (grant Input Monitoring?)", okr);
        return NULL;
    }
    g_rl_mgr = g_mgr;
    pthread_once(&g_rl_once, mx_start_runloop);
    return g_mgr;
}

// find_device: first Logitech device whose product name contains needle
// (case-insensitive), retained; caller CFRelease's. A BLE MX Keys exposes
// several identically-named collections (standard keyboard + vendor 0xFF00);
// only the vendor collection answers HID++ SetReport, and CFSet order is
// arbitrary — so prefer primary usage page 0xFF00 explicitly.
static int device_is_vendor(IOHIDDeviceRef d) {
    CFTypeRef up = IOHIDDeviceGetProperty(d, CFSTR(kIOHIDPrimaryUsagePageKey));
    int32_t page = 0;
    if (up && CFGetTypeID(up) == CFNumberGetTypeID())
        CFNumberGetValue((CFNumberRef)up, kCFNumberSInt32Type, &page);
    return page == 0xFF00;
}

static IOHIDDeviceRef find_device(const char *needle) {
    g_err[0] = 0;
    IOHIDManagerRef mgr = manager();
    if (!mgr) return NULL;
    CFSetRef devs = IOHIDManagerCopyDevices(mgr);
    IOHIDDeviceRef found = NULL, first = NULL;
    if (devs) {
        CFIndex n = CFSetGetCount(devs);
        const void *vals[64];
        if (n > 64) n = 64;
        CFSetGetValues(devs, vals);
        for (CFIndex i = 0; i < n; i++) {
            IOHIDDeviceRef d = (IOHIDDeviceRef)vals[i];
            CFTypeRef nm = IOHIDDeviceGetProperty(d, CFSTR(kIOHIDProductKey));
            char buf[128] = {0};
            if (nm && CFGetTypeID(nm) == CFStringGetTypeID())
                CFStringGetCString((CFStringRef)nm, buf, sizeof buf, kCFStringEncodingUTF8);
            if (!buf[0] || !strcasestr(buf, needle)) continue;
            if (!first) first = (IOHIDDeviceRef)CFRetain(d);
            snprintf(g_name, sizeof g_name, "%s", buf);
            if (device_is_vendor(d)) {
                found = (IOHIDDeviceRef)CFRetain(d);
                break;
            }
        }
        if (!found && first) found = first; else if (first) CFRelease(first);
        CFRelease(devs);
    }
    if (!found) seterr("no device matching '%s'", needle);
    return found;
}

// ensure_open: IOHIDManagerOpen only auto-opens devices already present when
// it opens; a BLE keyboard that leaves and re-arrives later shows up in
// CopyDevices UNOPENED (the manager opens new arrivals only for registered
// input-report callbacks), and every SetReport on it dies with
// kIOReturnNotOpen 0xe00002cd — the "yielding keyboard" → "push failed"
// pattern that stalls switches until a daemon restart. Open explicitly on
// each use: idempotent, and kIOReturnStillOpen means the manager already
// holds it open. Never close: refs are re-found per call from the process-
// lifetime manager, and a device held open by the manager stays usable.
static int ensure_open(IOHIDDeviceRef dev) {
    kern_return_t kr = IOHIDDeviceOpen(dev, kIOHIDOptionsTypeNone);
    if (kr == kIOReturnSuccess || kr == kIOReturnStillOpen) return 0;
    seterr("IOHIDDeviceOpen kr=0x%x (grant Input Monitoring?)", kr);
    return -1;
}

int mx_present(const char *needle) {
    IOHIDDeviceRef d = find_device(needle);
    if (!d) return 0;
    CFRelease(d);
    return 1;
}

// exchange: send one long report, poll GetInputReport for a reply echoing
// device index and swId. Returns 0 on reply, -1 on error/timeout.
static int exchange(IOHIDDeviceRef dev, uint8_t *req, uint8_t *resp, int timeout_ms) {
    uint8_t buf[RLEN] = {0};
    memcpy(buf + 1, req + 1, 19);
    kern_return_t kr = IOHIDDeviceSetReport(dev, kIOHIDReportTypeOutput, RID_LONG, buf, RLEN);
    if (kr != kIOReturnSuccess) { seterr("SetReport kr=0x%x", kr); return -1; }
    for (int waited = 0; waited < timeout_ms; waited += 10) {
        usleep(10 * 1000);
        uint8_t in[RLEN] = {0};
        CFIndex len = RLEN;
        kr = IOHIDDeviceGetReport(dev, kIOHIDReportTypeInput, RID_LONG, in, &len);
        if (kr != kIOReturnSuccess || len < 5) continue;
        if (in[0] != RID_LONG) continue;
        if (in[1] != req[1]) continue;                   // device index echo
        if ((in[3] & 0x0F) != (req[3] & 0x0F)) continue; // swId echo
        memcpy(resp, in, RLEN);
        return 0;
    }
    seterr("HID++ reply timeout");
    return -1;
}

// resolve_changehost: IRoot.getFeature(0x1814) -> table INDEX (firmware
// specific; never hardcode). 0 on success.
static int resolve_changehost(IOHIDDeviceRef dev, uint8_t devidx, uint8_t *idx) {
    uint8_t req[RLEN] = {0};
    req[1] = devidx;
    req[2] = 0x00; // IRoot is always table index 0
    req[3] = (0 << 4) | SW_ID;
    req[4] = FEAT_CHANGE_HOST >> 8;
    req[5] = FEAT_CHANGE_HOST & 0xFF;
    uint8_t resp[RLEN];
    if (exchange(dev, req, resp, 500) != 0) return -1;
    if (resp[2] == 0xFF) { seterr("device error code %d", resp[5]); return -1; }
    *idx = resp[4];
    if (*idx == 0) { seterr("no ChangeHost feature"); return -1; }
    return 0;
}

// changehost: set=1 pushes SetCurrentHost(target); set=0 reads GetHostInfo
// into *cur/*count. Tries device index 0xFF then 0x00 (BLE-direct vs legacy).
static int changehost(IOHIDDeviceRef dev, int target, int set, int *cur, int *count) {
    if (ensure_open(dev) != 0) return -1;
    uint8_t tries[] = {0xFF, 0x00};
    for (unsigned k = 0; k < 2; k++) {
        uint8_t fidx;
        if (resolve_changehost(dev, tries[k], &fidx) != 0) {
            // a soft failure on this devidx just means "try the next index"
            if (g_err[0] && strstr(g_err, "no ChangeHost")) { g_err[0] = 0; continue; }
            if (g_err[0] && strstr(g_err, "error code"))   { g_err[0] = 0; continue; }
            if (g_err[0] && strstr(g_err, "timeout"))      { g_err[0] = 0; continue; }
            return -1;
        }
        uint8_t req[RLEN] = {0};
        req[1] = tries[k];
        req[2] = fidx;
        if (!set) {
            req[3] = (0 << 4) | SW_ID; // GetHostInfo: [4]=count [5]=current (0-based)
            uint8_t resp[RLEN];
            if (exchange(dev, req, resp, 500) != 0) return -1;
            *cur = resp[5];
            *count = resp[4];
            return 0;
        }
        req[3] = (1 << 4) | SW_ID; // SetCurrentHost(target)
        req[4] = (uint8_t)target;
        uint8_t buf[RLEN] = {0};
        memcpy(buf + 1, req + 1, 19);
        kern_return_t kr = IOHIDDeviceSetReport(dev, kIOHIDReportTypeOutput, RID_LONG, buf, RLEN);
        if (kr != kIOReturnSuccess) { seterr("SetReport kr=0x%x", kr); return -1; }
        g_err[0] = 0; // silence is success: the device is already gone
        return 0;
    }
    seterr("could not resolve ChangeHost on any device index");
    return -1;
}

int mx_current_host(const char *needle, int *cur, int *count) {
    IOHIDDeviceRef dev = find_device(needle);
    if (!dev) return -1;
    int rc = changehost(dev, 0, 0, cur, count);
    CFRelease(dev);
    return rc;
}

int mx_push(const char *needle, int target) {
    IOHIDDeviceRef dev = find_device(needle);
    if (!dev) return -1;
    int rc = changehost(dev, target, 1, NULL, NULL);
    CFRelease(dev);
    return rc;
}

int mx_tcc_state(void) {
    // IOHIDCheckAccess never prompts; it reports the stored verdict only.
    return (int)IOHIDCheckAccess(kIOHIDRequestTypeListenEvent);
}

int mx_tcc_request(void) {
    // IOHIDRequestAccess shows the system prompt when state is unknown and
    // blocks until the user answers. A granted verdict persists hereafter.
    return IOHIDRequestAccess(kIOHIDRequestTypeListenEvent) ? 1 : 0;
}
