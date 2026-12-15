package service_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// countingEngine is the fake engine that counts its List and Get calls.
type countingEngine struct {
	*fake.Engine
	lists, gets atomic.Int64
}

func (c *countingEngine) List(ctx context.Context) ([]engine.Status, error) {
	c.lists.Add(1)
	return c.Engine.List(ctx)
}

func (c *countingEngine) Get(ctx context.Context, hash engine.InfoHash) (engine.Status, error) {
	c.gets.Add(1)
	return c.Engine.Get(ctx, hash)
}

// blockingCompletionStore is a store whose SetCompleted blocks until release
// is closed or its context is done, so the poll loop stays in it.
type blockingCompletionStore struct {
	store.Store
	entered chan struct{} // receives a value when SetCompleted starts blocking
	release chan struct{}
}

func (b *blockingCompletionStore) SetCompleted(ctx context.Context, hash engine.InfoHash, at time.Time) error {
	b.entered <- struct{}{}
	select {
	case <-b.release:
		return b.Store.SetCompleted(ctx, hash, at)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestReadsDoNotWaitForPollWrites holds the poll loop in a store write, as a
// slow disk would: Get and List still answer. A goroutine waiting for a
// mutex is not durably blocked, so this test runs in real time, outside a
// synctest bubble.
func TestReadsDoNotWaitForPollWrites(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	st := &blockingCompletionStore{Store: newStore(t), entered: make(chan struct{}, 1), release: make(chan struct{})}
	svc, _ := newServiceWith(t, eng, st, service.Options{MaxActiveDownloads: 10, PollInterval: 10 * time.Millisecond})
	// Released before the service closes, which waits for the poll loop.
	t.Cleanup(func() { close(st.release) })
	hash := add(t, svc, "a")
	finish(t, eng, hash)
	select {
	case <-st.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the poll did not save the completion")
	}

	read := make(chan error, 1)
	go func() {
		_, err := svc.List(context.Background())
		if err == nil {
			_, err = svc.Get(context.Background(), hash)
		}
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Errorf("List or Get during the poll's write: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("List and Get wait for the poll's store write")
	}
}

// TestQueueAsksOnlyDownloading adds torrents next to 50 seeding ones: the
// queue asks the engine about the torrents it last saw downloading, not for
// the list of every torrent.
func TestQueueAsksOnlyDownloading(t *testing.T) {
	eng := &countingEngine{Engine: fake.New()}
	t.Cleanup(func() { _ = eng.Close() })
	svc, _ := newServiceWith(t, eng, newStore(t), service.Options{MaxActiveDownloads: 2, PollInterval: noPoll})
	for i := range 50 {
		finish(t, eng.Engine, add(t, svc, fmt.Sprint("seeding ", i)))
	}
	a, b := add(t, svc, "a"), add(t, svc, "b")

	eng.gets.Store(0)
	c := add(t, svc, "c")
	if got := eng.gets.Load(); got != 2 {
		t.Errorf("Add next to 2 downloading and 50 seeding torrents asked the engine about %d, want 2", got)
	}
	if got := eng.lists.Load(); got != 0 {
		t.Errorf("Add listed the engine's torrents %d times, want 0", got)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateMetadata, c: engine.StateQueued})
}

// TestPollListsOnce checks that a round of the poll loop lists the engine's
// torrents once, also when it starts a queued one.
func TestPollListsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := &countingEngine{Engine: fake.New()}
		t.Cleanup(func() { _ = eng.Close() })
		svc, _ := newServiceWith(t, eng, newStore(t), service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval})
		a, b := add(t, svc, "a"), add(t, svc, "b")

		for round, want := range []engine.State{engine.StateQueued, engine.StateMetadata} {
			eng.lists.Store(0)
			nextPoll()
			if got := eng.lists.Load(); got != 1 {
				t.Errorf("round %d listed the torrents %d times, want once", round, got)
			}
			wantStates(t, svc, map[engine.InfoHash]engine.State{b: want})
			finish(t, eng.Engine, a)
		}
	})
}

// TestDownloadingAgainTakesSlot has a seeding torrent download again, as
// the engine does when its files were damaged: from the next poll on it
// takes a slot, so a new torrent queues.
func TestDownloadingAgainTakesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng := queueService(t, 1, pollInterval)
		a := add(t, svc, "a")
		finish(t, eng, a)
		nextPoll()

		err := eng.Update(a, func(st *engine.Status) {
			st.BytesCompleted, st.Progress = 50, 0.5
			st.State = engine.StateDownloading
		})
		if err != nil {
			t.Fatal(err)
		}
		nextPoll()
		b := add(t, svc, "b")
		wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateDownloading, b: engine.StateQueued})
	})
}
