package main

import (
	"context"
	"io"
	"log/slog"
	"strconv"
)

// pipeHandler replaces slog's TextHandler for the daemon. Output format is
// identical (time=/level=/msg= plus key=value), but it holds NO MUTEX.
//
// Rationale: commonHandler serialises every log call in the process on ONE
// shared mutex around handler.go:319's h.mu.Lock(). Three separate wins
// freezes (2026-12-07 07:10, 22:20, 2026-12-08 ~05:27) each show 2-3
// goroutines parked on that exact mutex — including presenceWatch (heartbeat
// dead → self-restart fires) and handleGive (ACK sent, push never runs:
// the user-visible "switch silently fails") — while the FULL goroutine dump
// shows NO goroutine inside handle(). The holder is invisible; the mutex is
// poisoned while nobody visible owns it. Whatever the ultimate cause (Go
// runtime anomaly on that machine, something corrupting the mutex word),
// the only robust fix is to remove the shared lock from the log path
// entirely. logPipe.Write is a non-blocking queue push with drop-on-full;
// with no mutex anywhere between a log call and the queue, "wedged logger"
// becomes structurally impossible: a log line can only ever be dropped,
// never blocked on.
type pipeHandler struct {
	w   io.Writer
	lvl slog.Level
	pre []byte // preformatted WithAttrs: "k=v k=v" (joined to records)
}

const pipeTimeFormat = "2006-01-02T15:04:05.000Z07:00"

func newPipeHandler(w io.Writer, lvl slog.Level) *pipeHandler {
	return &pipeHandler{w: w, lvl: lvl}
}

func (h *pipeHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.lvl }

func (h *pipeHandler) Handle(_ context.Context, r slog.Record) error {
	buf := make([]byte, 0, 96+len(h.pre)+r.NumAttrs()*24)
	buf = append(buf, "time="...)
	buf = r.Time.AppendFormat(buf, pipeTimeFormat)
	buf = append(buf, " level="...)
	buf = append(buf, r.Level.String()...)
	buf = append(buf, " msg="...)
	buf = appendTextValue(buf, r.Message)
	if len(h.pre) > 0 {
		buf = append(buf, ' ')
		buf = append(buf, h.pre...)
	}
	r.Attrs(func(a slog.Attr) bool {
		buf = append(buf, ' ')
		buf = appendTextValue(buf, a.Key)
		buf = append(buf, '=')
		buf = appendValue(buf, a.Value)
		return true
	})
	buf = append(buf, '\n')
	_, err := h.w.Write(buf)
	return err
}

// WithAttrs pre-formats the attributes ONCE; Handle then only appends.
// (Nothing in the codebase uses With today; implemented for correctness.)
func (h *pipeHandler) WithAttrs(as []slog.Attr) slog.Handler {
	n := *h
	var b []byte
	if len(h.pre) > 0 {
		b = append(b, h.pre...)
	}
	for _, a := range as {
		if len(b) > 0 {
			b = append(b, ' ')
		}
		b = appendTextValue(b, a.Key)
		b = append(b, '=')
		b = appendValue(b, a.Value)
	}
	n.pre = b
	return &n
}

// WithGroup is unused in this codebase; identity keeps the interface
// satisfied without pretending to implement group semantics.
func (h *pipeHandler) WithGroup(name string) slog.Handler { return h }

// appendTextValue quotes exactly like slog's TextHandler: bare when every
// byte is printable and free of space/=/"/\, %q-escaped otherwise.
func appendTextValue(buf []byte, s string) []byte {
	if needsQuoting(s) {
		return strconv.AppendQuote(buf, s)
	}
	return append(buf, s...)
}

func needsQuoting(s string) bool {
	if s == "" {
		return true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\\' || c == '=' || c == ' ' {
			return true
		}
	}
	return false
}

func appendValue(buf []byte, v slog.Value) []byte {
	switch v.Kind() {
	case slog.KindString:
		return appendTextValue(buf, v.String())
	case slog.KindInt64:
		return strconv.AppendInt(buf, v.Int64(), 10)
	case slog.KindUint64:
		return strconv.AppendUint(buf, v.Uint64(), 10)
	case slog.KindFloat64:
		return strconv.AppendFloat(buf, v.Float64(), 'g', -1, 64)
	case slog.KindBool:
		return strconv.AppendBool(buf, v.Bool())
	case slog.KindDuration:
		return appendTextValue(buf, v.Duration().String())
	case slog.KindTime:
		return append(buf, v.Time().Format(pipeTimeFormat)...)
	default: // KindAny, KindGroup, LogValuer...: Value.String matches slog's own fallback
		return appendTextValue(buf, v.String())
	}
}
