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
	"testing/synctest"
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
		MaxActiveDownloads: 20,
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
// result channel once it is running. Call it inside synctest.Test.
func pauseInBackground(t *testing.T, svc *service.Service, st *blockingStore, hash engine.InfoHash) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- svc.Pause(context.Background(), hash) }()
	synctest.Wait()
	select {
	case <-st.entered:
	default:
		t.Fatal("Pause did not reach the store")
	}
	return done
}

// The shutdown limits of vela (cmd/vela): Close gets drainTimeout, the whole
// shutdown shutdownTimeout. In a synctest bubble the tests wait them out in
// virtual time.
const (
	drainTimeout    = 10 * time.Second
	shutdownTimeout = 15 * time.Second
)

func TestCloseRefusesNewOperations(t *testing.T) {
	ctx := context.Background()
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	svc, _ := startService(t, eng, newStore(t))
	hash := add(t, svc, "a")

	if err := svc.Close(ctx); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	_, addErr := svc.Add(ctx, magnet("b"), "", false)
	_, getErr := svc.Get(ctx, hash)
	_, listErr := svc.List(ctx)
	_, foldersErr := svc.ListFolders(ctx, "")
	_, spaceErr := svc.Space(ctx)
	_, settingsErr := svc.Settings(ctx)
	limit := 3
	_, updateErr := svc.UpdateSettings(ctx, service.SettingsPatch{MaxActiveDownloads: &limit})
	for name, err := range map[string]error{
		"Add":            addErr,
		"Get":            getErr,
		"List":           listErr,
		"ListFolders":    foldersErr,
		"Space":          spaceErr,
		"Pause":          svc.Pause(ctx, hash),
		"Resume":         svc.Resume(ctx, hash),
		"Remove":         svc.Remove(ctx, hash, false),
		"Settings":       settingsErr,
		"UpdateSettings": updateErr,
		"second Close":   svc.Close(ctx),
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
	synctest.Test(t, func(t *testing.T) {
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		st := newBlockingStore(t)
		svc, log := startService(t, eng, st)
		hash := add(t, svc, "a")
		paused := pauseInBackground(t, svc, st, hash)

		closed := make(chan error, 1)
		go func() { closed <- svc.Close(context.Background()) }()
		synctest.Wait()
		// Close logs this once it refuses new operations.
		if want := `msg="waiting for running operations" count=1`; !strings.Contains(log.String(), want) {
			t.Errorf("log does not contain %s:\n%s", want, log)
		}

		// The new operation is refused at once, although the Pause holds the lock.
		if _, err := svc.List(context.Background()); !errors.Is(err, service.ErrShuttingDown) {
			t.Errorf("List while closing: error = %v, want ErrShuttingDown", err)
		}
		// Without a deadline, Close waits however long the operation takes.
		time.Sleep(time.Hour)
		select {
		case err := <-closed:
			t.Fatalf("Close() = %v while an operation runs, want it to wait", err)
		default:
		}

		close(st.release)
		if err := <-paused; err != nil {
			t.Errorf("the running Pause failed: %v", err)
		}
		synctest.Wait()
		select {
		case err := <-closed:
			if err != nil {
				t.Errorf("Close() error = %v", err)
			}
		default:
			t.Fatal("Close did not return after the operation finished")
		}
		// The operation was finished, not cut short: the pause is saved.
		saved, err := st.GetTorrent(context.Background(), hash)
		if err != nil || !saved.Paused {
			t.Errorf("saved torrent = %+v, %v; want it paused", saved, err)
		}
	})
}

func TestCloseCancelsOperationsAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		st := newBlockingStore(t)
		svc, log := startService(t, eng, st)
		hash := add(t, svc, "a")
		paused := pauseInBackground(t, svc, st, hash)

		ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		start := time.Now()
		if err := svc.Close(ctx); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		// Cancelled, the Pause returns at once: Close does not wait more.
		if elapsed := time.Since(start); elapsed != drainTimeout {
			t.Errorf("Close took %v, want %v", elapsed, drainTimeout)
		}
		if want := `msg="cancelling the operations still running" count=1`; !strings.Contains(log.String(), want) {
			t.Errorf("log does not contain %s:\n%s", want, log)
		}
		synctest.Wait()
		select {
		case err := <-paused:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("the cancelled Pause error = %v, want context.Canceled", err)
			}
		default:
			t.Error("the cancelled Pause did not return")
		}
		// Cut short before the save: the engine and the store still agree.
		saved, err := st.GetTorrent(context.Background(), hash)
		if err != nil || saved.Paused {
			t.Errorf("saved torrent = %+v, %v; want it not paused", saved, err)
		}
		if got, err := eng.Get(context.Background(), hash); err != nil || got.State == engine.StatePaused {
			t.Errorf("engine state = %v, %v; want it not paused", got.State, err)
		}
	})
}

// stuckEngine is an engine whose Remove ignores its context: it returns
// after 30 seconds, or when release is closed.
type stuckEngine struct {
	*fake.Engine
	entered chan struct{} // receives a value when Remove starts blocking
	release chan struct{}
}

func (e *stuckEngine) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	e.entered <- struct{}{}
	select {
	case <-e.release:
	case <-time.After(30 * time.Second):
	}
	return e.Engine.Remove(ctx, hash, deleteFiles)
}

func TestCloseDoesNotWaitForStuckOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := &stuckEngine{Engine: fake.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		t.Cleanup(func() { _ = eng.Close() })
		svc, log := startService(t, eng, newStore(t))
		hash := add(t, svc, "a")
		// Closed when the Remove returns. Cut short by Close, its result is
		// not under test.
		removed := make(chan struct{})
		go func() {
			defer close(removed)
			_ = svc.Remove(context.Background(), hash, false)
		}()
		synctest.Wait()
		select {
		case <-eng.entered:
		default:
			t.Fatal("Remove did not reach the engine")
		}
		// Released when the test ends, so the Remove does not outlive it.
		t.Cleanup(func() {
			close(eng.release)
			synctest.Wait()
			select {
			case <-removed:
			default:
				t.Error("the Remove did not return after its release")
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		start := time.Now()
		if err := svc.Close(ctx); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		// The drain timeout, then the 2s Close waits after cancelling: within
		// the shutdown limit of the daemon.
		if elapsed, want := time.Since(start), drainTimeout+2*time.Second; elapsed != want || elapsed > shutdownTimeout {
			t.Errorf("Close took %v, want %v, within %v", elapsed, want, shutdownTimeout)
		}
		for _, want := range []string{
			`msg="cancelling the operations still running" count=1`,
			`msg="operations did not return after cancelling, closing without them" count=1 waited=2s`,
		} {
			if !strings.Contains(log.String(), want) {
				t.Errorf("log does not contain %s:\n%s", want, log)
			}
		}
		select {
		case <-removed:
			t.Error("the Remove returned before Close, want it still running")
		default:
		}
	})
}

// blockingErrorStore is a store whose SetError blocks until its context is
// done, so the poll loop stays in it.
type blockingErrorStore struct {
	store.Store
	entered chan struct{} // receives a value when SetError starts blocking
	err     chan error    // receives the error SetError returns
}

func (b *blockingErrorStore) SetError(ctx context.Context, _ engine.InfoHash, _ string) error {
	b.entered <- struct{}{}
	<-ctx.Done()
	b.err <- ctx.Err()
	return ctx.Err()
}

func TestCloseCancelsPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		st := &blockingErrorStore{Store: newStore(t), entered: make(chan struct{}, 1), err: make(chan error, 1)}
		root := filepath.Join(t.TempDir(), "downloads")
		mkdir(t, root)
		var log syncBuffer
		svc, err := service.New(t.Context(), eng, st, service.Options{
			DownloadDir:        root,
			MaxActiveDownloads: 1,
			PollInterval:       pollInterval,
			Logger:             slog.New(slog.NewTextHandler(&log, nil)),
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		hash := add(t, svc, "a")
		if err := eng.Update(hash, func(st *engine.Status) {
			st.State = engine.StateError
			st.Error = "disk full"
		}); err != nil {
			t.Fatal(err)
		}
		nextPoll()
		select {
		case <-st.entered:
		default:
			t.Fatal("the poll did not save the error")
		}

		ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		start := time.Now()
		if err := svc.Close(ctx); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		// Cancelled, the poll returns at once: Close does not wait the 2s.
		if elapsed := time.Since(start); elapsed != drainTimeout {
			t.Errorf("Close took %v, want %v", elapsed, drainTimeout)
		}
		if err := <-st.err; !errors.Is(err, context.Canceled) {
			t.Errorf("the poll's store call returned %v, want context.Canceled", err)
		}
		if want := `msg="cancelling the operations still running" count=1`; !strings.Contains(log.String(), want) {
			t.Errorf("log does not contain %s:\n%s", want, &log)
		}
		if strings.Contains(log.String(), "closing without them") {
			t.Errorf("Close gave up on the cancelled poll:\n%s", &log)
		}
	})
}
