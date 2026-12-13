// Package config parses the TOML-subset config file.
package config

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	TriggerMouse    = "mouse"
	TriggerG102     = "g102" // legacy spelling of TriggerMouse in old configs
	TriggerTrackpad = "trackpad"
)

// TriggerPrio is the static arbitration priority of a trigger source.
func TriggerPrio(t string) int {
	switch t {
	case TriggerTrackpad:
		return 100
	case TriggerMouse, TriggerG102:
		return 50
	}
	return 0
}

type Peer struct {
	Host string
	Port int
}

type Config struct {
	Path        string // file this config was loaded from ("" when built in-memory)
	Name        string
	Channel     int // 0-based Easy-Switch channel; -1 = autodetect
	Trigger     string
	TriggerPrio int
	PSK         string
	DeviceName  string // substring match against HID product names

	UDPPort   int
	TCPPort   int
	Multicast string // "" disables multicast discovery
	Peers     []Peer
}

func Default() *Config {
	return &Config{
		Name:       "mxkeysd",
		Channel:    -1,
		Trigger:    TriggerMouse,
		UDPPort:    5357,
		TCPPort:    5358,
		Multicast:  "239.23.77.1",
		DeviceName: "MX KEYS",
	}
}

func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c, err := Parse(f)
	if err != nil {
		return nil, err
	}
	c.Path = path
	return c, nil
}

// PersistChannel rewrites the top-level `channel` key in the config file to
// ch, preserving comments and every other line verbatim. Called when an
// autodetected channel (-1 -> real) is learned at runtime so the next cold
// boot works even if the keyboard is parked on another host.
func PersistChannel(path string, ch int) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out := make([]string, 0, len(b)+1)
	replaced := false
	inTable := false
	for _, line := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			inTable = true
		}
		if !inTable && !replaced && !strings.HasPrefix(t, "#") {
			if k, rest, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == "channel" {
				// The parser has no inline-comment syntax: relocate any
				// trailing "#" fragment to a standalone line above so
				// hand-written notes survive the rewrite and the file
				// still parses.
				if i := strings.IndexByte(rest, '#'); i >= 0 {
					out = append(out, strings.TrimSpace(rest[i:]))
				}
				out = append(out, fmt.Sprintf("channel = %d", ch))
				replaced = true
				continue
			}
		}
		out = append(out, line)
	}
	if !replaced {
		// No top-level key to rewrite: insert before the first table so the
		// value stays top-level.
		at := len(out)
		for i, line := range out {
			if strings.HasPrefix(strings.TrimSpace(line), "[") {
				at = i
				break
			}
		}
		out = append(out[:at], append([]string{fmt.Sprintf("channel = %d", ch)}, out[at:]...)...)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(out, "\n")), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func Parse(r io.Reader) (*Config, error) {
	c := Default()
	section := ""
	var peers *Peer
	sc := bufio.NewScanner(r)
	for ln := 1; sc.Scan(); ln++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]") {
			name := line[2 : len(line)-2]
			if name != "peers" {
				return nil, fmt.Errorf("line %d: unknown table [[%s]]", ln, name)
			}
			c.Peers = append(c.Peers, Peer{})
			peers = &c.Peers[len(c.Peers)-1]
			section = "peers"
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			if section != "g102" {
				return nil, fmt.Errorf("line %d: unknown table [%s]", ln, section)
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: expected key = value", ln)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if section == "peers" && peers != nil {
			switch k {
			case "host":
				peers.Host, ok = unquote(v)
			case "port":
				var n int64
				n, err := parseInt(v)
				ok, peers.Port = err == nil, int(n)
			default:
				return nil, fmt.Errorf("line %d: unknown key peers.%s", ln, k)
			}
			if !ok {
				return nil, fmt.Errorf("line %d: bad value %q", ln, v)
			}
			continue
		}
		var err error
		switch section + "." + k {
		case ".name":
			c.Name, ok = unquote(v)
		case ".channel":
			var n int64
			n, err = parseInt(v)
			c.Channel = int(n)
		case ".trigger":
			c.Trigger, ok = unquote(v)
		case ".psk":
			c.PSK, ok = unquote(v)
		case ".device_name":
			c.DeviceName, ok = unquote(v)
		case ".udp_port":
			var n int64
			n, err = parseInt(v)
			c.UDPPort = int(n)
		case ".tcp_port":
			var n int64
			n, err = parseInt(v)
			c.TCPPort = int(n)
		case ".multicast":
			c.Multicast, ok = unquote(v)
		case "g102.vid", "g102.pid":
			// legacy: parsed and ignored (any-mouse trigger)
			ok = true
		default:
			return nil, fmt.Errorf("line %d: unknown key %q", ln, k)
		}
		if err != nil || !ok {
			return nil, fmt.Errorf("line %d: bad value %q", ln, v)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return c, c.Validate()
}

func unquote(v string) (string, bool) {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return v[1 : len(v)-1], true
	}
	return "", false
}

func parseInt(v string) (int64, error) {
	return strconv.ParseInt(v, 0, 64)
}

func (c *Config) Validate() error {
	switch c.Trigger {
	case TriggerMouse, TriggerG102, TriggerTrackpad:
	default:
		return fmt.Errorf("trigger must be %q or %q", TriggerMouse, TriggerTrackpad)
	}
	c.TriggerPrio = TriggerPrio(c.Trigger)
	if c.Channel < -1 || c.Channel > 2 {
		return fmt.Errorf("channel must be -1 (auto), 0, 1 or 2")
	}
	if c.PSK == "" || c.PSK == "CHANGE_ME" {
		return fmt.Errorf("psk not set (generate: openssl rand -hex 16)")
	}
	if c.DeviceName == "" {
		return fmt.Errorf("device_name must not be empty")
	}
	return nil
}
