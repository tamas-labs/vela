package service_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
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

// outageEngine is the fake engine as one whose torrent client keeps its
// torrents: it counts the calls of Restored. The torrent client goes down at
// the call of Add after the first upFor.
type outageEngine struct {
	*fake.Engine
	upFor    int
	adds     int
	restored int
	removed  []string
}

func (e *outageEngine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	if e.adds == e.upFor {
		e.SetAvailable(false)
	}
	e.adds++
	return e.Engine.Add(ctx, req)
}

func (e *outageEngine) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	err := e.Engine.Remove(ctx, hash, deleteFiles)
	if err == nil {
		e.removed = append(e.removed, fmt.Sprintf("%s %v", hash, deleteFiles))
	}
	return err
}

func (e *outageEngine) Restored(context.Context) error {
	e.restored++
	if !e.Available() {
		return engine.ErrUnavailable
	}
	return nil
}

// TestRestoreOutage takes the torrent client down in the middle of the
// restore: the torrents left wait with nothing saved of it, and go on in
// their order once it is back.
func TestRestoreOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		svc, _ := d.start(2)
		var hashes []engine.InfoHash
		for _, name := range []string{"one", "two", "paused", "three", "removed", "removed with files"} {
			hashes = append(hashes, add(t, svc, name))
		}
		one, two, paused, three, removed, withFiles := hashes[0], hashes[1], hashes[2], hashes[3], hashes[4], hashes[5]
		if err := svc.Pause(t.Context(), paused); err != nil {
			t.Fatal(err)
		}
		for hash, deleteFiles := range map[engine.InfoHash]bool{removed: false, withFiles: true} {
			if err := d.db.SetRemoving(t.Context(), hash, true, deleteFiles); err != nil {
				t.Fatal(err)
			}
		}

		var eng *outageEngine
		d.wrap = func(f *fake.Engine) engine.Engine {
			eng = &outageEngine{Engine: f, upFor: 1}
			return eng
		}
		svc, _ = d.start(2)
		for range 5 {
			nextPoll()
		}
		wantStates(t, svc, map[engine.InfoHash]engine.State{
			one: engine.StateMetadata, two: engine.StateError, paused: engine.StateError, three: engine.StateError,
			removed: engine.StateError, withFiles: engine.StateError,
		})
		if _, order := list(t, svc); !slices.Equal(order, hashes) {
			t.Errorf("order during the outage = %v, want %v", order, hashes)
		}
		for _, hash := range hashes {
			if row := saved(t, d.db, hash); row.LastError != "" {
				t.Errorf("saved error = %q, want none", row.LastError)
			}
		}
		for name, err := range map[string]error{
			"Pause":  svc.Pause(t.Context(), two),
			"Resume": svc.Resume(t.Context(), two),
			"Remove": svc.Remove(t.Context(), two, false),
			"Move":   svc.Move(t.Context(), two, 1),
		} {
			if !errors.Is(err, engine.ErrUnavailable) || errors.Is(err, service.ErrNotRestored) {
				t.Errorf("%s of a waiting torrent: error = %v, want ErrUnavailable", name, err)
			}
		}
		if eng.restored != 0 {
			t.Error("Restored is called before every torrent is restored")
		}

		// Not before the torrents that wait are back.
		eng.upFor = -1
		eng.SetAvailable(true)
		if _, err := svc.Add(t.Context(), magnet("two"), "", false); !errors.Is(err, engine.ErrUnavailable) {
			t.Errorf("Add before the restore ends: error = %v, want ErrUnavailable", err)
		}
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{
			one: engine.StateMetadata, two: engine.StateMetadata, paused: engine.StatePaused, three: engine.StateQueued,
		})
		if !rowGone(t, d.db, removed) || !rowGone(t, d.db, withFiles) {
			t.Error("the removals are not finished after the outage")
		}
		if want := []string{removed.String() + " false", withFiles.String() + " true"}; !slices.Equal(eng.removed, want) {
			t.Errorf("removed from the engine: %v, want %v", eng.removed, want)
		}
		if eng.restored != 1 {
			t.Errorf("Restored called %d times, want once", eng.restored)
		}
		add(t, svc, "new")
		nextPoll()
		if eng.restored != 1 {
			t.Error("Restored is called again after the restore")
		}
	})
}

// endingEngine has the torrent client go down between the last Add and
// Restored.
type endingEngine struct{ outageEngine }

func (e *endingEngine) Restored(ctx context.Context) error {
	if e.restored == 0 {
		e.SetAvailable(false)
	}
	return e.outageEngine.Restored(ctx)
}

func TestRestoredOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		svc, _ := d.start(1)
		hash := add(t, svc, "one")
		var eng *endingEngine
		d.wrap = func(f *fake.Engine) engine.Engine {
			eng = &endingEngine{outageEngine{Engine: f, upFor: -1}}
			return eng
		}
		svc, _ = d.start(1)
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{hash: engine.StateMetadata})
		if eng.restored != 1 {
			t.Errorf("Restored called %d times during the outage, want once", eng.restored)
		}
		eng.SetAvailable(true)
		nextPoll()
		nextPoll()
		if eng.restored != 2 || eng.adds != 1 {
			t.Errorf("after the outage: Restored called %d times, Add %d times; want 2 and 1", eng.restored, eng.adds)
		}
	})
}
