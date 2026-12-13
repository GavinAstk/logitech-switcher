// Package lan implements the wire protocol: length-prefixed binary frames,
// each authenticated with HMAC-SHA256 over the shared PSK. The same frames
// carry TCP commands and UDP discovery announces.
//
// Wire format, all integers big-endian:
//
//	"MXKY" | version 1B | bodyLen 2B | body | HMAC(psk, everything before)[:8]
//
// magic + version + length + MAC let the reader resync on garbage: bytes
// that do not decode to an authenticated frame are dropped and the scan
// resumes at the next candidate — a junk frame never kills the connection.
package lan

import (
	"bufio"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	TypeGive   = "give"
	TypeAck    = "ack"
	TypeReject = "reject"
	TypeHello  = "hello"
	TypeKB     = "kb"
	TypeWho    = "who"
	TypeBye    = "bye"
	TypePing   = "ping" // TCP liveness probe
	TypePong   = "pong" // pong reply; never answered back — a pong that
	// answered pings with pings is a livelock at full TCP speed

	// MaxFrameLen bounds one whole frame on the wire.
	MaxFrameLen = 512
	nonceLen    = 16 // NewNonce's hex form, stored verbatim
)

var ErrAuth = errors.New("frame failed authentication")

var (
	magicBytes  = [4]byte{'M', 'X', 'K', 'Y'}
	wireVersion = byte(1)
	minBody     = 1 + 10 + 1 + 8 + nonceLen + 2
)

var typeCodes = map[string]byte{
	TypeGive: 1, TypeAck: 2, TypeReject: 3, TypeHello: 4,
	TypeKB: 5, TypeWho: 6, TypeBye: 7, TypePing: 8, TypePong: 9,
}

var typeNames = func() map[byte]string {
	m := map[byte]string{}
	for s, b := range typeCodes {
		m[b] = s
	}
	return m
}()

// Frame is the union of all message kinds. Field meaning depends on Type:
//
//	give   Target, Prio, Nonce  "release the keyboard to channel Target"
//	ack    -                     "I hold it and am releasing"
//	reject R                     reason: not-holding | cooldown | local-recent
//	hello  Name, Chan, Trig     membership announce (TCP hello or UDP)
//	kb     On                   keyboard presence change (event-driven)
//	ping   -                    TCP liveness probe (any reply frame is the pong)
//	bye    -                    graceful shutdown
type Frame struct {
	Type   string
	Name   string
	Chan   int
	Trig   int
	Tcp    int // sender's TCP command port (hello)
	Target int
	Prio   int
	R      string
	On     *bool
	Ts     int64
	Nonce  string
}

// Encode stamps Ts (if unset), serialises and authenticates f.
func Encode(f *Frame, psk []byte) ([]byte, error) {
	if f.Ts == 0 {
		f.Ts = time.Now().UnixMilli()
	}
	body, err := f.body()
	if err != nil {
		return nil, err
	}
	if 6+len(body)+8 > MaxFrameLen {
		return nil, fmt.Errorf("frame too large: %d bytes", len(body))
	}
	out := make([]byte, 0, 6+len(body)+8)
	out = append(out, magicBytes[:]...)
	out = append(out, wireVersion)
	out = binary.BigEndian.AppendUint16(out, uint16(len(body)))
	out = append(out, body...)
	out = append(out, sign(psk, out)...)
	return out, nil
}

// Decode parses one whole encoded frame and verifies its MAC.
func Decode(b []byte, psk []byte) (*Frame, error) {
	if len(b) < 14 {
		return nil, errors.New("lan: frame too short")
	}
	if string(b[:4]) != string(magicBytes[:]) || b[4] != wireVersion {
		return nil, errors.New("lan: bad magic/version")
	}
	blen := int(binary.BigEndian.Uint16(b[5:7]))
	if blen < minBody || 7+blen+8 != len(b) {
		return nil, errors.New("lan: bad body length")
	}
	body := b[7 : 7+blen]
	want := sign(psk, b[:7+blen])
	if !hmac.Equal(want, b[7+blen:]) {
		return nil, ErrAuth
	}
	return decodeBody(body)
}

func (f *Frame) body() ([]byte, error) {
	code, ok := typeCodes[f.Type]
	if !ok {
		return nil, fmt.Errorf("unknown frame type %q", f.Type)
	}
	name, reason := []byte(f.Name), []byte(f.R)
	if len(name) > 63 || len(reason) > 63 {
		return nil, errors.New("frame strings too long")
	}
	b := make([]byte, 0, minBody+len(name)+len(reason))
	b = append(b, code)
	for _, v := range [5]int16{int16(f.Chan), int16(f.Trig), int16(f.Tcp), int16(f.Target), int16(f.Prio)} {
		b = binary.BigEndian.AppendUint16(b, uint16(v))
	}
	on := byte(0)
	if f.On != nil {
		on = 1
		if *f.On {
			on = 2
		}
	}
	b = append(b, on)
	b = binary.BigEndian.AppendUint64(b, uint64(f.Ts))
	var nonce [nonceLen]byte
	copy(nonce[:], f.Nonce)
	b = append(b, nonce[:]...)
	b = append(b, byte(len(name)))
	b = append(b, name...)
	b = append(b, byte(len(reason)))
	b = append(b, reason...)
	return b, nil
}

func decodeBody(b []byte) (*Frame, error) {
	if len(b) < minBody {
		return nil, errors.New("lan: short body")
	}
	f := &Frame{}
	code := b[0]
	// fixed part: code(1) chan(2) trig(2) tcp(2) target(2) prio(2) on(1) ts(8) nonce(16) = 36
	if len(b) < 38 {
		return nil, errors.New("lan: short body")
	}
	nameLen := int(b[36])
	if 37+nameLen > len(b) {
		return nil, errors.New("lan: truncated name")
	}
	reasonLen := int(b[37+nameLen])
	if 38+nameLen+reasonLen != len(b) {
		return nil, errors.New("lan: trailing garbage in body")
	}
	if f.Type = typeNames[code]; f.Type == "" {
		return nil, fmt.Errorf("lan: unknown type code %d", code)
	}
	f.Chan = int(int16(binary.BigEndian.Uint16(b[1:])))
	f.Trig = int(int16(binary.BigEndian.Uint16(b[3:])))
	f.Tcp = int(int16(binary.BigEndian.Uint16(b[5:])))
	f.Target = int(int16(binary.BigEndian.Uint16(b[7:])))
	f.Prio = int(int16(binary.BigEndian.Uint16(b[9:])))
	switch b[11] {
	case 1:
		f.On = new(bool)
	case 2:
		t := true
		f.On = &t
	}
	f.Ts = int64(binary.BigEndian.Uint64(b[12:]))
	f.Nonce = trimZeros(string(b[20:36]))
	f.Name = string(b[37 : 37+nameLen])
	f.R = string(b[38+nameLen : 38+nameLen+reasonLen])
	return f, nil
}

func trimZeros(s string) string {
	for len(s) > 0 && s[len(s)-1] == 0 {
		s = s[:len(s)-1]
	}
	return s
}

func sign(psk, data []byte) []byte {
	h := hmac.New(sha256.New, psk)
	h.Write(data)
	return h.Sum(nil)[:8] // 64-bit tag: junk fails, and it is LAN scale
}

// NewNonce returns 8 random bytes hex-encoded, for the replay window.
func NewNonce() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// WriteFrame encodes and writes one authenticated frame in a single Write.
func WriteFrame(w io.Writer, psk []byte, f *Frame) error {
	b, err := Encode(f, psk)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// ReadFrame reads the next authenticated frame from a byte stream.
// Anything that is not a valid frame — foreign bytes, NULs, torn writes —
// is dropped (reported through onDrop when set) and the scan resyncs at the
// next magic; the stream itself stays open. Only transport errors (including
// a read deadline) and skew-rejected frames are returned as errors.
func ReadFrame(r *bufio.Reader, psk []byte, maxSkew time.Duration) (*Frame, error) {
	return readFrame(r, psk, maxSkew, nil)
}

func readFrame(r *bufio.Reader, psk []byte, maxSkew time.Duration, onDrop func(error)) (*Frame, error) {
	drop := func(err error) {
		if onDrop != nil {
			onDrop(err)
		}
	}
	head := make([]byte, 7)
	for {
		p, err := r.Peek(4)
		if err != nil {
			return nil, err // EOF / deadline: the stream itself ended
		}
		if string(p) != string(magicBytes[:]) {
			r.Discard(1) // not our frame start: skip one byte and rescan
			continue
		}
		if _, err := io.ReadFull(r, head); err != nil {
			return nil, err
		}
		blen := int(binary.BigEndian.Uint16(head[5:7]))
		if head[4] != wireVersion || blen < minBody || blen > MaxFrameLen-14 {
			drop(fmt.Errorf("lan: junk frame header (ver %d len %d)", head[4], blen))
			r.Discard(1) // rescan inside the bogus header
			continue
		}
		rest := make([]byte, blen+8)
		if _, err := io.ReadFull(r, rest); err != nil {
			return nil, fmt.Errorf("lan: short frame: %w", err)
		}
		body := rest[:blen]
		if !hmac.Equal(sign(psk, append(append([]byte{}, head...), body...)), rest[blen:]) {
			drop(ErrAuth)
			continue // frame fully consumed: boundary intact, no discard
		}
		f, err := decodeBody(body)
		if err != nil {
			drop(err)
			continue
		}
		if maxSkew > 0 {
			d := time.Since(time.UnixMilli(f.Ts))
			if d > maxSkew || d < -maxSkew {
				drop(fmt.Errorf("%w: ts skew %s", ErrAuth, d))
				r.Discard(1)
				continue
			}
		}
		return f, nil
	}
}
