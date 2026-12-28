package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// maxRetryWait bounds the wait between two attempts to connect to a
// qBittorrent that is down.
const maxRetryWait = 30 * time.Second

// snapshot is what qBittorrent last reported of the torrents, by their ID in
// the WebAPI, and when it was asked for: what it holds is at least as recent.
// It has the torrents of the engine and those with its tag, no others.
type snapshot struct {
	at       time.Time
	torrents map[string]*qbt.Torrent
}

// syncLoop keeps the snapshot up to date: every interval it asks for the
// changes. When qBittorrent does not answer, it marks the engine unavailable
// and connects again, waiting longer after each failure. The snapshot stays
// as it was meanwhile. It returns when ctx is cancelled.
func (e *Engine) syncLoop(ctx context.Context, interval time.Duration) {
	failures := 0
	var since time.Time // the start of the outage
	var cause string    // the last one that was logged
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		err := e.sync(ctx, failures > 0)
		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			if failures > 0 {
				e.logger.Info("qbittorrent is available again", "after", time.Since(since).Round(time.Second))
			}
			failures, cause = 0, ""
			timer.Reset(interval)
			continue
		}
		e.mu.Lock()
		e.available = false
		e.mu.Unlock()
		if failures == 0 {
			since = time.Now()
		}
		failures++
		wait := retryWait(interval, failures)
		if c := outageCause(err); c != cause {
			cause = c
			e.logger.Warn("qbittorrent is not available, trying again", "err", err)
		} else {
			e.logger.Debug("qbittorrent is still not available", "err", err, "next_try", wait)
		}
		timer.Reset(wait)
	}
}

// retryWait is the wait after the given number of failures in a row: the
// first is one interval, and each further one doubles it, up to
// maxRetryWait.
func retryWait(interval time.Duration, failures int) time.Duration {
	return min(interval<<min(failures-1, 10), maxRetryWait)
}

// outageCause is the kind of err, for logging each kind of an outage once:
// the errors themselves differ from try to try.
func outageCause(err error) string {
	for _, kind := range []error{qbt.ErrLoginFailed, qbt.ErrBanned, qbt.ErrUnsupportedVersion, qbt.ErrUnreachable} {
		if errors.Is(err, kind) {
			return kind.Error()
		}
	}
	return err.Error()
}

// sync gets the changes since the last sync into the snapshot; the engine is
// available then. With reconnect it prepares qBittorrent again first, and
// gets everything. Only New and syncLoop call it, one at a time.
func (e *Engine) sync(ctx context.Context, reconnect bool) error {
	if reconnect {
		e.rid = 0
		if _, err := e.connect(ctx); err != nil {
			return err
		}
	}
	rid := e.rid
	e.rid = 0 // so that after an error the next sync gets everything
	at := time.Now()
	data, err := e.client.MainData(ctx, rid)
	if err != nil {
		return fmt.Errorf("get the state of the torrents: %w", err)
	}
	if data.FullUpdate && rid != 0 {
		// The session is a new one: qBittorrent may have restarted between
		// two rounds.
		e.logger.Info("qbittorrent started a new session, checking its preferences")
		if _, err := e.connect(ctx); err != nil {
			return err
		}
	}
	data.FullUpdate = data.FullUpdate || rid == 0
	if err := e.apply(data, at); err != nil {
		return fmt.Errorf("get the state of the torrents: %w", err)
	}
	e.rid = data.RID
	return nil
}

// apply merges data, asked for at the time at, into the snapshot, and points
// the torrents of the engine to it.
func (e *Engine) apply(data qbt.MainData, at time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	torrents := e.snapshot.torrents
	if data.FullUpdate || torrents == nil {
		torrents = make(map[string]*qbt.Torrent)
	}
	for id, update := range data.Torrents {
		t, ok := torrents[id]
		if !ok {
			t = &qbt.Torrent{Hash: id}
		}
		if err := update.ApplyTo(t); err != nil {
			return fmt.Errorf("torrent %s: %w", id, err)
		}
		if e.keepsLocked(t) {
			torrents[id] = t
		} else {
			delete(torrents, id)
		}
	}
	for _, id := range data.TorrentsRemoved {
		delete(torrents, id)
	}
	e.snapshot = snapshot{at: at, torrents: torrents}
	e.available = true
	for _, ent := range e.order {
		e.linkLocked(ent)
	}
	return nil
}

// keepsLocked tells whether the snapshot keeps t: it has the tag of the
// engine, or the engine added it and the tag was removed in the WebUI.
// Without a hash it is a part of a torrent that was not kept before.
func (e *Engine) keepsLocked(t *qbt.Torrent) bool {
	if t.InfohashV1 == "" {
		return false
	}
	if t.HasTag(e.tag) {
		return true
	}
	hash, err := engine.ParseInfoHash(t.InfohashV1)
	return err == nil && e.torrents[hash] != nil
}

// linkLocked sets the report of ent to what the snapshot has of it. A torrent
// that is not in the snapshot keeps its last report for the settle time: it
// may be one that was only just added. Then it counts as gone.
func (e *Engine) linkLocked(ent *entry) {
	t := e.snapshot.find(ent)
	if t != nil {
		ent.report, ent.missingSince = t, time.Time{}
		ent.uploaded = max(ent.uploaded, t.Uploaded)
		ent.identify(*t)
		if !trackerFails(t) {
			ent.trackerMessage = ""
		}
		return
	}
	switch at := e.snapshot.at; {
	case ent.report == nil:
	case ent.missingSince.IsZero():
		ent.missingSince = at
	case at.Sub(ent.missingSince) >= e.settle:
		ent.report = nil
		e.logger.Warn("a torrent is gone from qbittorrent", "hash", ent.hash, "name", ent.name)
	}
}

// find returns the torrent of ent, nil if the snapshot does not have it. The
// ID of a hybrid torrent can have changed since ent.id was noted.
func (s snapshot) find(ent *entry) *qbt.Torrent {
	if t := s.torrents[ent.id.String()]; t != nil && isTorrent(*t, ent.hash) {
		return t
	}
	for _, t := range s.torrents {
		if isTorrent(*t, ent.hash) {
			return t
		}
	}
	return nil
}
