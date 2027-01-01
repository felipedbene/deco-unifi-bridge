package main

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
)

func TestHandleCmdLogsNameOnly(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	g := &gateway{name: "test-gw", runs: map[string]*pingRun{}}
	for _, tc := range []struct {
		name    string
		cmd     string
		payload string
		secret  string
	}{
		{
			name:    "get-support-file",
			cmd:     "get-support-file",
			payload: `{"cmd":"get-support-file","token":"SENTINEL-TOKEN","username":"SENTINEL-USER"}`,
			secret:  "SENTINEL-TOKEN",
		},
		{
			name:    "ping-test-start without destination",
			cmd:     "ping-test-start",
			payload: `{"cmd":"ping-test-start","destination":"","token":"SENTINEL-SECRET"}`,
			secret:  "SENTINEL-SECRET",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			g.handleCmd(context.Background(), tc.cmd, []byte(tc.payload))
			out := buf.String()
			if !strings.Contains(out, tc.cmd) {
				t.Errorf("log does not contain command name %q: %q", tc.cmd, out)
			}
			if strings.Contains(out, tc.secret) || strings.Contains(out, "SENTINEL") {
				t.Errorf("log leaked payload content: %q", out)
			}
		})
	}
}
