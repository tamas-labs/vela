package anacrolix

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
)

func TestRateMeter(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }

	tests := []struct {
		name             string
		samples          []sample
		wantDown, wantUp int64
	}{
		{"no samples", nil, 0, 0},
		{"one sample", []sample{{at(0), 100, 100}}, 0, 0},
		{
			"steady",
			[]sample{{at(0), 0, 0}, {at(1), 1000, 10}, {at(2), 2000, 20}},
			1000, 10,
		},
		{
			// Only the last rateWindow intervals count: the burst at the start
			// has left the window.
			"window slides",
			[]sample{
				{at(0), 0, 0},
				{at(1), 1_000_000, 0},
				{at(2), 1_000_100, 0},
				{at(3), 1_000_200, 0},
				{at(4), 1_000_300, 0},
				{at(5), 1_000_400, 0},
				{at(6), 1_000_500, 0},
			},
			100, 0,
		},
		{
			"stalled",
			[]sample{{at(0), 0, 0}, {at(1), 500, 0}, {at(2), 500, 0}, {at(3), 500, 0}, {at(4), 500, 0}, {at(5), 500, 0}, {at(6), 500, 0}},
			0, 0,
		},
		{
			"uneven intervals",
			[]sample{{at(0), 0, 0}, {at(0.5), 300, 0}, {at(2), 1000, 0}},
			500, 0,
		},
		{
			// A counter never goes down, but a rate must not be negative.
			"counter going down",
			[]sample{{at(0), 1000, 1000}, {at(1), 0, 0}},
			0, 0,
		},
		{"same time", []sample{{at(1), 0, 0}, {at(1), 1000, 0}}, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m rateMeter
			for _, s := range tt.samples {
				m.add(s)
			}
			down, up := m.rates()
			if down != tt.wantDown || up != tt.wantUp {
				t.Errorf("rates() = %d, %d; want %d, %d", down, up, tt.wantDown, tt.wantUp)
			}
		})
	}
}

func TestRateMeterFixedSize(t *testing.T) {
	var m rateMeter
	for i := range 1000 {
		m.add(sample{at: time.Unix(int64(i), 0), down: int64(i) * 10})
	}
	if m.n != rateWindow+1 {
		t.Errorf("n = %d, want %d", m.n, rateWindow+1)
	}
	if down, _ := m.rates(); down != 10 {
		t.Errorf("rate = %d, want 10", down)
	}
}

// TestSampleEvery runs the sampler's loop on a torrent that downloads 1000
// and uploads 100 bytes a second. In a synctest bubble the ticks come at
// exact times, so the rates are exact from the second sample on, the window
// fills after rateWindow+1 ticks, and nothing is sampled once stop is
// closed.
func TestSampleEvery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var (
			mu sync.Mutex
			m  rateMeter
		)
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			every(defaultSampleInterval, stop, func(now time.Time) {
				ms := int64(now.Sub(start) / time.Millisecond)
				mu.Lock()
				defer mu.Unlock()
				m.add(sample{at: now, down: ms, up: ms / 10})
			})
		}()
		check := func(wantN int, wantDown, wantUp int64) {
			t.Helper()
			mu.Lock()
			defer mu.Unlock()
			down, up := m.rates()
			if m.n != wantN || down != wantDown || up != wantUp {
				t.Errorf("after %v: %d samples, rates %d, %d; want %d samples, rates %d, %d",
					time.Since(start), m.n, down, up, wantN, wantDown, wantUp)
			}
		}

		synctest.Wait()
		check(0, 0, 0)
		time.Sleep(defaultSampleInterval)
		synctest.Wait()
		check(1, 0, 0)
		for i := 2; i <= rateWindow+3; i++ {
			time.Sleep(defaultSampleInterval)
			synctest.Wait()
			check(min(i, rateWindow+1), 1000, 100)
		}

		close(stop)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("the sampler did not return after stop was closed")
		}
	})
}

func TestGetAndList(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()

	list, err := e.List(t.Context())
	if err != nil || len(list) != 0 {
		t.Fatalf("List() on an empty engine = %v, %v; want empty", list, err)
	}

	data, torrentHash := enginetest.Torrent("file.bin", 50_000)
	var want []engine.Status
	for _, req := range []engine.AddRequest{
		{Magnet: enginetest.Magnet(enginetest.Hash("first"), "First"), SavePath: dir},
		{Torrent: data, SavePath: dir},
		{Magnet: enginetest.Magnet(enginetest.Hash("third"), ""), SavePath: dir},
	} {
		st, err := e.Add(t.Context(), req)
		if err != nil {
			t.Fatalf("Add() error = %v", err)
		}
		want = append(want, st)
	}

	list, err = e.List(t.Context())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != len(want) {
		t.Fatalf("List() has %d torrents, want %d", len(list), len(want))
	}
	for i := range want {
		if list[i].InfoHash != want[i].InfoHash || list[i].AddedAt != want[i].AddedAt {
			t.Errorf("List()[%d] = %s added %v, want %s added %v", i, list[i].InfoHash, list[i].AddedAt, want[i].InfoHash, want[i].AddedAt)
		}
	}

	st, err := e.Get(t.Context(), torrentHash)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if st.Name != "file.bin" || st.Size != 50_000 || st.State != engine.StateDownloading || st.SavePath != dir || st.AddedAt != want[1].AddedAt {
		t.Errorf("Get() = %+v", st)
	}
	if st, _ := e.Get(t.Context(), want[0].InfoHash); st.Name != "First" || st.State != engine.StateMetadata {
		t.Errorf("Get(magnet) = %+v, want name First, state metadata", st)
	}

	if _, err := e.Get(t.Context(), enginetest.Hash("missing")); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Get(missing) error = %v, want ErrNotFound", err)
	}
}

func TestGetAndListCancelledOrClosed(t *testing.T) {
	e, err := New(context.Background(), testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	hash := enginetest.Hash(t.Name())
	if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.Get(ctx, hash); !errors.Is(err, context.Canceled) {
		t.Errorf("Get(cancelled) error = %v, want context.Canceled", err)
	}
	if _, err := e.List(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("List(cancelled) error = %v, want context.Canceled", err)
	}

	closeEngine(t, e)
	if _, err := e.Get(t.Context(), hash); !errors.Is(err, errClosed) {
		t.Errorf("Get() after Close error = %v, want errClosed", err)
	}
	if _, err := e.List(t.Context()); !errors.Is(err, errClosed) {
		t.Errorf("List() after Close error = %v, want errClosed", err)
	}
}

// TestSamplerSamples checks that New starts the sampler and Close stops it
// (goleak in TestMain catches a sampler left running). The client works on
// the network, outside of a synctest bubble: the test waits in real time.
func TestSamplerSamples(t *testing.T) {
	opts := testOptions(t)
	opts.sampleInterval = 10 * time.Millisecond
	e := startEngine(t, opts)
	if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(enginetest.Hash(t.Name()), ""), SavePath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.mu.Lock()
		n := e.order[0].meter.n
		e.mu.Unlock()
		if n == rateWindow+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sampler took %d samples in 5s, want %d", n, rateWindow+1)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestErrorStateWins checks that a storage error overrides every other
// state, seeding included, and that the first error is kept.
func TestErrorStateWins(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	writeRandomFile(t, filepath.Join(dir, "f.bin"), 100_000, 4)
	info := metainfo.Info{PieceLength: 16 << 10}
	if err := info.BuildFromFilePath(filepath.Join(dir, "f.bin")); err != nil {
		t.Fatal(err)
	}
	st, err := e.Add(t.Context(), engine.AddRequest{Torrent: torrentFile(t, info), SavePath: dir})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, e, st.InfoHash, engine.StateSeeding, time.Now().Add(10*time.Second))

	ent := e.lookup(t, st.InfoHash)
	e.setError(ent, errors.New("disk failed"))
	e.setError(ent, errors.New("second error"))
	st, err = e.Get(t.Context(), st.InfoHash)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != engine.StateError || st.Error != "disk failed" {
		t.Errorf("Get() = state %s, error %q; want error, %q", st.State, st.Error, "disk failed")
	}

	// Without metadata as well.
	hash := enginetest.Hash("no metadata")
	if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: dir}); err != nil {
		t.Fatal(err)
	}
	e.setError(e.lookup(t, hash), errors.New("broken"))
	if st, _ := e.Get(t.Context(), hash); st.State != engine.StateError {
		t.Errorf("state of a magnet with an error = %s, want %s", st.State, engine.StateError)
	}
}
