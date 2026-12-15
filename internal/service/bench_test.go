package service_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// benchTorrents adds 100 torrents to svc: 95 seed, the first 5 do not.
func benchTorrents(b *testing.B, svc *service.Service, eng *fake.Engine) []engine.InfoHash {
	b.Helper()
	hashes := make([]engine.InfoHash, 100)
	for i := range hashes {
		hashes[i] = add(b, svc, fmt.Sprint("torrent ", i))
		if i >= 5 {
			finish(b, eng, hashes[i])
		}
	}
	return hashes[:5]
}

// BenchmarkList lists 100 torrents, 95 seeding and 5 downloading, as the
// API will about once a second for each client.
func BenchmarkList(b *testing.B) {
	svc, eng, _ := newServiceOpts(b, service.Options{MaxActiveDownloads: 100, PollInterval: noPoll})
	benchTorrents(b, svc, eng)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := svc.List(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}

// slowStore is a store whose SetError takes delay, as a write to the NAS's
// disk may.
type slowStore struct {
	store.Store
	delay time.Duration
}

func (s slowStore) SetError(ctx context.Context, hash engine.InfoHash, msg string) error {
	time.Sleep(s.delay)
	return s.Store.SetError(ctx, hash, msg)
}

// BenchmarkListWhilePolling lists the 100 torrents of BenchmarkList while
// the poll loop, every millisecond, saves a new error of the 5 that do not
// seed, each write taking a millisecond.
func BenchmarkListWhilePolling(b *testing.B) {
	eng := fake.New()
	b.Cleanup(func() { _ = eng.Close() })
	st := slowStore{Store: newStore(b), delay: time.Millisecond}
	svc, _ := newServiceWith(b, eng, st, service.Options{MaxActiveDownloads: 100, PollInterval: time.Millisecond})
	failing := benchTorrents(b, svc, eng)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			for _, h := range failing {
				_ = eng.Update(h, func(st *engine.Status) {
					st.State, st.Error = engine.StateError, fmt.Sprint("disk error ", i)
				})
			}
		}
	})
	b.ReportAllocs()
	for b.Loop() {
		if _, err := svc.List(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	close(stop)
	wg.Wait()
}
