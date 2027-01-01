package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// writes hands UniFi-requested actions to the poller, which owns the only Deco
// session: desired state (block list, locate) goes in intent.json, one-shot
// reboots in cmd-reboot-*.json. Ops outside the WRITE_OPS allowlist are never
// queued, so an empty allowlist keeps the bridge read-only.
type writes struct {
	dir string
	ops map[string]bool
	ttl time.Duration

	mu      sync.Mutex
	blocked []string
	known   bool // a controller push has carried a block list
	locate  map[string]bool
}

func parseWriteOps(raw string) map[string]bool {
	ops := map[string]bool{}
	for _, o := range strings.Split(raw, ",") {
		o = strings.ToLower(strings.TrimSpace(o))
		switch o {
		case "":
		case "block", "locate", "reboot":
			ops[o] = true
		default:
			log.Printf("WRITE_OPS: unknown op %q ignored (known: block, locate, reboot)", o)
		}
	}
	return ops
}

func (w *writes) enabled(op string) bool { return w != nil && w.ops[op] }

func (w *writes) setBlocked(csv string) {
	macs := []string{}
	if csv != "" {
		macs = strings.Split(csv, ",")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.blocked, w.known = macs, true
	w.saveIntent()
}

func (w *writes) setLocate(deco string, on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.locate[deco] = on
	w.saveIntent()
}

// saveIntent writes intent.json; the caller holds mu. Without a known block
// list the key is left out, so the poller leaves the Deco's list alone.
func (w *writes) saveIntent() {
	m := map[string]any{"time": time.Now().Unix(), "locate": w.locate}
	if w.known {
		m["blocked"] = w.blocked
	}
	if err := writeFileAtomic(filepath.Join(w.dir, "intent.json"), m); err != nil {
		log.Printf("intent save: %v", err)
	}
}

func (w *writes) queueReboot(deco string) {
	w.dropStale()
	name := fmt.Sprintf("cmd-reboot-%s-%d.json", strings.ReplaceAll(deco, ":", ""), time.Now().UnixNano())
	err := writeFileAtomic(filepath.Join(w.dir, name), map[string]any{
		"op": "reboot", "deco": deco, "time": time.Now().Unix(),
	})
	if err != nil {
		log.Printf("reboot queue: %v", err)
	}
}

// dropStale removes queued reboot commands that are expired, malformed, or
// carry a future timestamp. Age is judged by the JSON time field, not mtime.
func (w *writes) dropStale() {
	if w == nil || w.dir == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	now := time.Now().Unix()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "cmd-reboot-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(w.dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("reboot sweep: read %s: %v", name, err)
			}
			continue
		}
		if !w.rebootFresh(raw, now) {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				log.Printf("reboot sweep: remove %s: %v", name, err)
			}
		}
	}
}

func (w *writes) rebootFresh(raw []byte, now int64) bool {
	var cmd map[string]any
	if err := json.Unmarshal(raw, &cmd); err != nil {
		return false
	}
	rawTime, ok := cmd["time"].(float64)
	if !ok || rawTime == 0 {
		return false
	}
	age := float64(now) - rawTime
	return age >= 0 && age <= w.ttl.Seconds()
}

func writeFileAtomic(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
