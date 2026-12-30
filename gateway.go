package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"oddparts.dev/unifi-emu/catalog"
	"oddparts.dev/unifi-emu/inform"
	"encoding/json"
	"fmt"
)

// gateway emulates one UniFi gateway, because the controller will only run a
// client ping test from a gateway. The pings are real ICMP echoes sent from
// wherever the bridge runs, and results return as pingtest-status events.
// GATEWAY=off (the default) leaves all of this out; never enable it on a site
// that has a real gateway, since UniFi allows only one per site.
type gateway struct {
	name, mac, ip string
	session       *inform.Session
	http          *http.Client

	mu        sync.Mutex
	runs      map[string]*pingRun // by destination address
	notifTurn bool
}

func newGateway(dataDir, informURL, model string) (*gateway, error) {
	profile, ok := catalog.Profile(model)
	if !ok || (profile.Type != "ugw" && profile.Type != "uxg") {
		return nil, fmt.Errorf("%q is not a known UniFi gateway model", model)
	}
	g := &gateway{
		name: "Deco Bridge Gateway", mac: derivedMAC("deco-bridge/gateway", "gw"),
		ip:   localIP(informURL),
		http: &http.Client{Timeout: 30 * time.Second},
		runs: map[string]*pingRun{},
	}
	path := filepath.Join(dataDir, "gw-"+strings.ReplaceAll(g.mac, ":", "")+".json")
	resume, err := loadSession(path)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	if resume != nil {
		resume.InformURL = informURL
	}
	g.session = inform.NewSessionWith(inform.Descriptor{
		MAC: g.mac, Serial: strings.ToUpper(strings.ReplaceAll(g.mac, ":", "")),
		Model: profile.Model, ModelDisplay: profile.ModelDisplay, Version: profile.Version,
		IP: g.ip, Hostname: g.name, Type: profile.Type,
		FWCaps: profile.FWCaps, HWCaps: profile.HWCaps, USGCaps: profile.USGCaps,
		UDAPIVersion: profile.UDAPIVersion, UDAPICaps: profile.UDAPICaps,
		Ports: profile.Ports,
	}, informURL, time.Now(), inform.SessionOptions{
		Payload: inform.PayloadFunc(g.fill), Resume: resume,
		OnChange: func(st inform.SessionState) error { return saveSession(path, st) },
	})
	log.Printf("%s: emulated %s %s (adopted: %t)", g.name, profile.ModelDisplay, g.mac, g.session.Adopted())
	return g, nil
}

// localIP is the address this process reaches the controller from; the pings
// to clients leave from the same place, so it is the honest one to report.
func localIP(informURL string) string {
	u, err := url.Parse(informURL)
	if err != nil {
		return ""
	}
	conn, err := net.Dial("udp", net.JoinHostPort(u.Hostname(), "80"))
	if err != nil {
		return ""
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

// fill reports every running ping test in one pingtest-status event.
func (g *gateway) fill(m map[string]any, now time.Time, st inform.SessionState) {
	if g.ip != "" {
		m["ip"] = g.ip
	}
	// Bit 1 of usg2_caps is the controller's supportsPingTest check (see
	// HANDOFF); claim only that, since it is the only usg2 feature honored.
	m["usg2_caps"] = 1
	if !st.Adopted {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.runs) == 0 {
		return
	}
	// A notif inform does not deliver queued commands, so every other inform
	// stays plain; otherwise a second ping-test-start waits out the test.
	g.notifTurn = !g.notifTurn
	if !g.notifTurn {
		return
	}
	var entries []map[string]any
	for addr, r := range g.runs {
		entries = append(entries, r.status())
		if r.finished() {
			delete(g.runs, addr)
		}
	}
	if len(entries) > 0 {
		// The controller routes a notif to its event handlers only when
		// notif_reason is exactly "event" (devmgr inform processor).
		m["inform_as_notif"] = true
		m["notif_reason"] = "event"
		m["notif_payload"] = map[string]any{
			"event_string":    "EVT_GW_PingtestStatus",
			"pingtest-status": entries,
		}
	}
}

func (g *gateway) run(ctx context.Context) {
	interval := 10 * time.Second
	last := 0
	for {
		status, next, err := g.informOnce(ctx)
		if next > 0 {
			interval = min(max(next, 2*time.Second), time.Minute)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: inform: %v", g.name, err)
		}
		if status != last && status != 0 {
			last = status
			hint := ""
			if status == http.StatusNotFound {
				hint = " (waiting for you to click Adopt)"
			}
			log.Printf("%s: controller answers HTTP %d%s", g.name, status, hint)
		}
		// The ping-test monitor declares a timeout after ~5s without a
		// status, and commands only reach a device on its next inform, so
		// the gateway always informs on a short leash — and a 1s one while
		// tests run, since only alternate informs carry status.
		wait := min(interval, 2*time.Second)
		g.mu.Lock()
		if len(g.runs) > 0 {
			wait = time.Second
		}
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (g *gateway) informOnce(ctx context.Context) (status int, next time.Duration, err error) {
	pkt, err := g.session.EncodeInform(time.Now())
	if err != nil {
		return 0, 0, err
	}
	key := g.session.AuthKey()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.session.InformURL(), bytes.NewReader(pkt))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/x-binary")
	resp, err := g.http.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || len(body) == 0 {
		return resp.StatusCode, 0, err
	}
	dec, err := inform.Decode(body, key)
	if err != nil {
		return resp.StatusCode, 0, fmt.Errorf("decode reply: %w", err)
	}
	for _, e := range g.session.Apply(time.Now(), dec.Payload) {
		switch e.Kind {
		case inform.EffectInterval:
			next = e.Interval
		case inform.EffectAdoptingViaSetAdopt, inform.EffectAdoptingViaMgmtCfg:
			log.Printf("%s: adopted", g.name)
		case inform.EffectFactoryReset:
			log.Printf("%s: removed from UniFi, back to pending", g.name)
		case inform.EffectStateSaveFailed, inform.EffectDecodeError:
			log.Printf("%s: %s", g.name, e.Text)
		case inform.EffectUnknownCmd:
			g.handleCmd(ctx, e.Text, dec.Payload)
		}
	}
	return resp.StatusCode, next, nil
}

func (g *gateway) handleCmd(ctx context.Context, cmd string, payload []byte) {
	// Observed shape (Network 10.6): {"cmd":"ping-test-start","destination":
	// "192.0.2.68","interval":1,"count":30,"packetSize":56,...}. One command
	// arrives for the client and one for its uplink AP.
	var c struct {
		Destination string  `json:"destination"`
		Interval    float64 `json:"interval"`
		Count       int     `json:"count"`
	}
	_ = json.Unmarshal(payload, &c)
	switch cmd {
	case "ping-test-start":
		if c.Destination == "" {
			log.Printf("%s: ping-test-start without destination: %.400s", g.name, payload)
			return
		}
		log.Printf("%s: pinging %s (%d pings, every %gs)", g.name, c.Destination, c.Count, c.Interval)
		interval := time.Duration(c.Interval * float64(time.Second))
		if interval <= 0 || interval > time.Minute {
			interval = time.Second
		}
		count := c.Count
		if count <= 0 || count > 300 {
			count = 30
		}
		g.mu.Lock()
		if old := g.runs[c.Destination]; old != nil {
			old.stop()
		}
		g.runs[c.Destination] = startPing(ctx, c.Destination, interval, count)
		g.mu.Unlock()
	case "ping-test-stop":
		log.Printf("%s: ping-test-stop %s", g.name, c.Destination)
		g.mu.Lock()
		for addr, r := range g.runs {
			if c.Destination == "" || addr == c.Destination {
				r.stop()
			}
		}
		g.mu.Unlock()
	default:
		log.Printf("%s: UniFi sent unhandled cmd %q: %.500s", g.name, cmd, payload)
	}
}

// pingRun pings one address until its count is done or it is stopped.
type pingRun struct {
	target   string
	interval time.Duration
	stop     context.CancelFunc

	mu            sync.Mutex
	tx, rx        int
	min, max, sum float64 // milliseconds
	lastOK        bool
	pending       []map[string]any // replies not yet reported
	done          bool
}

var pingReply = regexp.MustCompile(`ttl=([0-9]+) time=([0-9.]+) ms`)

func startPing(ctx context.Context, target string, interval time.Duration, count int) *pingRun {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	r := &pingRun{target: target, interval: interval, stop: cancel}
	go func() {
		defer cancel()
		t := time.NewTicker(interval)
		defer t.Stop()
		for i := 0; i < count; i++ {
			out, err := exec.CommandContext(ctx, "ping", "-n", "-c", "1", "-W", "2", target).Output()
			r.mu.Lock()
			if ctx.Err() != nil {
				r.done = true
				r.mu.Unlock()
				return
			}
			r.tx++
			reply := map[string]any{"status": "FAIL"}
			r.lastOK = false
			if m := pingReply.FindSubmatch(out); err == nil && m != nil {
				var ms float64
				var ttl int
				fmt.Sscanf(string(m[2]), "%f", &ms)
				fmt.Sscanf(string(m[1]), "%d", &ttl)
				r.rx++
				r.sum += ms
				r.lastOK = true
				if r.min == 0 || ms < r.min {
					r.min = ms
				}
				r.max = max(r.max, ms)
				reply = map[string]any{"status": "SUCCESS", "time": ms, "ttl": ttl}
			}
			r.pending = append(r.pending, reply)
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				r.mu.Lock()
				r.done = true
				r.mu.Unlock()
				return
			case <-t.C:
			}
		}
		r.mu.Lock()
		r.done = true
		r.mu.Unlock()
	}()
	return r
}

func (r *pingRun) finished() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.done && len(r.pending) == 0
}

// status is one entry of a pingtest-status event, in the field names the
// controller parses (address, timeAvg/timeMin/timeMax, transmittedCount,
// receivedCount, replies[].time/ttl, status SUCCESS|FAIL).
func (r *pingRun) status() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	avg := 0.0
	if r.rx > 0 {
		avg = r.sum / float64(r.rx)
	}
	replies := r.pending
	r.pending = nil
	entry := map[string]any{
		"address":          r.target,
		"timeAvg":          avg,
		"timeMin":          r.min,
		"timeMax":          r.max,
		"transmittedCount": r.tx,
		"receivedCount":    r.rx,
		"replies":          replies,
	}
	// Any reported status ends the test on the controller ("Stop updating
	// ping test ... due to <status>"), so it goes out only on the last word.
	if r.done {
		if r.rx > 0 {
			entry["status"] = "SUCCESS"
		} else {
			entry["status"] = "FAIL"
		}
	}
	return entry
}
