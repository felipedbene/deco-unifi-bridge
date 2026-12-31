package main

import (
	"os"
	"path/filepath"
	"testing"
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
