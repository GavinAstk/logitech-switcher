package main

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"
)

// pipeHandler output must stay byte-compatible with the old TextHandler
// line shape (time= level= msg= then attrs): win-diag/mac log tooling and
// human greps assume `level=INFO msg="..." k=v`.
func TestPipeHandlerFormatMatchesTextHandler(t *testing.T) {
	var old, neu bytes.Buffer
	rec := slog.NewRecord(time.Date(2026, 12, 8, 7, 6, 34, 791_000_000, time.Local), slog.LevelInfo, "give requested", 0)
	rec.AddAttrs(slog.Int("target", 0), slog.Int("prio", 100))
	if err := slog.NewTextHandler(&old, nil).Handle(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if err := newPipeHandler(&neu, slog.LevelInfo).Handle(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if old.String() != neu.String() {
		t.Fatalf("format drift:\n text: %q\n pipe: %q", old.String(), neu.String())
	}
}

func TestPipeHandlerQuotingAndWithAttrs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(newPipeHandler(&buf, slog.LevelWarn).WithAttrs([]slog.Attr{slog.String("comp", "node")}))
	log.Warn("give rejected", "peer", "1.2.3.4:5358", "reason", "cooldown", "n", 3, "ok", true)
	got := buf.String()
	if !bytes.HasPrefix(buf.Bytes(), []byte("time=")) {
		t.Fatalf("missing time= prefix: %q", got)
	}
	for _, frag := range []string{"level=WARN", "msg=\"give rejected\"", "comp=node", `peer=1.2.3.4:5358`, "reason=cooldown", "n=3", "ok=true"} {
		if !bytes.Contains(buf.Bytes(), []byte(frag)) {
			t.Fatalf("line %q missing %q", got, frag)
		}
	}
}

// The point of the pipe: a log call must never block, no matter how sick
// the file behind it is. Without a flusher draining, the queue fills;
// every push past capacity must drop-and-count, never park the caller.
func TestPipeWriteNeverBlocks(t *testing.T) {
	p := &logPipe{in: make(chan []byte, logQueueSize)} // deliberately unflushed
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < logQueueSize+1000; i++ {
			p.Write([]byte("x"))
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("logPipe.Write blocked under queue overflow")
	}
	if p.dropped.Load() != 1000 {
		t.Fatalf("expected exactly 1000 counted drops, got %d", p.dropped.Load())
	}
}
