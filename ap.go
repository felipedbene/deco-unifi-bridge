package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"oddparts.dev/unifi-emu/catalog"
	"oddparts.dev/unifi-emu/inform"
)

type meshState struct {
	Time   int64  `json:"time"`
	Seq    int64  `json:"seq"`     // monotonic snapshot counter; 0 from older pollers
	PollMS int64  `json:"poll_ms"` // how long the poller took to gather the snapshot
	Nodes  []node `json:"nodes"`
	WLANs  []wlan `json:"wlans"`
}

type node struct {
	MAC     string   `json:"mac"`
	Name    string   `json:"name"`
	IP      string   `json:"ip"`
	Model   string   `json:"model"`
	Online  bool     `json:"online"`
	Clients []client `json:"clients"`
}

type client struct {
	MAC     string `json:"mac"`
	IP      string `json:"ip"`
	Name    string `json:"name"`
	Band    string `json:"band"`
	Wired   bool   `json:"wired"`
	Network string `json:"network"`
	Up      int64  `json:"up_kBps"`
	Down    int64  `json:"down_kBps"`
}

type wlan struct {
	Band    string `json:"band"`
	Kind    string `json:"kind"` // host, guest, iot
	SSID    string `json:"ssid"`
	Channel int    `json:"channel"`
	Width   string `json:"width"`
}

// bridge owns one emulated AP per Deco.
type bridge struct {
	dataDir, informURL, model, only string
	maxAge                          time.Duration
	aps                             map[string]*ap
	stale                           bool
	w                               *writes
}

// refresh hands new data to each AP. An AP informs only while its Deco is
// online and the data is fresh, so UniFi shows a dead Deco as offline instead
// of a healthy AP with old clients.
func (b *bridge) refresh(ctx context.Context, st *meshState, now time.Time) {
	fresh := st != nil && now.Sub(time.Unix(st.Time, 0)) < b.maxAge
	if fresh == b.stale {
		b.stale = !fresh
		if fresh {
			log.Print("Deco data is fresh, informing")
		} else {
			log.Print("Deco data is missing or stale, not informing")
		}
	}
	online := map[string]bool{}
	if fresh {
		for _, n := range st.Nodes {
			if n.MAC == "" || (b.only != "" && n.MAC != b.only) {
				continue
			}
			a := b.aps[n.MAC]
			if a == nil {
				var err error
				if a, err = b.newAP(n); err != nil {
					log.Printf("%s: %v", n.Name, err)
					continue
				}
				b.aps[n.MAC] = a
				go a.run(ctx)
			}
			online[n.MAC] = n.Online
			a.update(n, st.WLANs, time.Unix(st.Time, 0))
		}
	}
	for m, a := range b.aps {
		a.setOnline(online[m])
	}
}

// usageGrace is how long a client's usage record survives without the client
// appearing in a snapshot. A client absent from a single poll is usually a
// sampling artifact, not a disconnect; forgetting its record immediately made
// its return look like a reconnect in UniFi (uptime 0, counters reset).
const usageGrace = 2 * time.Minute

type usage struct {
	since    time.Time
	lastSeen time.Time
	tx, rx   int64
}

type ap struct {
	name, mac, decoMAC string
	session            *inform.Session
	http               *http.Client
	w                  *writes

	mu     sync.Mutex
	online bool
	node   node
	wlans  []wlan
	at     time.Time
	usage  map[string]*usage // per client MAC
	warned map[string]bool   // once-per-process warnings, by key

	// Running port totals. Summing client records per inform would dip
	// whenever a client's record expires: UniFi reads port counters as
	// monotonic and a dip charts as a counter reset.
	portTx, portRx int64
}

// derivedMAC gives each Deco a stable, locally administered identity. The
// Deco's own MAC can't be reused: UniFi already knows it as a client.
func derivedMAC(decoMAC, salt string) string {
	h := sha256.Sum256([]byte(decoMAC + "/" + salt))
	return net.HardwareAddr{0x02, 0xdc, h[0], h[1], h[2], h[3]}.String()
}

// derivedIP gives each emulated AP an address of its own, from a range reserved
// for benchmarks (198.18.0.0/15). Reporting the Deco's address raises an "IP
// Address Conflict" in UniFi, which also lists the Deco as a wired client.
func derivedIP(decoMAC string) string {
	h := sha256.Sum256([]byte(decoMAC + "/ip"))
	return fmt.Sprintf("198.18.%d.%d", h[0], 1+int(h[1])%254)
}

func (b *bridge) newAP(n node) (*ap, error) {
	profile, ok := catalog.Profile(b.model)
	if !ok || profile.Type != "uap" {
		return nil, fmt.Errorf("%q is not a known UniFi AP model", b.model)
	}
	a := &ap{
		name: n.Name, mac: derivedMAC(n.MAC, "ap"), decoMAC: n.MAC, w: b.w,
		usage: map[string]*usage{},
		http:  &http.Client{Timeout: 30 * time.Second},
	}
	path := filepath.Join(b.dataDir, "ap-"+strings.ReplaceAll(a.mac, ":", "")+".json")
	resume, err := loadSession(path)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	if resume != nil {
		resume.InformURL = b.informURL // the configured controller always wins
	}
	a.session = inform.NewSessionWith(inform.Descriptor{
		MAC: a.mac, Serial: strings.ToUpper(strings.ReplaceAll(a.mac, ":", "")),
		Model: b.model, ModelDisplay: profile.ModelDisplay, Version: profile.Version,
		IP: derivedIP(n.MAC), Hostname: n.Name, Type: "uap",
		FWCaps: inform.PlaceholderFWCaps, HWCaps: profile.HWCaps,
		Ports: profile.Ports, Radios: profile.Radios,
	}, b.informURL, time.Now(), inform.SessionOptions{
		Payload: inform.PayloadFunc(a.fill), Resume: resume,
		OnChange: func(st inform.SessionState) error { return saveSession(path, st) },
	})
	log.Printf("%s: emulated AP %s (adopted: %t)", a.name, a.mac, a.session.Adopted())
	return a, nil
}

func (a *ap) update(n node, wlans []wlan, at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !at.After(a.at) {
		return
	}
	// The Deco gives rates, not totals, so totals are rate x elapsed time.
	elapsed := int64(0)
	if !a.at.IsZero() {
		elapsed = int64(at.Sub(a.at).Seconds())
	}
	next := make(map[string]*usage, len(n.Clients))
	for _, c := range n.Clients {
		u := a.usage[c.MAC]
		if u == nil || at.Sub(u.lastSeen) > usageGrace {
			u = &usage{since: at}
		} else {
			u.tx += c.Down * 1000 * elapsed // AP to client
			u.rx += c.Up * 1000 * elapsed
			a.portRx += c.Down * 1000 * elapsed // AP -> clients arrived on the port
			a.portTx += c.Up * 1000 * elapsed   // clients -> LAN leaves on it
		}
		u.lastSeen = at
		next[c.MAC] = u
	}
	// Keep records of recently seen clients so a brief dropout doesn't reset
	// since or the counters (issue #6). The client still vanishes from the
	// reported sta_table — fill only walks n.Clients — and nothing accrues to
	// tx/rx while it is absent.
	for mac, u := range a.usage {
		if next[mac] == nil && at.Sub(u.lastSeen) <= usageGrace {
			next[mac] = u
		}
	}
	a.node, a.wlans, a.at, a.usage = n, wlans, at, next
}

func (a *ap) setOnline(v bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.online != v {
		log.Printf("%s: online=%t", a.name, v)
	}
	a.online = v
}

var (
	bandOfRadio = map[string]string{"ng": "2g", "na": "5g", "6e": "6g"}
	kindOfNet   = map[string]string{"guest": "guest", "iot": "iot"}
	protoOfBand = map[string]string{"2g": "ng", "5g": "na", "6g": "6e"}
)

// fill puts the Deco's radios, SSIDs and clients into one inform.
func (a *ap) fill(m map[string]any, now time.Time, st inform.SessionState) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m["ip"] = derivedIP(a.decoMAC)
	// The version stays the U7 Pro profile's. Reporting the Deco's real
	// firmware here looked nice but broke provisioning: the controller
	// derives radio capabilities from the version string, reprovisioned the
	// AP as legacy 802.11n without 6 GHz, and dropped its WLANs entirely
	// ("this AP is not broadcasting client-facing WiFi").
	if !st.Adopted {
		return
	}
	// The library invents CPU 1.5% / 128MB here. No real per-node source
	// exists (the master's real numbers are issue #10); absent beats made up.
	delete(m, "sys_stats")
	ids := wlanIDs(st.SystemCfg)
	radioName := map[string]string{}
	channel := map[string]int{}
	width := map[string]string{}
	for _, w := range a.wlans {
		if channel[w.Band] == 0 {
			channel[w.Band] = w.Channel
		}
		if width[w.Band] == "" {
			width[w.Band] = htWidth(w.Width)
		}
	}
	setChannel := func(row map[string]any, band string) {
		if channel[band] > 0 {
			row["channel"] = channel[band]
		}
	}
	served := servedBands(a.node.Model)
	// A radio the Deco's hardware lacks is dropped from the tables, not
	// reported idle: a BE23 has no 6 GHz radio to describe. Rows with an
	// unrecognized band stay, erring toward the profile.
	keepRow := func(band string) bool { return band == "" || served[band] }
	bandOfName := map[string]string{}
	if rows, ok := m["radio_table"].([]map[string]any); ok {
		kept := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			band := bandOfRadio[fmt.Sprint(r["radio"])]
			radioName[band] = fmt.Sprint(r["name"])
			bandOfName[radioName[band]] = band
			setChannel(r, band)
			if width[band] != "" {
				r["ht"] = width[band]
			}
			if keepRow(band) {
				kept = append(kept, r)
			}
		}
		m["radio_table"] = kept
	}

	for _, c := range a.node.Clients {
		if !c.Wired && c.Network == "mlo" && a.wlanOf(c) < 0 {
			a.warnOnce("mlo/"+c.MAC, "%s: MLO client %s: several %s SSIDs, cannot tell which; left unplaced",
				a.name, c.MAC, c.Band)
		}
	}
	vaps, count := []map[string]any{}, map[string]int{}
	for i, w := range a.wlans {
		if radioName[w.Band] == "" {
			continue // the emulated model has no such radio
		}
		if !served[w.Band] {
			continue // the Deco's hardware has no such radio (BE23: no 6 GHz)
		}
		stas := []map[string]any{}
		var tx, rx int64
		for _, c := range a.node.Clients {
			if c.Wired || c.Band != w.Band || a.wlanOf(c) != i {
				continue
			}
			u := a.usage[c.MAC]
			// No signal or link rate: the Deco doesn't report them, and
			// invented values would feed UniFi's alerts.
			stas = append(stas, map[string]any{
				"mac": c.MAC, "ip": c.IP, "hostname": c.Name,
				"uptime": int64(now.Sub(u.since).Seconds()), "authorized": true,
				"tx_bytes": u.tx, "rx_bytes": u.rx,
			})
			tx, rx = tx+u.tx, rx+u.rx
		}
		id := ids[w.SSID]
		if id == "" {
			id = "user"
			// Only once the controller has pushed some WLAN config: before
			// that every SSID is still unmatched and the warning is noise.
			if len(ids) > 0 {
				a.warnOnce("ssid/"+w.SSID,
					"%s: Deco SSID %q has no UniFi WiFi network of that exact name; its clients may be dropped",
					a.name, w.SSID)
			}
		}
		vaps = append(vaps, map[string]any{
			"name": fmt.Sprintf("wlan%d", i), "essid": w.SSID, "id": id,
			"bssid": derivedMAC(a.node.MAC, fmt.Sprintf("%s/%s/%s", w.Band, w.Kind, w.SSID)),
			"radio": protoOfBand[w.Band], "radio_name": radioName[w.Band],
			"channel": channel[w.Band], "up": true, "usage": "user",
			"is_guest": false, "num_sta": len(stas), "sta_table": stas,
			"tx_bytes": tx, "rx_bytes": rx,
		})
		count[w.Band] += len(stas)
	}
	if rows, ok := m["radio_table_stats"].([]map[string]any); ok {
		kept := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			band := bandOfName[fmt.Sprint(r["name"])]
			setChannel(r, band)
			r["num_sta"] = count[band]
			// The Deco measures neither noise nor channel utilization;
			// the library's -95 dBm / 0% were inventions.
			for _, k := range []string{"noise", "cu_self_tx", "cu_self_rx", "cu_total"} {
				delete(r, k)
			}
			if keepRow(band) {
				kept = append(kept, r)
			}
		}
		m["radio_table_stats"] = kept
	}
	m["vap_table"] = vaps

	// The wired port: its speed follows the profile's media (the library
	// hardcodes 1000 even on a 2.5GbE port), and its counters aggregate
	// the clients' traffic — every byte a client sends or receives
	// crosses this port. Estimates (rate x time), like the per-client
	// totals, but monotonic for the life of the process.
	if rows, ok := m["port_table"].([]map[string]any); ok {
		for _, r := range rows {
			if speed := mediaSpeed(fmt.Sprint(r["media"])); speed > 0 {
				r["speed"] = speed
			}
			r["rx_bytes"], r["tx_bytes"] = a.portRx, a.portTx
		}
	}
}

// mediaSpeed is the link speed a port of that media runs at, matching the
// controller's own media names. 0 keeps whatever the library reported.
func mediaSpeed(media string) int {
	switch media {
	case "GE":
		return 1000
	case "2.5GbE":
		return 2500
	case "10GbE", "SFP+":
		return 10000
	default:
		return 0
	}
}

// servedBands is which bands the Deco model's hardware has. The emulated U7
// Pro is tri-band, but a BE23 is dual-band: reporting a 6 GHz radio and SSID
// for it was invented. Unknown models keep all bands, matching the mesh-wide
// SSID list the poller reports.
func servedBands(model string) map[string]bool {
	bands := map[string]bool{"2g": true, "5g": true, "6g": true}
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(model)), "BE23") {
		delete(bands, "6g")
	}
	return bands
}

// htWidth turns the Deco's channel width ("HT160") into UniFi's ht ("160").
// Anything that isn't HT followed by digits gives "", which keeps the
// profile's default: a made-up width is the firmware-version trap again.
func htWidth(w string) string {
	digits := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(w)), "HT")
	if digits == "" || strings.TrimLeft(digits, "0123456789") != "" {
		return ""
	}
	return digits
}

// wlanOf is the index of the WLAN client c is on, -1 for unknowable: the
// client's network kind if that has an SSID on its band, else the band's
// first SSID. An MLO client reports interface "mlo" instead of its network,
// so it is placed only when its band has a single SSID; guessing among
// several put MLO clients on the wrong SSID (issue #8).
func (a *ap) wlanOf(c client) int {
	if c.Network == "mlo" {
		only := -1
		for j, w := range a.wlans {
			if w.Band != c.Band {
				continue
			}
			if only >= 0 {
				return -1
			}
			only = j
		}
		return only
	}
	want := kindOfNet[c.Network]
	if want == "" {
		want = "host"
	}
	first := -1
	for j, w := range a.wlans {
		if w.Band != c.Band {
			continue
		}
		if w.Kind == want {
			return j
		}
		if first < 0 {
			first = j
		}
	}
	return first
}

// warnOnce logs once per key for the life of the process; the caller holds
// a.mu. Inform-driven warnings would otherwise repeat every interval.
func (a *ap) warnOnce(key, format string, args ...any) {
	if a.warned == nil {
		a.warned = map[string]bool{}
	}
	if !a.warned[key] {
		a.warned[key] = true
		log.Printf(format, args...)
	}
}

// wlanIDs maps SSID to UniFi's WLAN id, from the config the controller pushed.
func wlanIDs(cfg string) map[string]string {
	ssid, id := map[string]string{}, map[string]string{}
	for _, line := range strings.Split(cfg, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		p := strings.Split(k, ".")
		if !ok || len(p) != 3 || p[0] != "wireless" {
			continue
		}
		switch p[2] {
		case "ssid":
			ssid[p[1]] = v
		case "id":
			id[p[1]] = v
		}
	}
	out := map[string]string{}
	for n, s := range ssid {
		if id[n] != "" {
			out[s] = id[n]
		}
	}
	return out
}

// informRetryDelay is how soon a failed inform is retried, once, before the
// loop falls back to the controller-dictated interval.
const informRetryDelay = 2 * time.Second

func (a *ap) run(ctx context.Context) {
	interval := 10 * time.Second
	last := 0
	var dictated time.Duration
	for {
		a.mu.Lock()
		online := a.online
		a.mu.Unlock()
		if online {
			status, next, err := a.informOnce(ctx)
			if err != nil && ctx.Err() == nil {
				// One quick retry: at production intervals a single failed
				// inform would otherwise sit out the whole interval and could
				// blow the controller's disconnect deadline (last inform +
				// interval + slack).
				log.Printf("%s: inform: %v (retrying in %s)", a.name, err, informRetryDelay)
				select {
				case <-ctx.Done():
					return
				case <-time.After(informRetryDelay):
				}
				status, next, err = a.informOnce(ctx)
			}
			if next > 0 {
				// Log changes only: the controller repeats the same interval
				// in every reply, but what it picks in production is the
				// evidence the freshness plan (#5) needs.
				if next != dictated {
					dictated = next
					log.Printf("%s: controller inform interval %ds", a.name, int(next/time.Second))
				}
				interval = min(max(next, 2*time.Second), time.Minute)
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("%s: inform retry: %v", a.name, err)
			}
			if status != last && status != 0 {
				last = status
				hint := ""
				if status == http.StatusNotFound {
					hint = " (waiting for you to click Adopt)"
				}
				log.Printf("%s: controller answers HTTP %d%s", a.name, status, hint)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func (a *ap) informOnce(ctx context.Context) (status int, next time.Duration, err error) {
	pkt, err := a.session.EncodeInform(time.Now())
	if err != nil {
		return 0, 0, err
	}
	key := a.session.AuthKey()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.session.InformURL(), bytes.NewReader(pkt))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/x-binary")
	resp, err := a.http.Do(req)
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
	for _, e := range a.session.Apply(time.Now(), dec.Payload) {
		switch e.Kind {
		case inform.EffectInterval:
			next = e.Interval
		case inform.EffectAdoptingViaSetAdopt, inform.EffectAdoptingViaMgmtCfg:
			log.Printf("%s: adopted", a.name)
		case inform.EffectFactoryReset:
			log.Printf("%s: removed from UniFi, back to pending", a.name)
		case inform.EffectRebooted:
			if a.w.enabled("reboot") {
				a.w.queueReboot(a.decoMAC)
				log.Printf("%s: UniFi asked for a reboot; queued for the Deco", a.name)
			} else {
				log.Printf("%s: UniFi asked for a reboot; acknowledged, NOT done (WRITE_OPS=reboot enables it)", a.name)
			}
		case inform.EffectLocate:
			if a.w.enabled("locate") {
				a.w.setLocate(a.decoMAC, e.Text == "on")
				log.Printf("%s: locate %s; queued as mesh-wide LED toggle", a.name, e.Text)
			} else {
				log.Printf("%s: UniFi asked to locate; acknowledged, NOT done (WRITE_OPS=locate enables it)", a.name)
			}
		case inform.EffectBlockedSTA:
			if a.w.enabled("block") {
				a.w.setBlocked(e.Text)
				log.Printf("%s: UniFi block list now [%s]; queued for the Deco", a.name, e.Text)
			} else {
				log.Printf("%s: UniFi changed the block list; acknowledged, NOT done (WRITE_OPS=block enables it)", a.name)
			}
		case inform.EffectUpgraded:
			log.Printf("%s: UniFi asked for a firmware upgrade; acknowledged, NOT done on the Deco", a.name)
		case inform.EffectStateSaveFailed, inform.EffectDecodeError:
			log.Printf("%s: %s", a.name, e.Text)
		case inform.EffectUnknownCmd:
			// Payload included so new commands can be reverse-engineered; a
			// cmd never carries keys or passwords (those come via setparam).
			log.Printf("%s: UniFi sent unhandled cmd %q: %.500s", a.name, e.Text, dec.Payload)
		}
	}
	var pushed struct {
		SystemCfg string `json:"system_cfg"`
	}
	if json.Unmarshal(dec.Payload, &pushed) == nil && pushed.SystemCfg != "" {
		log.Printf("%s: UniFi pushed settings; acknowledged, NOT applied to the Deco", a.name)
	}
	return resp.StatusCode, next, nil
}

func loadSession(path string) (*inform.SessionState, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st inform.SessionState
	return &st, json.Unmarshal(raw, &st)
}

func saveSession(path string, st inform.SessionState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
