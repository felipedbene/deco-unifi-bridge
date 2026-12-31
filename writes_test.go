package main

import (
	"reflect"
	"testing"
)

func TestParseWriteOps(t *testing.T) {
	for _, tt := range []struct {
		raw  string
		want map[string]bool
	}{
		{"", map[string]bool{}},
		{" , ,", map[string]bool{}},
		{"block", map[string]bool{"block": true}},
		{"Block, LOCATE ,reboot", map[string]bool{"block": true, "locate": true, "reboot": true}},
		{"block,bogus,locate", map[string]bool{"block": true, "locate": true}},
		{"unknown", map[string]bool{}},
	} {
		if got := parseWriteOps(tt.raw); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("parseWriteOps(%q) = %v, want %v", tt.raw, got, tt.want)
		}
	}
}
