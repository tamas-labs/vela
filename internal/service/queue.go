package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// Pause stops a torrent until Resume. A queued torrent leaves the queue; a
// downloading one frees its slot for the next in the queue. Pausing a paused
// torrent is not an error. It returns an error matching engine.ErrNotFound
// for an unknown torrent.
func (s *Service) Pause(ctx context.Context, hash engine.InfoHash) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ent, err := s.lookupLocked(hash)
	if err != nil {
		return err
	}
	if ent.queued {
		// The engine holds it paused already.
		s.dequeueLocked(hash)
		ent.queued, ent.paused = false, true
		return nil
	}
	if err := s.eng.Pause(ctx, hash); err != nil {
		return fmt.Errorf("pause torrent: %w", err)
	}
	ent.paused = true
	s.startQueuedLocked(ctx)
	return nil
}

// Resume restarts a paused torrent, or a torrent stopped by an error. A
// complete torrent goes back to seeding at once; one that still has data to
// download is queued if MaxActiveDownloads torrents are already downloading.
// Resuming a running or queued torrent is not an error. It returns an error
// matching engine.ErrNotFound for an unknown torrent.
func (s *Service) Resume(ctx context.Context, hash engine.InfoHash) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ent, err := s.lookupLocked(hash)
	if err != nil {
		return err
	}
	if ent.queued {
		return nil
	}
	st, err := s.eng.Get(ctx, hash)
	if err != nil {
		return fmt.Errorf("resume torrent: %w", err)
	}
	if !ent.paused && st.State != engine.StateError {
		return nil
	}

	if !complete(st) {
		active, err := s.activeLocked(ctx)
		if err != nil {
			return err
		}
		if active >= s.maxActive {
			if !ent.paused {
				// Stopped by an error: hold it in the engine until its turn.
				if err := s.eng.Pause(ctx, hash); err != nil {
					return fmt.Errorf("queue torrent: %w", err)
				}
			}
			ent.paused, ent.queued = false, true
			s.queue = append(s.queue, hash)
			s.logger.Info("torrent queued", "hash", hash, "name", st.Name, "position", len(s.queue))
			return nil
		}
	}
	if err := s.eng.Resume(ctx, hash); err != nil {
		return fmt.Errorf("resume torrent: %w", err)
	}
	ent.paused = false
	return nil
}

// Remove takes the torrent out of the engine, and of the queue if it waits
// there; see engine.Engine.Remove for deleteFiles. A freed slot goes to the
// next torrent in the queue.
func (s *Service) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.lookupLocked(hash); err != nil {
		return err
	}
	if err := s.eng.Remove(ctx, hash, deleteFiles); err != nil && !errors.Is(err, engine.ErrNotFound) {
		return fmt.Errorf("remove torrent: %w", err)
	}
	delete(s.torrents, hash)
	s.dequeueLocked(hash)
	s.startQueuedLocked(ctx)
	return nil
}

// SetMaxActiveDownloads changes the limit at run time. Raising it starts
// queued torrents at once. Lowering it stops no running download: the queue
// starts no new one until the active ones drop below the new limit.
func (s *Service) SetMaxActiveDownloads(ctx context.Context, n int) error {
	if n < 1 {
		return fmt.Errorf("%w: MaxActiveDownloads %d, want at least 1", engine.ErrInvalidInput, n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxActive = n
	s.logger.Info("download limit changed", "max_active_downloads", n)
	s.startQueuedLocked(ctx)
	return nil
}

// lookupLocked returns the entry of a torrent the service added. The caller
// holds s.mu.
func (s *Service) lookupLocked(hash engine.InfoHash) (*entry, error) {
	ent, ok := s.torrents[hash]
	if !ok {
		return nil, fmt.Errorf("%s: %w", hash, engine.ErrNotFound)
	}
	return ent, nil
}

// dequeueLocked takes hash out of the queue. The caller holds s.mu.
func (s *Service) dequeueLocked(hash engine.InfoHash) {
	s.queue = slices.DeleteFunc(s.queue, func(h engine.InfoHash) bool { return h == hash })
}

// activeLocked counts the torrents that take a download slot: running (not
// queued, not paused by the user) and in StateMetadata or StateDownloading.
// The caller holds s.mu.
func (s *Service) activeLocked(ctx context.Context) (int, error) {
	sts, err := s.eng.List(ctx)
	if err != nil {
		return 0, fmt.Errorf("count active downloads: %w", err)
	}
	n := 0
	for _, st := range sts {
		ent, ok := s.torrents[st.InfoHash]
		if !ok || ent.queued || ent.paused {
			continue
		}
		if st.State == engine.StateMetadata || st.State == engine.StateDownloading {
			n++
		}
	}
	return n, nil
}

// startQueuedLocked starts queued torrents, oldest first, while there are
// free slots. A failure is logged, not returned: the call that freed the slot
// has succeeded, and the next poll tries again. The caller holds s.mu.
func (s *Service) startQueuedLocked(ctx context.Context) {
	if len(s.queue) == 0 {
		return
	}
	active, err := s.activeLocked(ctx)
	if err != nil {
		s.logger.Warn("download queue", "err", err)
		return
	}
	for active < s.maxActive && len(s.queue) > 0 {
		hash := s.queue[0]
		if err := s.eng.Resume(ctx, hash); err != nil {
			if !errors.Is(err, engine.ErrNotFound) {
				s.logger.Warn("start queued torrent", "hash", hash, "err", err)
				return
			}
			// Gone from the engine: drop it and go on with the next.
			delete(s.torrents, hash)
		} else {
			s.torrents[hash].queued = false
			active++
			s.logger.Info("torrent started from the queue", "hash", hash, "waiting", len(s.queue)-1)
		}
		s.queue = slices.Delete(s.queue, 0, 1)
	}
}

// poll starts queued torrents when a download finishes or fails, which the
// engine does not announce. It returns when Close is called.
func (s *Service) poll(interval time.Duration) {
	defer close(s.done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.mu.Lock()
			s.startQueuedLocked(ctx)
			s.mu.Unlock()
		}
	}
}

// complete reports whether every byte of a torrent with metadata is there:
// resumed, it seeds and takes no download slot.
func complete(st engine.Status) bool {
	return st.Size > 0 && st.BytesCompleted >= st.Size
}
