package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestParseWriteOps(t *testing.T) {
	for _, tt := range []struct {
		raw  string
		want map[string]bool
	}{
		{"", map[string]bool{}},
		{" , ,", map[string]bool{}},
		{"block", map[string]bool{"block": true}},
		{"Block, LOCATE ,reboot", map[string]bool{"block": true, "locate": true, "reboot": true}},
		{"block,bogus,locate", map[string]bool{"block": true, "locate": true}},
		{"unknown", map[string]bool{}},
	} {
		if got := parseWriteOps(tt.raw); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("parseWriteOps(%q) = %v, want %v", tt.raw, got, tt.want)
		}
	}
}

func TestDropStale(t *testing.T) {
	dir := t.TempDir()
	w := &writes{dir: dir, ttl: 2 * time.Minute, locate: map[string]bool{}}
	now := time.Now().Unix()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	fresh := write("cmd-reboot-fresh-1.json", fmt.Sprintf(`{"op":"reboot","deco":"aa","time":%d}`, now))
	keep := []string{
		fresh,
		write("intent.json", `{}`),
		write("cmd-reboot-note.txt", "keep"),
	}
	remove := []string{
		write("cmd-reboot-old-1.json", fmt.Sprintf(`{"time":%d}`, now-121)),
		write("cmd-reboot-future-1.json", fmt.Sprintf(`{"time":%d}`, now+60)),
		write("cmd-reboot-timeless-1.json", `{"deco":"aa"}`),
		write("cmd-reboot-zero-1.json", `{"time":0}`),
		write("cmd-reboot-text-1.json", `{"time":"soon"}`),
		write("cmd-reboot-corrupt-1.json", `[]`),
	}
	w.dropStale()
	for _, path := range keep {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("dropStale removed %s: %v", filepath.Base(path), err)
		}
	}
	for _, path := range remove {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("dropStale kept %s (stat err: %v)", filepath.Base(path), err)
		}
	}
}

func TestQueueRebootSweepsOldCommands(t *testing.T) {
	dir := t.TempDir()
	w := &writes{dir: dir, ttl: 2 * time.Minute, ops: map[string]bool{"reboot": true}, locate: map[string]bool{}}
	old := filepath.Join(dir, "cmd-reboot-old-1.json")
	if err := os.WriteFile(old, []byte(`{"time":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w.queueReboot("aa:bb:cc:dd:ee:ff")
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("queueReboot left stale command behind (stat err: %v)", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	reboots := 0
	for _, e := range entries {
		if len(e.Name()) > 11 && e.Name()[:11] == "cmd-reboot-" {
			reboots++
		}
	}
	if reboots != 1 {
		t.Errorf("queued reboot files = %d, want 1", reboots)
	}
}
