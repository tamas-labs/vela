package qbittorrent

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// Get returns the status of one torrent.
func (e *Engine) Get(ctx context.Context, hash engine.InfoHash) (engine.Status, error) {
	ent, err := e.lookup(ctx, hash)
	if err != nil {
		return engine.Status{}, err
	}
	list, err := e.statuses(ctx, []*entry{ent}, qbt.InfoFilter{Hashes: []engine.InfoHash{e.state(ent).id}})
	if err != nil {
		return engine.Status{}, fmt.Errorf("get torrent %s: %w", hash, err)
	}
	if len(list) == 0 {
		return engine.Status{}, fmt.Errorf("%w: %s", engine.ErrNotFound, hash)
	}
	return list[0], nil
}

// List returns the status of every torrent, oldest first.
func (e *Engine) List(ctx context.Context) ([]engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	closed, entries := e.closed, slices.Clone(e.order)
	e.mu.Unlock()
	if closed {
		return nil, engine.ErrClosed
	}
	if len(entries) == 0 {
		return []engine.Status{}, nil
	}
	list, err := e.statuses(ctx, entries, qbt.InfoFilter{Tag: e.tag})
	if err != nil {
		return nil, fmt.Errorf("list torrents: %w", err)
	}
	return list, nil
}

// statuses returns the status of the entries, without those removed in the
// meantime. filter is the request that should find them all.
func (e *Engine) statuses(ctx context.Context, entries []*entry, filter qbt.InfoFilter) ([]engine.Status, error) {
	reports, err := e.reports(ctx, entries, filter)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	list := make([]engine.Status, 0, len(entries))
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, engine.ErrClosed
	}
	for _, ent := range entries {
		if ent.removed {
			continue
		}
		var report *qbt.Torrent
		if t, ok := reports[ent]; ok {
			report = &t
		}
		list = append(list, ent.status(report, now, e.settle))
	}
	return list, nil
}

// reports returns what qBittorrent reports of the entries, and notes their
// IDs. If filter does not find one of them, e.g. as its tag was removed in
// the WebUI or its ID has changed, it is looked for among all torrents.
func (e *Engine) reports(ctx context.Context, entries []*entry, filter qbt.InfoFilter) (map[*entry]qbt.Torrent, error) {
	reports := make(map[*entry]qbt.Torrent, len(entries))
	for _, f := range []qbt.InfoFilter{filter, {}} {
		list, err := e.client.Torrents(ctx, f)
		if err != nil {
			return nil, err
		}
		byHash := make(map[string]qbt.Torrent, len(list))
		for _, t := range list {
			if t.InfohashV1 != "" {
				byHash[t.InfohashV1] = t
			} else {
				byHash[t.Hash] = t
			}
		}
		for _, ent := range entries {
			if t, ok := byHash[ent.hash.String()]; ok {
				reports[ent] = t
			}
		}
		if len(reports) == len(entries) {
			break
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	for ent, t := range reports {
		if ent.idFinal {
			continue
		}
		id, err := engine.ParseInfoHash(t.Hash)
		if err != nil {
			return nil, fmt.Errorf("the ID qbittorrent gave torrent %s: %w", ent.hash, err)
		}
		ent.id, ent.idFinal = id, hasMetadata(t)
	}
	return reports, nil
}

// report returns what qBittorrent reports of one torrent, and whether it has
// it.
func (e *Engine) report(ctx context.Context, ent *entry) (qbt.Torrent, bool, error) {
	reports, err := e.reports(ctx, []*entry{ent}, qbt.InfoFilter{Hashes: []engine.InfoHash{e.state(ent).id}})
	t, ok := reports[ent]
	return t, ok, err
}

// phase is a state of qBittorrent, as far as the engine needs it.
type phase int

const (
	phaseDownloading phase = iota
	phaseSeeding
	phaseChecking
	phaseStopped
	phaseError
	phaseFilesMissing
)

// phases are the states of qBittorrent 5.x. One that is not here counts as
// downloading; hasMetadata and the sizes tell the rest.
var phases = map[string]phase{
	"metaDL":             phaseDownloading,
	"forcedMetaDL":       phaseDownloading,
	"downloading":        phaseDownloading,
	"forcedDL":           phaseDownloading,
	"stalledDL":          phaseDownloading,
	"queuedDL":           phaseDownloading,
	"allocating":         phaseDownloading,
	"uploading":          phaseSeeding,
	"forcedUP":           phaseSeeding,
	"stalledUP":          phaseSeeding,
	"queuedUP":           phaseSeeding,
	"moving":             phaseSeeding, // if every file is complete, see status
	"checkingDL":         phaseChecking,
	"checkingUP":         phaseChecking,
	"checkingResumeData": phaseChecking,
	"stoppedDL":          phaseStopped,
	"stoppedUP":          phaseStopped,
	"error":              phaseError,
	"unknown":            phaseError,
	"missingFiles":       phaseFilesMissing,
}

// hasMetadata tells whether qBittorrent has the metadata of a torrent.
// Without it the total size is -1.
func hasMetadata(t qbt.Torrent) bool { return t.TotalSize >= 0 }

// metadataName returns the name the metadata gives a torrent added from a
// magnet link; t.Name stays that of the link. With the content layout Add
// asks for, the content is SavePath/name, or SavePath/name/file.
func metadataName(t qbt.Torrent) string {
	rel, err := filepath.Rel(t.SavePath, t.ContentPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return t.Name
	}
	name, _, _ := strings.Cut(rel, "/")
	return name
}

// status combines what qBittorrent reports of the torrent, nil if it does
// not have it, with what the engine was asked for. The caller holds
// Engine.mu.
//
// For the time settle after a command the report may be from before it. The
// engine then trusts its own memory: a torrent it has just started is not
// paused, nor in error, whatever the report says.
func (ent *entry) status(t *qbt.Torrent, now time.Time, settle time.Duration) engine.Status {
	st := engine.Status{
		InfoHash: ent.hash,
		Name:     ent.name,
		SavePath: ent.savePath,
		AddedAt:  ent.addedAt,
	}
	fail := func(msg string) engine.Status {
		st.State, st.Error = engine.StateError, msg
		st.DownloadRate, st.UploadRate = 0, 0
		return st
	}
	if t == nil {
		return fail(errGone.Error())
	}

	recent := func(at time.Time) bool { return !at.IsZero() && now.Sub(at) < settle }
	known := hasMetadata(*t)
	if known {
		if ent.magnet {
			st.Name = metadataName(*t)
		}
		st.Size, st.BytesCompleted = t.Size, t.Completed
		if sel := ent.selection; recent(sel.at) && (!sel.added || sel.size != t.Size) {
			st.Size, st.BytesCompleted = sel.size, sel.completed
		}
		// After files were skipped, the report can count what is
		// downloaded of them for a moment.
		st.BytesCompleted = min(st.BytesCompleted, st.Size)
		if st.Size > 0 {
			st.Progress = float64(st.BytesCompleted) / float64(st.Size)
		}
	}
	st.DownloadRate, st.UploadRate = t.DLSpeed, t.UPSpeed
	st.BytesUploaded = t.Uploaded
	st.Peers = t.NumSeeds + t.NumLeechs

	ph := phases[t.State]
	settled := !recent(ent.changed)
	switch {
	case ent.err != "":
		return fail(ent.err)
	case ph == phaseFilesMissing && settled:
		return fail(engine.ErrFilesMissing.Error())
	case ph == phaseError && settled:
		return fail("qbittorrent stopped the torrent with an error, e.g. a failed write; its log has the reason")
	case ent.paused, ph == phaseStopped && settled && ent.pending == nil:
		// The second is a torrent stopped in the WebUI. One with pending
		// work is stopped by its stop condition, and goes on by itself.
		st.State = engine.StatePaused
		st.DownloadRate, st.UploadRate = 0, 0
	case !known:
		st.State = engine.StateMetadata
	case st.BytesCompleted >= st.Size && (ph == phaseSeeding || ph == phaseStopped) && !recent(ent.checked):
		st.State = engine.StateSeeding
	default:
		st.State = engine.StateDownloading
	}
	return st
}
