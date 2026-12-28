package qbittorrent

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

const (
	// defaultTrackerInterval is how often at most the engine asks for the
	// trackers of one torrent.
	defaultTrackerInterval = time.Minute
	// maxTrackerMessage bounds the message of a tracker, in characters.
	maxTrackerMessage = 200
)

// trackerFails reports whether an announce of the torrent failed. Another
// tracker of it may still work; torrents/trackers tells.
func trackerFails(t *qbt.Torrent) bool {
	return t.HasTrackerError || t.HasOtherAnnounceError
}

// trackerCheck is a torrent whose trackers are to be asked for.
type trackerCheck struct {
	ent *entry
	id  engine.InfoHash
}

// watchTrackers looks, every interval, for running torrents with a failed
// announce in the snapshot, and asks qBittorrent for the message of their
// trackers. It returns when ctx is cancelled.
func (e *Engine) watchTrackers(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			for _, c := range e.trackerChecks(now) {
				e.checkTrackers(ctx, c)
			}
		}
	}
}

// trackerChecks returns the torrents whose trackers are due, and notes that
// they are asked for now.
func (e *Engine) trackerChecks(now time.Time) []trackerCheck {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.available {
		return nil
	}
	var due []trackerCheck
	for _, ent := range e.order {
		if ent.report == nil || !trackerFails(ent.report) || now.Sub(ent.trackersAsked) < e.trackerInterval {
			continue
		}
		switch e.statusLocked(ent).State {
		case engine.StateMetadata, engine.StateDownloading, engine.StateSeeding:
			ent.trackersAsked = now
			due = append(due, trackerCheck{ent, ent.id})
		}
	}
	return due
}

// checkTrackers notes the message of the trackers of a torrent.
func (e *Engine) checkTrackers(ctx context.Context, c trackerCheck) {
	trackers, err := e.client.Trackers(ctx, c.id)
	if err != nil {
		e.logger.Debug("cannot ask qbittorrent for the trackers of a torrent", "hash", c.ent.hash, "err", err)
		return
	}
	msg := trackerMessage(trackers)
	changed := false
	e.update(c.ent, func(s *entryState) {
		changed = s.trackerMessage != msg
		s.trackerMessage = msg
	})
	if changed && msg != "" {
		e.logger.Warn("no tracker of the torrent works", "hash", c.ent.hash, "name", c.ent.name, "message", msg)
	}
}

// trackerMessage tells why no tracker works: the message of a tracker that
// answered with an error, or else of one that did not work in another way.
// It is empty if a tracker works, or none has failed yet. It never holds the
// URL of the tracker, in which a private tracker has the user's passkey.
func trackerMessage(trackers []qbt.Tracker) string {
	// The statuses that count, the most telling first.
	failures := []struct {
		status  qbt.TrackerStatus
		unnamed string // if the message is empty
	}{
		{qbt.TrackerError, "the tracker refused the torrent without a reason"},
		{qbt.TrackerNotWorking, "the tracker does not work"},
		{qbt.TrackerUnreachable, "the tracker cannot be reached"},
	}
	best, msg := len(failures), ""
	for _, t := range trackers {
		if strings.HasPrefix(t.URL, "** [") {
			continue // DHT, PeX and LSD
		}
		if t.Status == qbt.TrackerWorking {
			return ""
		}
		for i, f := range failures[:best] {
			if t.Status == f.status {
				best, msg = i, cleanMessage(t.Msg)
				if msg == "" {
					msg = f.unnamed
				}
				break
			}
		}
	}
	return msg
}

// cleanMessage puts the text of a tracker on one line of bounded length.
func cleanMessage(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(strings.ToValidUTF8(s, "�"))
	if r := []rune(s); len(r) > maxTrackerMessage {
		s = string(r[:maxTrackerMessage]) + "…"
	}
	return s
}
