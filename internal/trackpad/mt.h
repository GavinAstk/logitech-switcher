#ifndef MT_H
#define MT_H

// Start watching every multitouch device (built-in trackpad, Magic
// Trackpad). Calls goOnTouch() (Go-exported, declared by the consumer) once
// per touch-down edge, debounced. Returns 0, or -1 with mt_last_err() set.
// With MT_DIAG_MAIN set in the environment it registers on the CALLING
// thread instead; the caller must then park it with mt_run_main_loop().
int mt_watch_start(void);
void mt_run_main_loop(void);
const char *mt_last_err(void);

// Debug counters: callback frames seen, and frames with >=1 contact.
void mt_stats(long *frames, long *contacts);

// Diagnostics: number of MT devices seen, MTDeviceStart return code.
void mt_diag(int *ndev, int *start_rc);

#endif
