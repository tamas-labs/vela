package anacrolix

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// Rates are measured by sampling the byte counters of every torrent once per
// sampleInterval and averaging over the last rateWindow intervals.
const (
	defaultSampleInterval = time.Second
	rateWindow            = 5
)

// sample is a reading of a torrent's cumulative byte counters.
type sample struct {
	at       time.Time
	down, up int64
}

// rateMeter keeps the last rateWindow+1 samples in a fixed ring, so a
// torrent's memory for rates does not grow.
type rateMeter struct {
	ring [rateWindow + 1]sample
	n    int // samples stored, at most len(ring)
	next int // index of the next write
}

func (m *rateMeter) add(s sample) {
	m.ring[m.next] = s
	m.next = (m.next + 1) % len(m.ring)
	m.n = min(m.n+1, len(m.ring))
}

// rates returns the average download and upload rate in bytes per second
// between the oldest and the newest sample; zero with fewer than two.
func (m *rateMeter) rates() (down, up int64) {
	if m.n < 2 {
		return 0, 0
	}
	newest := m.ring[(m.next-1+len(m.ring))%len(m.ring)]
	oldest := m.ring[(m.next-m.n+len(m.ring))%len(m.ring)]
	dt := newest.at.Sub(oldest.at)
	if dt <= 0 {
		return 0, 0
	}
	perSecond := func(delta int64) int64 {
		if delta <= 0 {
			return 0
		}
		return int64(float64(delta) * float64(time.Second) / float64(dt))
	}
	return perSecond(newest.down - oldest.down), perSecond(newest.up - oldest.up)
}

// every calls f with the time of each tick, once per interval, until stop
// is closed. The engine runs its sampler with it: f is Engine.sample.
func every(interval time.Duration, stop <-chan struct{}, f func(now time.Time)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			f(now)
		}
	}
}

// sample reads the byte counters of every torrent. The client is queried
// without holding e.mu.
func (e *Engine) sample(now time.Time) {
	e.mu.Lock()
	entries := slices.Clone(e.order)
	e.mu.Unlock()

	samples := make([]sample, len(entries))
	for i, ent := range entries {
		stats := ent.t.Stats()
		samples[i] = sample{at: now, down: stats.BytesReadData.Int64(), up: stats.BytesWrittenData.Int64()}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	for i, ent := range entries {
		ent.meter.add(samples[i])
	}
}

// setError puts the torrent in the error state, keeping the first error,
// and stops its download. The client calls it on a failed write, and
// downloadWhenReady when the files of a completed torrent are missing.
func (e *Engine) setError(ent *entry, err error) {
	e.mu.Lock()
	first := ent.err == ""
	if first {
		ent.err = err.Error()
	}
	e.mu.Unlock()
	if first {
		e.logger.Error("torrent stopped", "hash", ent.hash, "err", err)
	}
	ent.t.DisallowDataDownload()
}

// Get returns the status of one torrent.
func (e *Engine) Get(ctx context.Context, hash engine.InfoHash) (engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return engine.Status{}, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return engine.Status{}, engine.ErrClosed
	}
	ent, ok := e.torrents[hash]
	if !ok {
		e.mu.Unlock()
		return engine.Status{}, fmt.Errorf("%w: %s", engine.ErrNotFound, hash)
	}
	snap := ent.snapshot()
	e.mu.Unlock()
	return ent.status(snap), nil
}

// List returns the status of every torrent, oldest first. It reads local
// state only.
func (e *Engine) List(ctx context.Context) ([]engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, engine.ErrClosed
	}
	entries := slices.Clone(e.order)
	snaps := make([]snapshot, len(entries))
	for i, ent := range entries {
		snaps[i] = ent.snapshot()
	}
	e.mu.Unlock()

	list := make([]engine.Status, len(entries))
	for i, ent := range entries {
		list[i] = ent.status(snaps[i])
	}
	return list, nil
}

// snapshot is the part of an entry guarded by Engine.mu.
type snapshot struct {
	down, up  int64
	err       string
	paused    bool
	verifying bool
	skip      []bool
}

// snapshot copies the guarded fields; the caller holds Engine.mu. A paused
// torrent moves no data, so its rates are zero.
func (ent *entry) snapshot() snapshot {
	snap := snapshot{err: ent.err, paused: ent.paused, verifying: ent.verifying, skip: ent.skip}
	if !ent.paused {
		snap.down, snap.up = ent.meter.rates()
	}
	return snap
}

// status combines snap with what the client knows of the torrent. It does
// not wait for the network. With files skipped the size, the progress and
// the completion are those of the selected files: anacrolix counts every
// file.
func (ent *entry) status(snap snapshot) engine.Status {
	stats := ent.t.Stats()
	st := engine.Status{
		InfoHash:      ent.hash,
		Name:          ent.name(),
		DownloadRate:  snap.down,
		UploadRate:    snap.up,
		BytesUploaded: stats.BytesWrittenData.Int64(),
		Peers:         stats.ActivePeers,
		SavePath:      ent.savePath,
		AddedAt:       ent.addedAt,
		Error:         snap.err,
	}
	info := ent.t.Info()
	complete := false
	if info != nil {
		if snap.skip != nil {
			st.Size, st.BytesCompleted = selectedProgress(ent.t, snap.skip)
			complete = st.BytesCompleted >= st.Size
		} else {
			st.Size = ent.t.Length()
			st.BytesCompleted = ent.t.BytesCompleted()
			complete = ent.t.Complete().Bool()
		}
		if st.Size > 0 {
			st.Progress = float64(st.BytesCompleted) / float64(st.Size)
		}
	}
	switch {
	case snap.err != "":
		st.State = engine.StateError
	case snap.paused:
		st.State = engine.StatePaused
	case info == nil:
		st.State = engine.StateMetadata
	case complete && !snap.verifying:
		// Between two pieces of a check anacrolix reports the torrent
		// complete; it is not known to be until the check ends.
		st.State = engine.StateSeeding
	default:
		st.State = engine.StateDownloading
	}
	return st
}
