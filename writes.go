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
	name := fmt.Sprintf("cmd-reboot-%s-%d.json", strings.ReplaceAll(deco, ":", ""), time.Now().UnixNano())
	err := writeFileAtomic(filepath.Join(w.dir, name), map[string]any{
		"op": "reboot", "deco": deco, "time": time.Now().Unix(),
	})
	if err != nil {
		log.Printf("reboot queue: %v", err)
	}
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
