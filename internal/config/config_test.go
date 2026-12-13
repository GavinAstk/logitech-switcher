package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersistChannel(t *testing.T) {
	src := "# my setup\nname = \"mac\"\nchannel = -1 # autoprobed at boot\ntrigger = \"trackpad\"\npsk = \"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\"\n\n[[peers]]\nhost = \"10.0.0.2\"\nport = 5358\n"

	t.Run("rewrite keeps comments and other keys", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "c.toml")
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := PersistChannel(p, 1); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		for _, want := range []string{"channel = 1", "# my setup", `trigger = "trackpad"`, "# autoprobed at boot"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in:\n%s", want, got)
			}
		}
		if strings.Count(got, "channel =") != 1 {
			t.Errorf("want exactly one channel line, got:\n%s", got)
		}
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("rewritten file no longer parses: %v", err)
		}
		if cfg.Channel != 1 {
			t.Errorf("channel = %d, want 1", cfg.Channel)
		}
		if len(cfg.Peers) != 1 {
			t.Errorf("peers lost: %+v", cfg.Peers)
		}
	})

	t.Run("missing key inserted before first table", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "c.toml")
		noKey := strings.Replace(src, "channel = -1 # autoprobed at boot\n", "", 1)
		if err := os.WriteFile(p, []byte(noKey), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := PersistChannel(p, 2); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("rewritten file no longer parses: %v", err)
		}
		if cfg.Channel != 2 {
			t.Errorf("channel = %d, want 2", cfg.Channel)
		}
		// must be top-level: before the [[peers]] table header
		b, _ := os.ReadFile(p)
		s := string(b)
		iCh := strings.Index(s, "channel =")
		iTab := strings.Index(s, "[[peers]]")
		if iCh > iTab {
			t.Errorf("channel inserted inside table section:\n%s", s)
		}
	})
}
