package lan

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"testing"
	"time"
)

var psk = func() []byte { b := make([]byte, 16); rand.Read(b); return b }()

func roundTrip(t *testing.T, f *Frame) *Frame {
	t.Helper()
	var buf bytes.Buffer
	if err := WriteFrame(&buf, psk, f); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(bufio.NewReader(&buf), psk, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSignVerifyRoundTrip(t *testing.T) {
	on := true
	f := &Frame{Type: TypeGive, Target: 1, Prio: 50, Nonce: NewNonce()}
	got := roundTrip(t, f)
	if got.Type != TypeGive || got.Target != 1 || got.Prio != 50 || got.Nonce != f.Nonce {
		t.Fatalf("frame lost fields: %+v", got)
	}
	if got.Ts == 0 {
		t.Fatal("Ts must be stamped on write")
	}
	kb := &Frame{Type: TypeKB, On: &on}
	if g2 := roundTrip(t, kb); g2.On == nil || !*g2.On {
		t.Fatal("On pointer field lost")
	}
	// signed-off and negative chan (unknown) must survive the int16 fields
	off := false
	kb2 := &Frame{Type: TypeKB, On: &off, Chan: -1}
	if g3 := roundTrip(t, kb2); g3.On == nil || *g3.On || g3.Chan != -1 {
		t.Fatalf("On=false/Chan=-1 lost: %+v", g3)
	}
}

func TestTamperDetected(t *testing.T) {
	f := &Frame{Type: TypeGive, Target: 2, Prio: 70, Nonce: NewNonce(), Name: "host"}
	b, err := Encode(f, psk)
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), b...)
	tampered[len(tampered)/2] ^= 0x01
	if _, err := Decode(tampered, psk); !errors.Is(err, ErrAuth) {
		t.Fatalf("tampered frame accepted: %v", err)
	}
}

func TestWrongPSKRejected(t *testing.T) {
	b, err := Encode(&Frame{Type: TypeAck, Nonce: NewNonce()}, psk)
	if err != nil {
		t.Fatal(err)
	}
	other := make([]byte, 16)
	rand.Read(other)
	if _, err := Decode(b, other); !errors.Is(err, ErrAuth) {
		t.Fatalf("wrong psk accepted: %v", err)
	}
}

func TestSkewRejected(t *testing.T) {
	f := &Frame{Type: TypeHello, Name: "old", Ts: time.Now().Add(-5 * time.Minute).UnixMilli()}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, psk, f); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFrame(bufio.NewReader(&buf), psk, 30*time.Second); err == nil {
		t.Fatal("stale frame accepted")
	}
}

// The wire is junk until a real frame arrives: NULs, half bytes, garbage.
// The reader must resync on the magic and deliver the frame with the
// connection fully intact — junk is a dropped frame, never a dead line.
func TestJunkResyncKeepsStream(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("\x00\x00\x00garbage\x00\xff\xfe")
	buf.WriteString("MX")   // torn magic prefix
	buf.Write([]byte{0x00}) // breaks it further
	if err := WriteFrame(&buf, psk, &Frame{Type: TypePing}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(bufio.NewReader(&buf), psk, 30*time.Second)
	if err != nil {
		t.Fatalf("junk killed the stream: %v", err)
	}
	if got.Type != TypePing {
		t.Fatalf("wrong frame after resync: %+v", got)
	}
	// stream position must be exactly at end: nothing leaked past the frame
	if buf.Len() != 0 {
		t.Fatalf("resync swallowed past frame end: %d bytes left", buf.Len())
	}
}

// An authenticated frame whose body was corrupted in flight (same length,
// bad payload) must be dropped by HMAC and never surface as a Frame.
func TestCorruptBodyDroppedNotDelivered(t *testing.T) {
	good, err := Encode(&Frame{Type: TypeGive, Target: 1, Nonce: NewNonce()}, psk)
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), good...)
	bad[8] ^= 0x55 // body byte after the header: length stays legal, MAC fails
	var buf bytes.Buffer
	buf.Write(bad)
	if err := WriteFrame(&buf, psk, &Frame{Type: TypeAck, Nonce: NewNonce()}); err != nil {
		t.Fatal(err)
	}
	var dropped []error
	f, err := readFrame(bufio.NewReader(&buf), psk, 30*time.Second, func(e error) { dropped = append(dropped, e) })
	if err != nil {
		t.Fatalf("stream died on corrupt body: %v", err)
	}
	if f.Type != TypeAck {
		t.Fatalf("got %s, want the frame after the corrupt one", f.Type)
	}
	if len(dropped) == 0 || !errors.Is(dropped[0], ErrAuth) {
		t.Fatalf("corrupt body not reported as auth drop: %v", dropped)
	}
}
