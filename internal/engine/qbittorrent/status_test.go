package qbittorrent

import (
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// TestStates maps every state of qBittorrent, for a torrent that is
// complete, one that is not, and a magnet link without metadata.
func TestStates(t *testing.T) {
	const (
		meta     = engine.StateMetadata
		down     = engine.StateDownloading
		seed     = engine.StateSeeding
		paused   = engine.StatePaused
		inError  = engine.StateError
		settle   = 5 * time.Second
		fullSize = 100
	)
	now := time.Now()
	for state, want := range map[string]struct{ noMeta, partial, complete engine.State }{
		"metaDL":             {meta, down, down},
		"forcedMetaDL":       {meta, down, down},
		"downloading":        {meta, down, down},
		"forcedDL":           {meta, down, down},
		"stalledDL":          {meta, down, down},
		"queuedDL":           {meta, down, down},
		"allocating":         {meta, down, down},
		"checkingDL":         {meta, down, down},
		"checkingUP":         {meta, down, down},
		"checkingResumeData": {meta, down, down},
		"uploading":          {meta, down, seed},
		"forcedUP":           {meta, down, seed},
		"stalledUP":          {meta, down, seed},
		"queuedUP":           {meta, down, seed},
		"moving":             {meta, down, seed},
		"stoppedDL":          {paused, paused, paused},
		"stoppedUP":          {paused, paused, paused},
		"error":              {inError, inError, inError},
		"missingFiles":       {inError, inError, inError},
		"unknown":            {inError, inError, inError},
		"a state to come":    {meta, down, down},
	} {
		for name, tt := range map[string]struct {
			report qbt.Torrent
			want   engine.State
		}{
			"no metadata": {qbt.Torrent{TotalSize: -1}, want.noMeta},
			"partial":     {qbt.Torrent{TotalSize: fullSize, Size: fullSize, Completed: 40}, want.partial},
			"complete":    {qbt.Torrent{TotalSize: fullSize, Size: fullSize, Completed: fullSize}, want.complete},
		} {
			tt.report.State = state
			tt.report.DLSpeed, tt.report.UPSpeed = 7, 8
			st := new(entry).status(&tt.report, now, settle)
			if st.State != tt.want {
				t.Errorf("%s, %s: State = %s, want %s", state, name, st.State, tt.want)
			}
			if (st.Error != "") != (st.State == inError) {
				t.Errorf("%s, %s: State, Error = %s, %q; want an error only in %s", state, name, st.State, st.Error, inError)
			}
			if idle := st.State == paused || st.State == inError; idle != (st.DownloadRate == 0 && st.UploadRate == 0) {
				t.Errorf("%s, %s: rates = %d, %d in state %s", state, name, st.DownloadRate, st.UploadRate, st.State)
			}
			if state == "missingFiles" && !strings.HasPrefix(st.Error, engine.ErrFilesMissing.Error()) {
				t.Errorf("Error = %q, want it to start with that of ErrFilesMissing", st.Error)
			}
		}
	}
	if len(phases) != 20 {
		t.Errorf("phases has %d states, want the 20 this test maps", len(phases))
	}
}

// TestOutdatedReport checks what the engine trusts more than a report that
// can be from before its last command.
func TestOutdatedReport(t *testing.T) {
	const settle = 5 * time.Second
	now := time.Now()
	recent, old := now.Add(-settle/2), now.Add(-2*settle)
	complete := func(state string) *qbt.Torrent {
		return &qbt.Torrent{State: state, TotalSize: 100, Size: 100, Completed: 100}
	}
	for name, tt := range map[string]struct {
		state           entryState
		report          *qbt.Torrent
		want            engine.State
		size, completed int64
	}{
		"just started":                    {entryState{changed: recent}, complete("stoppedUP"), engine.StateSeeding, 100, 100},
		"started, stopped in WebUI":       {entryState{changed: old}, complete("stoppedUP"), engine.StatePaused, 100, 100},
		"error cleared just now":          {entryState{changed: recent}, complete("missingFiles"), engine.StateDownloading, 100, 100},
		"error, started after the report": {entryState{changed: now.Add(10 * settle)}, complete("error"), engine.StateDownloading, 100, 100},
		"just paused":                     {entryState{paused: true}, complete("uploading"), engine.StatePaused, 100, 100},
		"own error, paused":               {entryState{paused: true, err: "x"}, complete("stoppedUP"), engine.StateError, 100, 100},
		"check just started":              {entryState{checked: recent, changed: recent}, complete("stalledUP"), engine.StateDownloading, 100, 100},
		"check long ago":                  {entryState{checked: old, changed: old}, complete("stalledUP"), engine.StateSeeding, 100, 100},
		"stopped for its metadata": {
			entryState{pending: &pendingWork{}},
			&qbt.Torrent{State: "stoppedDL", TotalSize: 100, Size: 100}, engine.StateDownloading, 100, 0,
		},
		"file selected again": {
			entryState{selection: selection{at: recent, size: 150, completed: 100}},
			complete("stalledUP"), engine.StateDownloading, 150, 100,
		},
		"old selection": {
			entryState{selection: selection{at: old, size: 150, completed: 100}},
			complete("stalledUP"), engine.StateSeeding, 100, 100,
		},
		"added, size outdated": {
			entryState{selection: selection{at: recent, size: 60, added: true}},
			complete("stalledDL"), engine.StateDownloading, 60, 0,
		},
		"added, size right": {
			entryState{selection: selection{at: recent, size: 100, added: true}},
			complete("stalledUP"), engine.StateSeeding, 100, 100,
		},
		"more completed than selected": {
			entryState{},
			&qbt.Torrent{State: "stalledUP", TotalSize: 100, Size: 60, Completed: 100},
			engine.StateSeeding, 60, 60,
		},
		"gone": {entryState{}, nil, engine.StateError, 0, 0},
	} {
		ent := &entry{entryState: tt.state}
		st := ent.status(tt.report, now, settle)
		if st.State != tt.want || st.Size != tt.size || st.BytesCompleted != tt.completed {
			t.Errorf("%s: State, Size, BytesCompleted = %s, %d, %d; want %s, %d, %d",
				name, st.State, st.Size, st.BytesCompleted, tt.want, tt.size, tt.completed)
		}
	}
}

func TestMetadataName(t *testing.T) {
	for content, want := range map[string]string{
		"/d/film":        "film",
		"/d/film/a.mkv":  "film",
		"/d/film.mkv":    "film.mkv",
		"/d/..film":      "..film",
		"/d":             "shown",
		"/elsewhere/abc": "shown",
		"":               "shown",
	} {
		if got := metadataName(qbt.Torrent{Name: "shown", SavePath: "/d", ContentPath: content}); got != want {
			t.Errorf("metadataName with content %q = %q, want %q", content, got, want)
		}
	}
}
