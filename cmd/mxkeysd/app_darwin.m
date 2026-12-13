// Login-item registration via SMAppService (macOS 13+) plus small libc
// helpers cgo uses. Compiled by cgo alongside the Go package (clang has
// Objective-C support built in).
#import <Foundation/Foundation.h>
#import <ServiceManagement/ServiceManagement.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

int mx_loginitem_register(const char **errOut) {
    *errOut = NULL;
    if (__builtin_available(macOS 13.0, *)) {
        SMAppService *svc = [SMAppService mainAppService];
        NSError *err = nil;
        // Idempotent: re-registering an already-registered app succeeds.
        if (![svc registerAndReturnError:&err]) {
            const char *msg = [[err localizedDescription] UTF8String];
            *errOut = strdup(msg ? msg : "register failed");
            return -1;
        }
        return (int)[svc status]; // SMAppServiceActiveState: 1 enabled, 2 requiresApproval
    }
    *errOut = strdup("SMAppService requires macOS 13+");
    return -1;
}

int mx_loginitem_status(void) {
    if (__builtin_available(macOS 13.0, *)) {
        return (int)[[SMAppService mainAppService] status]; // 0 notRegistered 1 active 2 requiresApproval
    }
    return -1;
}

int mx_loginitem_unregister(const char **errOut) {
    *errOut = NULL;
    if (__builtin_available(macOS 13.0, *)) {
        NSError *err = nil;
        if (![[SMAppService mainAppService] unregisterAndReturnError:&err]) {
            const char *msg = [[err localizedDescription] UTF8String];
            *errOut = strdup(msg ? msg : "unregister failed");
            return -1;
        }
        return 0;
    }
    *errOut = strdup("SMAppService requires macOS 13+");
    return -1;
}

int mx_isatty(void) { return isatty(STDOUT_FILENO); }

int mx_dup2(int from, int to) { return dup2(from, to); }
