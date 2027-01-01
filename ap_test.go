package main

import (
	"bytes"
	"log"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"oddparts.dev/unifi-emu/inform"
)

func TestUpdateUsageGrace(t *testing.T) {
	const mac = "11:22:33:44:55:66"
	t0 := time.Unix(1735600000, 0)
	type step struct {
		sec     int // seconds after t0
		present bool
	}
	for _, tt := range []struct {
		name           string
		steps          []step
		wantSinceSec   int
		wantTx, wantRx int64
	}{
		{
			// 15s of accumulation per present-after-present update (down 3,
			// up 2 kB/s); the absent snapshot at 30s must add nothing.
			name:         "absent one snapshot keeps since and counters",
			steps:        []step{{0, true}, {15, true}, {30, false}, {45, true}},
			wantSinceSec: 0,
			wantTx:       2 * 3 * 1000 * 15,
			wantRx:       2 * 2 * 1000 * 15,
		},
		{
			name:         "return after the grace period starts fresh",
			steps:        []step{{0, true}, {15, false}, {140, true}},
			wantSinceSec: 140,
		},
		{
			name:         "record dropped at a snapshot past the grace period",
			steps:        []step{{0, true}, {15, false}, {140, false}, {150, true}},
			wantSinceSec: 150,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := &ap{usage: map[string]*usage{}}
			for _, s := range tt.steps {
				n := node{MAC: "aa:bb:cc:dd:ee:ff"}
				if s.present {
					n.Clients = []client{{MAC: mac, Band: "5g", Up: 2, Down: 3}}
				}
				a.update(n, nil, t0.Add(time.Duration(s.sec)*time.Second))
				if !s.present && len(a.node.Clients) != 0 {
					t.Fatalf("after absent snapshot at %ds, node still lists clients: %+v", s.sec, a.node.Clients)
				}
			}
			u := a.usage[mac]
			if u == nil {
				t.Fatal("no usage record after the final (present) snapshot")
			}
			if want := t0.Add(time.Duration(tt.wantSinceSec) * time.Second); !u.since.Equal(want) {
				t.Errorf("since = %v, want %v (t0+%ds)", u.since, want, tt.wantSinceSec)
			}
			if u.tx != tt.wantTx || u.rx != tt.wantRx {
				t.Errorf("tx, rx = %d, %d, want %d, %d", u.tx, u.rx, tt.wantTx, tt.wantRx)
			}
		})
	}
}

// fillAP builds an ap around one node and calls fill the way the inform
// library would, over the library's default uap tables.
func fillAP(t *testing.T, n node, wlans []wlan) (*ap, map[string]any) {
	t.Helper()
	a := &ap{name: n.Name, decoMAC: n.MAC, usage: map[string]*usage{}}
	a.update(n, wlans, time.Unix(1735600000, 0))
	m := map[string]any{
		"radio_table": []map[string]any{
			{"name": "wifi-ng", "radio": "ng", "channel": 1, "ht": "20"},
			{"name": "wifi-na", "radio": "na", "channel": 36, "ht": "40"},
			{"name": "wifi-6e", "radio": "6e", "channel": 5, "ht": "80"},
		},
		"radio_table_stats": []map[string]any{
			{"name": "wifi-ng", "channel": 1, "cu_self_tx": 0, "cu_self_rx": 0, "cu_total": 0, "num_sta": 0, "noise": -95},
			{"name": "wifi-na", "channel": 36, "cu_self_tx": 0, "cu_self_rx": 0, "cu_total": 0, "num_sta": 0, "noise": -95},
			{"name": "wifi-6e", "channel": 5, "cu_self_tx": 0, "cu_self_rx": 0, "cu_total": 0, "num_sta": 0, "noise": -95},
		},
		"port_table": []map[string]any{
			{"ifname": "eth0", "media": "2.5GbE", "up": true, "speed": 1000, "rx_bytes": 0, "tx_bytes": 0},
		},
		"sys_stats": map[string]any{"cpu": 1.5, "mem_total": 134217728},
	}
	a.fill(m, time.Unix(1735600060, 0), inform.SessionState{Adopted: true})
	return a, m
}

func radioRow(t *testing.T, m map[string]any, table, name string) map[string]any {
	t.Helper()
	rows, ok := m[table].([]map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want []map[string]any", table, m[table])
	}
	for _, r := range rows {
		if r["name"] == name {
			return r
		}
	}
	return nil
}

func TestHTWidth(t *testing.T) {
	for in, want := range map[string]string{
		"HT160": "160", "HT20": "20", "ht80": "80", " HT320 ": "320",
		"": "", "auto": "", "HT": "", "HTabc": "", "160MHz": "",
	} {
		if got := htWidth(in); got != want {
			t.Errorf("htWidth(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFillReportsRealChannelWidth(t *testing.T) {
	_, m := fillAP(t, node{MAC: "aa:bb:cc:dd:ee:ff", Name: "Deco"}, []wlan{
		{Band: "5g", Kind: "host", SSID: "Home", Channel: 44, Width: "HT160"},
		{Band: "2g", Kind: "iot", SSID: "IoT", Channel: 6, Width: ""},
	})
	if got := radioRow(t, m, "radio_table", "wifi-na")["ht"]; got != "160" {
		t.Errorf("5g ht = %v, want 160 from the mesh", got)
	}
	// No width reported for 2.4 GHz: the profile default must survive.
	if got := radioRow(t, m, "radio_table", "wifi-ng")["ht"]; got != "20" {
		t.Errorf("2g ht = %v, want the profile's 20", got)
	}
}

func TestFillOmitsInventedSysStats(t *testing.T) {
	_, m := fillAP(t, node{MAC: "aa:bb:cc:dd:ee:ff", Name: "Deco"}, nil)
	if _, ok := m["sys_stats"]; ok {
		t.Errorf("sys_stats still present: %v", m["sys_stats"])
	}
}

func TestFillPortTableIsReal(t *testing.T) {
	n := node{MAC: "aa:bb:cc:dd:ee:ff", Name: "Deco", Clients: []client{
		{MAC: "11:11:11:11:11:11", Band: "5g", Up: 2, Down: 3},
		{MAC: "22:22:22:22:22:22", Wired: true, Up: 5, Down: 7},
	}}
	wl := []wlan{{Band: "5g", Kind: "host", SSID: "Home", Channel: 44}}
	a := &ap{name: n.Name, decoMAC: n.MAC, usage: map[string]*usage{}}
	t0 := time.Unix(1735600000, 0)
	a.update(n, wl, t0)
	a.update(n, wl, t0.Add(10*time.Second)) // 10s of accumulation
	port := func() map[string]any {
		m := map[string]any{"port_table": []map[string]any{
			{"ifname": "eth0", "media": "2.5GbE", "speed": 1000, "rx_bytes": 0, "tx_bytes": 0},
		}}
		a.fill(m, t0.Add(20*time.Second), inform.SessionState{Adopted: true})
		return m["port_table"].([]map[string]any)[0]
	}
	p := port()
	if p["speed"] != 2500 {
		t.Errorf("speed = %v, want 2500 for 2.5GbE media", p["speed"])
	}
	// Down (AP->client) arrives on the port; up leaves on it. 10s at
	// (3+7) down and (2+5) up kB/s.
	wantRx, wantTx := int64((3+7)*1000*10), int64((2+5)*1000*10)
	if p["rx_bytes"] != wantRx || p["tx_bytes"] != wantTx {
		t.Errorf("port rx, tx = %v, %v, want %d, %d", p["rx_bytes"], p["tx_bytes"], wantRx, wantTx)
	}
	// A client absent from one snapshot must not dent the counters: UniFi
	// reads them as monotonic and a dip charts as a counter reset.
	a.update(node{MAC: n.MAC, Name: n.Name, Clients: n.Clients[:1]}, wl, t0.Add(20*time.Second))
	p = port()
	if p["rx_bytes"].(int64) < wantRx || p["tx_bytes"].(int64) < wantTx {
		t.Errorf("counters dipped after a dropout: rx %v tx %v, floor %d %d",
			p["rx_bytes"], p["tx_bytes"], wantRx, wantTx)
	}
}

func TestFillBE23BroadcastsNo6GHz(t *testing.T) {
	wlans := []wlan{
		{Band: "5g", Kind: "host", SSID: "Home", Channel: 44},
		{Band: "6g", Kind: "host", SSID: "Home", Channel: 37},
	}
	_, m := fillAP(t, node{MAC: "aa:bb:cc:dd:ee:ff", Name: "Deco", Model: "BE23"}, wlans)
	for _, v := range m["vap_table"].([]map[string]any) {
		if v["radio"] == "6e" {
			t.Errorf("BE23 broadcasts a 6 GHz vap: %v", v)
		}
	}
	// A BE63 (tri-band) keeps its 6 GHz vap.
	_, m = fillAP(t, node{MAC: "aa:bb:cc:dd:ee:f0", Name: "Deco", Model: "BE63"}, wlans)
	found := false
	for _, v := range m["vap_table"].([]map[string]any) {
		found = found || v["radio"] == "6e"
	}
	if !found {
		t.Error("BE63 lost its 6 GHz vap")
	}
}

func TestFillBE23HasNo6GHzRadioRows(t *testing.T) {
	_, m := fillAP(t, node{MAC: "aa:bb:cc:dd:ee:ff", Name: "Deco", Model: "BE23"}, nil)
	for _, table := range []string{"radio_table", "radio_table_stats"} {
		if row := radioRow(t, m, table, "wifi-6e"); row != nil {
			t.Errorf("BE23 %s still has a 6 GHz row: %v", table, row)
		}
		if rows := m[table].([]map[string]any); len(rows) != 2 {
			t.Errorf("BE23 %s has %d rows, want 2 (ng, na)", table, len(rows))
		}
	}
	// The tri-band BE63 keeps all three.
	_, m = fillAP(t, node{MAC: "aa:bb:cc:dd:ee:f0", Name: "Deco", Model: "BE63"}, nil)
	for _, table := range []string{"radio_table", "radio_table_stats"} {
		if row := radioRow(t, m, table, "wifi-6e"); row == nil {
			t.Errorf("BE63 lost its 6 GHz row in %s", table)
		}
	}
}

func TestFillDropsInventedRadioStats(t *testing.T) {
	_, m := fillAP(t, node{MAC: "aa:bb:cc:dd:ee:ff", Name: "Deco"}, nil)
	for _, r := range m["radio_table_stats"].([]map[string]any) {
		for _, k := range []string{"noise", "cu_self_tx", "cu_self_rx", "cu_total"} {
			if v, ok := r[k]; ok {
				t.Errorf("radio %v still reports invented %s = %v", r["name"], k, v)
			}
		}
		if _, ok := r["num_sta"]; !ok {
			t.Errorf("radio %v lost num_sta", r["name"])
		}
	}
}

func TestWlanOf(t *testing.T) {
	a := &ap{wlans: []wlan{
		{Band: "2g", Kind: "iot", SSID: "IoT"},      // 0: only 2g SSID
		{Band: "5g", Kind: "host", SSID: "Home"},    // 1
		{Band: "5g", Kind: "iot", SSID: "IoT"},      // 2
		{Band: "6g", Kind: "host", SSID: "Home"},    // 3: only 6g SSID
	}}
	for _, tt := range []struct {
		name string
		c    client
		want int
	}{
		{"host kind", client{Band: "5g", Network: "main"}, 1},
		{"iot kind", client{Band: "5g", Network: "iot"}, 2},
		{"no host on band falls back to first", client{Band: "2g", Network: "main"}, 0},
		{"guest without a guest SSID falls back to the band's first", client{Band: "5g", Network: "guest"}, 1},
		{"mlo on a one-SSID band", client{Band: "6g", Network: "mlo"}, 3},
		{"mlo ambiguous stays unplaced", client{Band: "5g", Network: "mlo"}, -1},
		{"no wlans for the band", client{Band: "7g", Network: "main"}, -1},
	} {
		if got := a.wlanOf(tt.c); got != tt.want {
			t.Errorf("%s: wlanOf(%+v) = %d, want %d", tt.name, tt.c, got, tt.want)
		}
	}
}

func TestFillLeavesAmbiguousMLOClientUnplaced(t *testing.T) {
	n := node{MAC: "aa:bb:cc:dd:ee:ff", Name: "Deco", Clients: []client{
		{MAC: "11:11:11:11:11:11", Band: "5g", Network: "mlo"},
		{MAC: "22:22:22:22:22:22", Band: "6g", Network: "mlo"},
	}}
	_, m := fillAP(t, n, []wlan{
		{Band: "5g", Kind: "host", SSID: "Home", Channel: 44},
		{Band: "5g", Kind: "iot", SSID: "IoT", Channel: 44},
		{Band: "6g", Kind: "host", SSID: "Home", Channel: 37},
	})
	var placed []string
	for _, v := range m["vap_table"].([]map[string]any) {
		for _, s := range v["sta_table"].([]map[string]any) {
			placed = append(placed, s["mac"].(string))
		}
	}
	if !reflect.DeepEqual(placed, []string{"22:22:22:22:22:22"}) {
		t.Errorf("placed = %v, want only the 6g MLO client (5g is ambiguous)", placed)
	}
}

func TestFillWarnsOnceOnUnmatchedSSID(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	a := &ap{name: "Deco", decoMAC: "aa:bb:cc:dd:ee:ff", usage: map[string]*usage{}}
	a.update(node{MAC: "aa:bb:cc:dd:ee:ff"}, []wlan{
		{Band: "5g", Kind: "host", SSID: "Home", Channel: 44},
		{Band: "5g", Kind: "iot", SSID: "Orphan", Channel: 44},
	}, time.Unix(1735600000, 0))
	cfg := "wireless.1.ssid=Home\nwireless.1.id=abc123"
	m := func() map[string]any {
		return map[string]any{"radio_table": []map[string]any{{"name": "wifi-na", "radio": "na", "channel": 36}}}
	}

	// Before any pushed config: no warning, everything is unmatched anyway.
	a.fill(m(), time.Now(), inform.SessionState{Adopted: true})
	if buf.Len() > 0 {
		t.Errorf("warned before the controller pushed config: %q", buf.String())
	}
	// With config: warn about Orphan, once across two informs.
	a.fill(m(), time.Now(), inform.SessionState{Adopted: true, SystemCfg: cfg})
	a.fill(m(), time.Now(), inform.SessionState{Adopted: true, SystemCfg: cfg})
	out := buf.String()
	if !strings.Contains(out, `"Orphan"`) || strings.Contains(out, `"Home"`) {
		t.Errorf("warning = %q, want Orphan only", out)
	}
	if strings.Count(out, "Orphan") != 1 {
		t.Errorf("warned %d times, want once: %q", strings.Count(out, "Orphan"), out)
	}
}

func TestDerivedMAC(t *testing.T) {
	for _, tt := range []struct {
		decoMAC, salt, want string
	}{
		{"aa:bb:cc:dd:ee:ff", "ap", "02:dc:e6:64:f9:6d"},
		{"aa:bb:cc:dd:ee:ff", "gw", "02:dc:f4:2e:5b:a2"},
		{"11:22:33:44:55:66", "ap", "02:dc:e2:a6:6c:8f"},
	} {
		got := derivedMAC(tt.decoMAC, tt.salt)
		if got != tt.want {
			t.Errorf("derivedMAC(%q, %q) = %q, want %q", tt.decoMAC, tt.salt, got, tt.want)
		}
		hw, err := net.ParseMAC(got)
		if err != nil {
			t.Fatalf("derivedMAC(%q, %q) = %q: %v", tt.decoMAC, tt.salt, got, err)
		}
		if hw[0]&0x02 == 0 {
			t.Errorf("derivedMAC(%q, %q) = %q is not locally administered", tt.decoMAC, tt.salt, got)
		}
		if hw[0]&0x01 != 0 {
			t.Errorf("derivedMAC(%q, %q) = %q is a multicast address", tt.decoMAC, tt.salt, got)
		}
	}
}

func TestDerivedIP(t *testing.T) {
	for _, tt := range []struct{ decoMAC, want string }{
		{"aa:bb:cc:dd:ee:ff", "198.18.55.117"},
		{"11:22:33:44:55:66", "198.18.139.30"},
	} {
		if got := derivedIP(tt.decoMAC); got != tt.want {
			t.Errorf("derivedIP(%q) = %q, want %q", tt.decoMAC, got, tt.want)
		}
	}
	// Any MAC must land in 198.18.0.0/16 with a last octet of 1..254.
	for _, mac := range []string{"00:00:00:00:00:00", "ff:ff:ff:ff:ff:ff", "de:ad:be:ef:00:01"} {
		ip := net.ParseIP(derivedIP(mac)).To4()
		if ip == nil {
			t.Fatalf("derivedIP(%q) = %q is not an IPv4 address", mac, derivedIP(mac))
		}
		if ip[0] != 198 || ip[1] != 18 {
			t.Errorf("derivedIP(%q) = %s is outside 198.18.0.0/16", mac, ip)
		}
		if ip[3] < 1 || ip[3] > 254 {
			t.Errorf("derivedIP(%q) = %s has host octet %d, want 1..254", mac, ip, ip[3])
		}
	}
}

func TestWlanIDs(t *testing.T) {
	cfg := strings.Join([]string{
		"wireless.1.ssid=Home",
		"wireless.1.id=abc123",
		"  wireless.2.ssid=Guest  ", // surrounding spaces are trimmed
		"wireless.2.id=def456",
		"wireless.3.ssid=NoID", // no matching id line
		"wireless.4.id=orphan", // no matching ssid line
		"wireless.malformed",   // no "="
		"radio.1.channel=36",   // not wireless.*
		"wireless.5=flat",      // not three dot-separated parts
		"",
	}, "\n")
	want := map[string]string{"Home": "abc123", "Guest": "def456"}
	if got := wlanIDs(cfg); !reflect.DeepEqual(got, want) {
		t.Errorf("wlanIDs = %v, want %v", got, want)
	}
	if got := wlanIDs(""); len(got) != 0 {
		t.Errorf("wlanIDs(\"\") = %v, want empty", got)
	}
}

func TestSessionRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ap.json")

	// A missing file is a fresh start, not an error.
	st, err := loadSession(path)
	if st != nil || err != nil {
		t.Fatalf("loadSession(missing) = %v, %v, want nil, nil", st, err)
	}

	in := inform.SessionState{
		Key:        "00112233445566778899aabbccddeeff",
		CfgVersion: "abcdef12",
		Adopted:    true,
		UseAESGCM:  true,
		InformURL:  "http://controller:8080/inform",
		BlockedSTA: []string{"aa:aa:aa:aa:aa:aa"},
	}
	if err := saveSession(path, in); err != nil {
		t.Fatalf("saveSession: %v", err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("saveSession left %s.tmp behind", path)
	}
	out, err := loadSession(path)
	if err != nil {
		t.Fatalf("loadSession: %v", err)
	}
	if out == nil || !reflect.DeepEqual(*out, in) {
		t.Errorf("round trip = %+v, want %+v", out, in)
	}

	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSession(path); err == nil {
		t.Error("loadSession(corrupt) returned no error")
	}
}
