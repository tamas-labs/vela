package service

import (
	"math"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

func TestSeedLimitReached(t *testing.T) {
	const size = 1000
	for _, tt := range []struct {
		name         string
		ratioLimit   float64
		minutesLimit int
		uploaded     int64
		size         int64
		seeding      time.Duration
		want         string // the limit reached; "" for none
	}{
		{"no limits", 0, 0, 1 << 40, size, 1000 * time.Hour, ""},
		{"ratio below", 2, 0, 1999, size, time.Hour, ""},
		{"ratio at", 2, 0, 2000, size, 0, "ratio"},
		{"ratio above", 2, 0, 5000, size, 0, "ratio"},
		{"lowest ratio", 0.1, 0, 100, size, 0, "ratio"},
		{"ratio without a size", 2, 0, 5000, 0, 0, ""},
		{"time below", 0, 60, 0, size, time.Hour - time.Nanosecond, ""},
		{"time at", 0, 60, 0, size, time.Hour, "time"},
		{"time above", 0, 60, 0, size, 3 * time.Hour, "time"},
		{"time without a size", 0, 60, 0, 0, time.Hour, "time"},
		{"largest time limit", 0, math.MaxInt, 0, size, 1000 * time.Hour, ""},
		{"both, ratio first", 2, 60, 2000, size, time.Hour, "ratio"},
		{"both, time only", 2, 60, 10, size, time.Hour, "time"},
		{"both, neither", 2, 60, 10, size, time.Minute, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			attrs := seedLimitReached(tt.ratioLimit, tt.minutesLimit, tt.uploaded, tt.size, tt.seeding)
			got := ""
			if attrs != nil {
				if len(attrs) < 2 || attrs[0] != "limit" {
					t.Fatalf("attributes = %v, want the limit first", attrs)
				}
				got = attrs[1].(string)
			}
			if got != tt.want {
				t.Errorf("seedLimitReached() = %v, want the %q limit", attrs, tt.want)
			}
		})
	}
}

// TestCountUpload feeds the counter of an engine that keeps it and of one
// that starts over: nothing is counted twice and nothing is lost.
func TestCountUpload(t *testing.T) {
	for _, tt := range []struct {
		name     string
		saved    int64   // the count of the store
		base     int64   // the engine's counter at the first reading
		readings []int64 // the engine's counter at the later readings
		want     int64
	}{
		{"keeps its counter", 500, 500, []int64{500, 600, 650}, 650},
		{"starts from zero", 500, 0, []int64{0, 100, 150}, 650},
		{"starts over while running", 0, 0, []int64{100, 30, 80}, 180},
		{"nothing uploaded", 42, 7, []int64{7, 7}, 42},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := &entry{uploaded: tt.saved, engUploaded: tt.base}
			for _, n := range tt.readings {
				e.countUpload(engine.Status{BytesUploaded: n})
			}
			if e.uploaded != tt.want {
				t.Errorf("uploaded = %d, want %d", e.uploaded, tt.want)
			}
		})
	}
}

func TestPauseReasonIn(t *testing.T) {
	for _, tt := range []struct {
		name   string
		entry  entry
		state  engine.State
		reason PauseReason
	}{
		{"seeding", entry{}, engine.StateSeeding, ""},
		{"user", entry{paused: true}, engine.StatePaused, PauseUser},
		{"seed limit", entry{pauseReason: PauseSeedLimit}, engine.StatePaused, PauseSeedLimit},
		{"user over seed limit", entry{paused: true, pauseReason: PauseSeedLimit}, engine.StatePaused, PauseUser},
		{"paused by the user in an error", entry{paused: true}, engine.StateError, ""},
		{"queued", entry{queued: true}, engine.StateQueued, ""},
		{"paused, no reason noted", entry{}, engine.StatePaused, PauseUser},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.entry.pauseReasonIn(tt.state); got != tt.reason {
				t.Errorf("pauseReasonIn(%s) = %q, want %q", tt.state, got, tt.reason)
			}
		})
	}
}
