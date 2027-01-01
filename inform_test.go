package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"oddparts.dev/unifi-emu/inform"
	"oddparts.dev/unifi-emu/informtest"
)

func newInformTestAP(t *testing.T, role, reply string) (*ap, string) {
	t.Helper()
	controller := informtest.New(t)
	if reply != "" {
		controller.Reply(informtest.JSON(reply))
	}
	dir := t.TempDir()
	w := &writes{
		dir:    dir,
		ops:    map[string]bool{"reboot": true},
		ttl:    2 * time.Minute,
		locate: map[string]bool{},
	}
	desc := inform.Descriptor{
		MAC: "02:00:00:00:00:02", Serial: "020000000002",
		Model: "U7PRO", Version: "7.0.0", IP: "192.0.2.11", Type: "uap",
	}
	a := &ap{
		name:    "Deco Test",
		mac:     desc.MAC,
		decoMAC: "aa:bb:cc:dd:ee:ff",
		session: inform.NewSession(desc, controller.URL(), time.Now()),
		http:    &http.Client{Timeout: 5 * time.Second},
		w:       w,
	}
	a.update(node{MAC: a.decoMAC, Role: role}, nil, time.Now())
	return a, dir
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func rebootFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "cmd-reboot-") && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	return names
}

func TestInformRebootRespectsRole(t *testing.T) {
	rebootReply := `{"_type":"cmd","cmd":"reboot"}`
	for _, tc := range []struct {
		name      string
		role      string
		wantFiles int
		wantLog   string
	}{
		{"master refused", "master", 0, `REFUSED for role "master"`},
		{"slave queued", "slave", 1, "queued for the Deco"},
		{"empty role refused", "", 0, `REFUSED for role ""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dir := newInformTestAP(t, tc.role, rebootReply)
			buf := captureLog(t)
			status, _, err := a.informOnce(context.Background())
			if err != nil {
				t.Fatalf("informOnce: %v", err)
			}
			if status != http.StatusOK {
				t.Fatalf("status = %d, want 200", status)
			}
			if files := rebootFiles(t, dir); len(files) != tc.wantFiles {
				t.Errorf("reboot files = %v, want %d", files, tc.wantFiles)
			}
			if !strings.Contains(buf.String(), tc.wantLog) {
				t.Errorf("log = %q, want %q", buf.String(), tc.wantLog)
			}
		})
	}
}

func TestInformUnknownCmdLogsNameOnly(t *testing.T) {
	a, _ := newInformTestAP(t, "slave",
		`{"_type":"cmd","cmd":"build-ssh-session","username":"SENTINEL-USER","password":"SENTINEL-PASS"}`)
	buf := captureLog(t)
	status, _, err := a.informOnce(context.Background())
	if err != nil {
		t.Fatalf("informOnce: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	out := buf.String()
	if !strings.Contains(out, "build-ssh-session") {
		t.Errorf("log does not contain command name: %q", out)
	}
	if strings.Contains(out, "SENTINEL") {
		t.Errorf("log leaked payload content: %q", out)
	}
}
