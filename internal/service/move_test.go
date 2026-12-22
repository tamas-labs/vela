package service_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// move moves a torrent to place pos of the queue.
func move(t *testing.T, svc *service.Service, hash engine.InfoHash, pos int64) {
	t.Helper()
	if err := svc.Move(t.Context(), hash, pos); err != nil {
		t.Fatalf("Move(%s, %d) error = %v", hash, pos, err)
	}
}

// wantOrder checks the order of List and that the places run from 1
// without gaps.
func wantOrder(t *testing.T, svc *service.Service, want ...engine.InfoHash) {
	t.Helper()
	byHash, order := list(t, svc)
	if !slices.Equal(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
	for i, hash := range order {
		if got := byHash[hash].QueuePos; got != int64(i+1) {
			t.Errorf("QueuePos of %s = %d, want %d", hash, got, i+1)
		}
	}
}

// TestMoveStartsNext moves the last queued torrent to the front: the running
// download goes on, and the moved torrent starts at the next free slot.
func TestMoveStartsNext(t *testing.T) {
	svc, _ := queueService(t, 1, noPoll)
	a := add(t, svc, "a")
	b := add(t, svc, "b")
	c := add(t, svc, "c")

	move(t, svc, c, 1)
	wantOrder(t, svc, c, a, b)
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateQueued, c: engine.StateQueued})

	// The running download moved down still runs.
	move(t, svc, a, 3)
	wantOrder(t, svc, c, b, a)
	if got := state(t, svc, a); got != engine.StateMetadata {
		t.Errorf("state of the running torrent after the move = %s, want %s", got, engine.StateMetadata)
	}

	if err := svc.Pause(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StatePaused, b: engine.StateQueued, c: engine.StateMetadata})
}

// TestMoveSaved checks that the order holds after a restart, for the queue
// too.
func TestMoveSaved(t *testing.T) {
	d := newDaemon(t)
	svc, _ := d.start(1)
	a := add(t, svc, "a")
	b := add(t, svc, "b")
	c := add(t, svc, "c")
	// A removal leaves a gap, which the move closes.
	x := add(t, svc, "x")
	if err := svc.Remove(t.Context(), x, false); err != nil {
		t.Fatal(err)
	}
	move(t, svc, c, 2)
	wantOrder(t, svc, a, c, b)

	svc, _ = d.start(1)
	wantOrder(t, svc, a, c, b)
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateQueued, c: engine.StateQueued})
	// A torrent queued again takes its place by the order, not the end:
	// c, paused and resumed, comes before b again.
	if err := svc.Pause(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := svc.Resume(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := svc.Pause(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{b: engine.StateQueued, c: engine.StateMetadata})
}

func TestMoveErrors(t *testing.T) {
	d := newDaemon(t)
	broken := store.Torrent{InfoHash: enginetest.Hash("broken"), Magnet: "magnet:?xt=urn:btih:xyz", AddedAt: time.Now().UTC()}
	if _, err := d.db.CreateTorrent(t.Context(), broken); err != nil {
		t.Fatal(err)
	}
	failing := failingStore{Store: d.db}
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	svc, _ := newServiceWith(t, eng, &failing, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
	a := add(t, svc, "a")
	b := add(t, svc, "b")

	for _, pos := range []int64{0, -1} {
		if err := svc.Move(t.Context(), a, pos); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("Move(%d) error = %v, want ErrInvalidInput", pos, err)
		}
	}
	if err := svc.Move(t.Context(), enginetest.Hash("unknown"), 1); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Move() of an unknown torrent error = %v, want ErrNotFound", err)
	}
	if err := svc.Move(t.Context(), broken.InfoHash, 1); !errors.Is(err, service.ErrNotRestored) {
		t.Errorf("Move() of a torrent not restored error = %v, want ErrNotRestored", err)
	}
	failing.fail = "MoveTorrent"
	if err := svc.Move(t.Context(), b, 1); !errors.Is(err, errInjected) {
		t.Errorf("Move() with a failing store error = %v, want the store's error", err)
	}
	if _, order := list(t, svc); !slices.Equal(order, []engine.InfoHash{broken.InfoHash, a, b}) {
		t.Errorf("order after the failed moves = %v, want it unchanged", order)
	}
}
