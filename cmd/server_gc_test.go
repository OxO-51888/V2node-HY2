package cmd

import (
	"runtime/debug"
	"testing"
)

func TestServerGCDefault(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		start     int
		want      int
	}{
		{"default", "", 100, 200},
		{"explicit", "125", 125, 125},
		{"disabled", "off", -1, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOGC", tc.env)
			old := debug.SetGCPercent(tc.start)
			defer debug.SetGCPercent(old)
			applyServerGCDefault()
			if got := debug.SetGCPercent(tc.start); got != tc.want {
				t.Fatalf("GC percent = %d, want %d", got, tc.want)
			}
		})
	}
}
