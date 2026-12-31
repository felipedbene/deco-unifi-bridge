package main

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"oddparts.dev/unifi-emu/inform"
)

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
