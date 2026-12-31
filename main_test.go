package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadState(t *testing.T) {
	dir := t.TempDir()

	if st := readState(filepath.Join(dir, "missing.json")); st != nil {
		t.Errorf("readState(missing) = %+v, want nil", st)
	}

	corrupt := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := readState(corrupt); st != nil {
		t.Errorf("readState(corrupt) = %+v, want nil", st)
	}

	valid := filepath.Join(dir, "deco.json")
	raw := `{
		"time": 1735600000,
		"seq": 42,
		"poll_ms": 310,
		"nodes": [
			{"mac": "aa:bb:cc:dd:ee:ff", "name": "Living Room", "ip": "192.168.1.2",
			 "online": true,
			 "clients": [{"mac": "11:22:33:44:55:66"}]}
		],
		"wlans": [{"ssid": "Home"}]
	}`
	if err := os.WriteFile(valid, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	st := readState(valid)
	if st == nil {
		t.Fatal("readState(valid) = nil")
	}
	if st.Time != 1735600000 {
		t.Errorf("Time = %d, want 1735600000", st.Time)
	}
	if st.Seq != 42 || st.PollMS != 310 {
		t.Errorf("Seq, PollMS = %d, %d, want 42, 310", st.Seq, st.PollMS)
	}
	if len(st.Nodes) != 1 || st.Nodes[0].Name != "Living Room" || !st.Nodes[0].Online {
		t.Errorf("Nodes = %+v, want one online node named Living Room", st.Nodes)
	}
	if len(st.Nodes[0].Clients) != 1 || st.Nodes[0].Clients[0].MAC != "11:22:33:44:55:66" {
		t.Errorf("Clients = %+v, want one client 11:22:33:44:55:66", st.Nodes[0].Clients)
	}
	if len(st.WLANs) != 1 {
		t.Errorf("WLANs = %+v, want one entry", st.WLANs)
	}
}

func TestTrackerNeedRefresh(t *testing.T) {
	const maxAge = 2 * time.Minute
	const base = int64(1735600000)
	t0 := time.Unix(base, 0)
	type step struct {
		name       string
		st         *meshState // nil = missing or unreadable file
		atSec      int        // seconds after t0
		want       bool
		wantWarned bool
	}
	for _, tt := range []struct {
		name  string
		steps []step
	}{
		{"seq-aware poller", []step{
			{"missing file refreshes", nil, 0, true, false},
			{"first snapshot refreshes", &meshState{Time: base, Seq: 1}, 1, true, false},
			{"unchanged seq skips", &meshState{Time: base, Seq: 1}, 2, false, false},
			{"unchanged seq skips even with a newer time", &meshState{Time: base + 5, Seq: 1}, 7, false, false},
			{"new seq refreshes", &meshState{Time: base + 10, Seq: 2}, 11, true, false},
			{"unchanged under the stuck threshold: quiet skip", &meshState{Time: base + 10, Seq: 2}, 100, false, false},
			{"stuck and stale: warns and refreshes", &meshState{Time: base + 10, Seq: 2}, 140, true, true},
			{"still stuck: warning stays raised, still refreshes", &meshState{Time: base + 10, Seq: 2}, 150, true, true},
			{"recovery clears the warning", &meshState{Time: base + 160, Seq: 3}, 160, true, false},
		}},
		{"old poller without seq falls back to time", []step{
			{"first snapshot refreshes", &meshState{Time: base}, 0, true, false},
			{"unchanged time skips", &meshState{Time: base}, 5, false, false},
			{"new time refreshes", &meshState{Time: base + 15}, 15, true, false},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var tr tracker
			for _, s := range tt.steps {
				got := tr.needRefresh(s.st, t0.Add(time.Duration(s.atSec)*time.Second), maxAge)
				if got != s.want {
					t.Errorf("%s: needRefresh = %t, want %t", s.name, got, s.want)
				}
				if tr.warned != s.wantWarned {
					t.Errorf("%s: warned = %t, want %t", s.name, tr.warned, s.wantWarned)
				}
			}
		})
	}
}
