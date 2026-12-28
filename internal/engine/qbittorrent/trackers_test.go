package qbittorrent

import (
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

const trackerURL = "https://tracker.example/passkey123/announce"

// countCalls returns how many of the calls since the last takeCalls were
// method.
func countCalls(f *fakeQBT, method string) int {
	n := 0
	for _, call := range f.takeCalls() {
		if call == method {
			n++
		}
	}
	return n
}

// TestTrackerRefuses has a tracker refuse a torrent: its message is in the
// status, and is asked for once, not in every round.
func TestTrackerRefuses(t *testing.T) {
	f, opts := newFake(t)
	logger, logs := testLogger()
	opts.Logger = logger
	e := startFakeEngine(t, opts)
	data, hash := enginetest.Torrent("refused.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	data, fine := enginetest.Torrent("fine.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	f.change(t, fine, func(ft *fakeTorrent) {
		ft.trackers = []qbt.Tracker{{URL: trackerURL, Status: qbt.TrackerWorking}}
	})
	f.change(t, hash, func(ft *fakeTorrent) {
		ft.trackers = []qbt.Tracker{{URL: trackerURL, Status: qbt.TrackerError, Msg: "client not allowed"}}
	})
	st := waitStatus(t, e, hash, "refused", func(st engine.Status) bool { return st.TrackerMessage != "" })
	if st.TrackerMessage != "client not allowed" || st.State != engine.StateDownloading || st.Error != "" {
		t.Errorf("status = %+v, want the message, still downloading, without an error", st)
	}
	time.Sleep(20 * opts.pollInterval)
	if n := countCalls(f, "torrents/trackers"); n != 1 {
		t.Errorf("torrents/trackers was called %d times, want once in a minute, and not for the other torrent", n)
	}
	if st, err := e.Get(t.Context(), fine); err != nil || st.TrackerMessage != "" {
		t.Errorf("the other torrent = %+v, %v; want no message", st, err)
	}
	if err := e.Pause(t.Context(), hash); err != nil {
		t.Fatal(err)
	}
	if st, err := e.Get(t.Context(), hash); err != nil || st.TrackerMessage != "" {
		t.Errorf("paused: status = %+v, %v; want no message", st, err)
	}
	_ = e.Close() // nothing writes to the log after it
	if s := logs.String(); !strings.Contains(s, "client not allowed") || strings.Contains(s, "passkey123") {
		t.Errorf("log = %s, want the message without the URL of the tracker", s)
	}
}

// TestTrackerChanges follows a tracker whose answer changes.
func TestTrackerChanges(t *testing.T) {
	f, opts := newFake(t)
	opts.trackerInterval = 10 * time.Millisecond
	e := startFakeEngine(t, opts)
	data, hash := enginetest.Torrent("changes.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	for _, step := range []struct {
		tracker qbt.Tracker
		want    string
	}{
		{qbt.Tracker{URL: trackerURL, Status: qbt.TrackerError, Msg: "unregistered torrent"}, "unregistered torrent"},
		{qbt.Tracker{URL: trackerURL, Status: qbt.TrackerNotWorking, Msg: "timed out"}, "timed out"},
		{qbt.Tracker{URL: trackerURL, Status: qbt.TrackerWorking}, ""},
	} {
		f.change(t, hash, func(ft *fakeTorrent) { ft.trackers = []qbt.Tracker{step.tracker} })
		waitStatus(t, e, hash, "at "+step.want, func(st engine.Status) bool { return st.TrackerMessage == step.want })
	}
}

func TestTrackerMessage(t *testing.T) {
	tr := func(status qbt.TrackerStatus, msg string) qbt.Tracker {
		return qbt.Tracker{URL: trackerURL, Status: status, Msg: msg}
	}
	for name, tt := range map[string]struct {
		trackers []qbt.Tracker
		want     string
	}{
		"none":            {nil, ""},
		"refused":         {[]qbt.Tracker{{URL: "** [DHT] **", Status: qbt.TrackerWorking}, tr(qbt.TrackerError, "client not allowed")}, "client not allowed"},
		"another works":   {[]qbt.Tracker{tr(qbt.TrackerError, "no"), tr(qbt.TrackerWorking, "")}, ""},
		"not asked yet":   {[]qbt.Tracker{tr(qbt.TrackerNotContacted, ""), tr(qbt.TrackerUpdating, "")}, ""},
		"most telling":    {[]qbt.Tracker{tr(qbt.TrackerUnreachable, "c"), tr(qbt.TrackerNotWorking, "b"), tr(qbt.TrackerError, "a"), tr(qbt.TrackerError, "z")}, "a"},
		"without a text":  {[]qbt.Tracker{tr(qbt.TrackerNotWorking, " ")}, "the tracker does not work"},
		"several lines":   {[]qbt.Tracker{tr(qbt.TrackerError, "a\nb\x1b")}, "a b"},
		"too long":        {[]qbt.Tracker{tr(qbt.TrackerError, strings.Repeat("é", 300))}, strings.Repeat("é", 200) + "…"},
		"an older engine": {[]qbt.Tracker{tr(qbt.TrackerNotWorking, "client not allowed")}, "client not allowed"},
	} {
		if got := trackerMessage(tt.trackers); got != tt.want {
			t.Errorf("%s: trackerMessage = %q, want %q", name, got, tt.want)
		}
	}
}
