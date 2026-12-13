#ifndef MXKB_H
#define MXKB_H
#include <stdint.h>

#define MX_ERRLEN 256

// All functions take a case-insensitive product-name substring, e.g.
// "MX KEYS". Return 0/-1; call mx_last_err() after -1.
int mx_present(const char *needle);
int mx_current_host(const char *needle, int *cur, int *count);
int mx_push(const char *needle, int target);

// Input Monitoring TCC verdict for THIS binary (IOHIDAccessType):
// 0 granted, 1 denied, 2 unknown (opening will prompt).
int mx_tcc_state(void);

// Prompt the user for Input Monitoring for THIS binary. Blocks until the
// prompt is answered (or returns instantly if a verdict exists). 1=granted.
int mx_tcc_request(void);
const char *mx_last_err(void);
const char *mx_last_name(void);

#endif
