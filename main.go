// Command bridge shows each Deco in a UniFi controller as an access point.
//
// It reads the JSON that poller.py writes and speaks the UniFi inform protocol
// for one emulated AP per Deco. Read-only by default: whatever UniFi pushes is
// logged and acknowledged, and nothing reaches a Deco. WRITE_OPS (block,
// locate, reboot) queues exactly those actions for the poller to apply.
package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	emu "oddparts.dev/unifi-emu"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dataDir := env("DATA_DIR", "/data")
	stateFile := env("STATE_FILE", filepath.Join(dataDir, "deco.json"))
	raw := os.Getenv("INFORM_URL")
	if raw == "" {
		log.Fatal("INFORM_URL is required, e.g. http://<controller IP>:8080/inform")
	}
	// The controller rejects informs that name it by hostname.
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	informURL, err := emu.ResolveInformURL(rctx, raw)
	cancel()
	if err != nil {
		log.Fatal(err)
	}
	pollSeconds, _ := strconv.Atoi(env("POLL_SECONDS", "15"))
	ops := parseWriteOps(os.Getenv("WRITE_OPS"))
	maxAge := max(2*time.Minute, 4*time.Duration(pollSeconds)*time.Second)
	b := &bridge{
		dataDir: dataDir, informURL: informURL, model: env("AP_MODEL", "U7PRO"),
		only:   strings.ToLower(os.Getenv("ONLY_DECO")),
		maxAge: maxAge,
		aps:    map[string]*ap{},
		w:      &writes{dir: dataDir, ops: ops, ttl: maxAge, locate: map[string]bool{}},
	}

	// Sweep stale reboot commands even when WRITE_OPS is empty: the poller
	// never drains the directory then.
	b.w.dropStale()

	if cmd := env("POLLER", "python /app/poller.py"); cmd != "none" {
		go supervise(ctx, strings.Fields(cmd))
	}
	if model := env("GATEWAY", "off"); !strings.EqualFold(model, "off") {
		if strings.EqualFold(model, "on") {
			model = "UXG"
		}
		g, err := newGateway(dataDir, informURL, strings.ToUpper(model))
		if err != nil {
			log.Fatal(err)
		}
		go g.run(ctx)
	}
	if len(ops) == 0 {
		log.Printf("read-only bridge to %s, posing as %s", informURL, b.model)
	} else {
		var names []string
		for o := range ops {
			names = append(names, o)
		}
		slices.Sort(names)
		log.Printf("bridge to %s, posing as %s; writes enabled: %s", informURL, b.model, strings.Join(names, ", "))
	}

	// Tick fast so a new snapshot reaches the APs within a second of the
	// poller writing it; the tracker skips the ticks that saw nothing new.
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var tr tracker
	for {
		b.w.dropStale()
		if st, now := readState(stateFile), time.Now(); tr.needRefresh(st, now, b.maxAge) {
			b.refresh(ctx, st, now)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pollerStuckAfter is how long the state file may sit unchanged, while still
// existing, before the bridge warns that the poller looks stuck. Before this
// warning a dead poller only surfaced as APs eventually going offline.
const pollerStuckAfter = 2 * time.Minute

// tracker decides whether a freshly read snapshot needs a full bridge refresh:
// it does when the snapshot advanced since the last read, and also when it is
// missing or old enough that the bridge must re-evaluate freshness and take
// the APs offline. Snapshots are told apart by seq; pollers that predate seq
// write 0, and their snapshots fall back to comparison by time.
type tracker struct {
	seq, time int64
	advanced  time.Time // when the file last carried a new snapshot
	warned    bool
}

func (tr *tracker) needRefresh(st *meshState, now time.Time, maxAge time.Duration) bool {
	if st == nil {
		return true // missing or unreadable: refresh handles staleness
	}
	changed := st.Seq != tr.seq
	if st.Seq == 0 {
		changed = st.Time != tr.time
	}
	if changed {
		tr.seq, tr.time, tr.advanced, tr.warned = st.Seq, st.Time, now, false
		return true
	}
	if !tr.warned && !tr.advanced.IsZero() && now.Sub(tr.advanced) > pollerStuckAfter {
		tr.warned = true
		log.Printf("poller stuck: state file exists but has not advanced in over %s", pollerStuckAfter)
	}
	// Unchanged and still fresh: nothing for the bridge to do. Once the data
	// outlives maxAge the bridge must run again to mark the APs offline.
	return now.Sub(time.Unix(st.Time, 0)) >= maxAge
}

func readState(path string) *meshState {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st meshState
	if err := json.Unmarshal(raw, &st); err != nil {
		log.Printf("bad state file: %v", err)
		return nil
	}
	return &st
}

// supervise keeps the poller running until ctx ends.
func supervise(ctx context.Context, argv []string) {
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		err := cmd.Run()
		if ctx.Err() != nil {
			return
		}
		log.Printf("poller exited (%v), restarting in 10s", err)
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
}
