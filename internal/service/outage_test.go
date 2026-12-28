package service_test

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// TestOutage takes the torrent client down for a few rounds of the poll loop:
// the torrents stay as last known, nothing of the outage gets in the store,
// the log does not fill up, and the work goes on once the client is back.
func TestOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		d := newDaemon(t)
		d.opts.Logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelInfo}))
		d.opts.SeedTimeLimitMinutes = 1
		svc, eng := d.start(1)
		running := add(t, svc, "running")
		waiting := add(t, svc, "waiting")
		nextPoll()
		log.Reset()

		eng.SetAvailable(false)
		if svc.EngineAvailable() {
			t.Error("EngineAvailable = true during the outage")
		}
		// The last report has news, so there is work the engine cannot do:
		// a free slot, metainfo to read, and later a seed limit reached.
		finish(t, eng, running)
		for range 90 {
			nextPoll()
		}
		wantStates(t, svc, map[engine.InfoHash]engine.State{running: engine.StateSeeding, waiting: engine.StateQueued})
		for name, err := range map[string]error{
			"Pause":      svc.Pause(t.Context(), running),
			"Redownload": svc.Redownload(t.Context(), running),
			"Remove":     svc.Remove(t.Context(), running, false),
		} {
			if !errors.Is(err, engine.ErrUnavailable) {
				t.Errorf("%s error = %v, want ErrUnavailable", name, err)
			}
		}
		if _, err := svc.Add(t.Context(), magnet("new"), "", false); !errors.Is(err, engine.ErrUnavailable) {
			t.Errorf("Add error = %v, want ErrUnavailable", err)
		}
		rows, err := d.db.ListTorrents(t.Context())
		if err != nil || len(rows) != 2 {
			t.Fatalf("saved torrents = %+v, %v; want two", rows, err)
		}
		for _, row := range rows {
			if row.LastError != "" || row.Paused || row.PauseReason != "" || row.Removing {
				t.Errorf("saved torrent = %+v, want nothing of the outage", row)
			}
		}
		if s := log.String(); bytes.Contains(log.Bytes(), []byte("level=WARN")) {
			t.Errorf("warnings during the outage:\n%s", s)
		}

		eng.SetAvailable(true)
		nextPoll()
		if got := state(t, svc, waiting); got != engine.StateMetadata {
			t.Errorf("state of the queued torrent after the outage = %s, want metadata", got)
		}
		for range 60 {
			nextPoll()
		}
		if tr, err := svc.Get(t.Context(), running); err != nil || tr.PauseReason != service.PauseSeedLimit {
			t.Errorf("after the outage = %+v, %v; want it paused by the seed limit", tr, err)
		}
	})
}
