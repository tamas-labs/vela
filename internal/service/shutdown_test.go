package service_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// blockingStore is a store whose SetPaused blocks until release is closed or
// its context is done, so a Pause stays running.
type blockingStore struct {
	store.Store
	entered chan struct{} // receives a value when SetPaused starts blocking
	release chan struct{}
}

func newBlockingStore(t *testing.T) *blockingStore {
	t.Helper()
	return &blockingStore{Store: newStore(t), entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (b *blockingStore) SetPaused(ctx context.Context, hash engine.InfoHash, paused bool) error {
	b.entered <- struct{}{}
	select {
	case <-b.release:
		return b.Store.SetPaused(ctx, hash, paused)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startService returns a service on eng and st that the test closes itself;
// if it does not, it is closed when the test ends. The service logs into the
// returned buffer.
func startService(t *testing.T, eng engine.Engine, st store.Store) (*service.Service, *syncBuffer) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "downloads")
	mkdir(t, root)
	var log syncBuffer
	svc, err := service.New(t.Context(), eng, st, service.Options{
		DownloadDir:        root,
		MaxActiveDownloads: 100,
		Logger:             slog.New(slog.NewTextHandler(&log, nil)),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	return svc, &log
}

// syncBuffer is a bytes.Buffer that the service's goroutines can log into.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// pauseInBackground starts a Pause that blocks in the store, and returns its
// result channel once it is running.
func pauseInBackground(t *testing.T, svc *service.Service, st *blockingStore, hash engine.InfoHash) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- svc.Pause(context.Background(), hash) }()
	select {
	case <-st.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Pause did not reach the store")
	}
	return done
}

func TestCloseRefusesNewOperations(t *testing.T) {
	ctx := context.Background()
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	svc, _ := startService(t, eng, newStore(t))
	hash := add(t, svc, "a")

	if err := svc.Close(ctx); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	_, addErr := svc.Add(ctx, magnet("b"), "")
	_, getErr := svc.Get(ctx, hash)
	_, listErr := svc.List(ctx)
	_, foldersErr := svc.ListFolders(ctx, "")
	for name, err := range map[string]error{
		"Add":                   addErr,
		"Get":                   getErr,
		"List":                  listErr,
		"ListFolders":           foldersErr,
		"Pause":                 svc.Pause(ctx, hash),
		"Resume":                svc.Resume(ctx, hash),
		"Remove":                svc.Remove(ctx, hash, false),
		"SetMaxActiveDownloads": svc.SetMaxActiveDownloads(ctx, 3),
		"second Close":          svc.Close(ctx),
	} {
		if !errors.Is(err, service.ErrShuttingDown) {
			t.Errorf("%s after Close: error = %v, want ErrShuttingDown", name, err)
		}
	}
	// Close leaves the engine alone: the torrent is still there, unpaused.
	st, err := eng.Get(ctx, hash)
	if err != nil || st.State != engine.StateMetadata {
		t.Errorf("engine Get after Close = %v, %v; want the torrent in %v", st.State, err, engine.StateMetadata)
	}
}

func TestCloseWaitsForRunningOperations(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	st := newBlockingStore(t)
	svc, log := startService(t, eng, st)
	hash := add(t, svc, "a")
	paused := pauseInBackground(t, svc, st, hash)

	closed := make(chan error, 1)
	go func() { closed <- svc.Close(context.Background()) }()
	// Close logs this once it refuses new operations.
	waitFor(t, func() bool { return strings.Contains(log.String(), "waiting for running operations") })

	// The new operation is refused at once, although the Pause holds the lock.
	if _, err := svc.List(context.Background()); !errors.Is(err, service.ErrShuttingDown) {
		t.Errorf("List while closing: error = %v, want ErrShuttingDown", err)
	}
	select {
	case err := <-closed:
		t.Fatalf("Close() = %v while an operation runs, want it to wait", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(st.release)
	if err := <-paused; err != nil {
		t.Errorf("the running Pause failed: %v", err)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the operation finished")
	}
	// The operation was finished, not cut short: the pause is saved.
	saved, err := st.GetTorrent(context.Background(), hash)
	if err != nil || !saved.Paused {
		t.Errorf("saved torrent = %+v, %v; want it paused", saved, err)
	}
}

func TestCloseCancelsOperationsAfterTimeout(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	st := newBlockingStore(t)
	svc, log := startService(t, eng, st)
	hash := add(t, svc, "a")
	paused := pauseInBackground(t, svc, st, hash)

	const timeout = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	if err := svc.Close(ctx); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed < timeout || elapsed > 5*time.Second {
		t.Errorf("Close took %v, want a little over %v", elapsed, timeout)
	}
	if want := `msg="cancelling the operations still running" count=1`; !strings.Contains(log.String(), want) {
		t.Errorf("log does not contain %s:\n%s", want, log)
	}
	select {
	case err := <-paused:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the cancelled Pause error = %v, want context.Canceled", err)
		}
	default:
		t.Error("Close returned before the cancelled operation")
	}
	// Cut short before the save: the engine and the store still agree.
	saved, err := st.GetTorrent(context.Background(), hash)
	if err != nil || saved.Paused {
		t.Errorf("saved torrent = %+v, %v; want it not paused", saved, err)
	}
	if got, err := eng.Get(context.Background(), hash); err != nil || got.State == engine.StatePaused {
		t.Errorf("engine state = %v, %v; want it not paused", got.State, err)
	}
}

// waitFor polls cond until it holds, for at most 5 seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(time.Millisecond)
	}
}
