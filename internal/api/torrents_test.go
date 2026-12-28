package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// torrentAPI is the API on a real service, with the fake engine and a
// SQLite store in a temporary directory.
type torrentAPI struct {
	t    *testing.T
	c    *contract
	h    http.Handler
	svc  *service.Service
	eng  *fake.Engine
	root string // the download root
}

// newTorrentAPI returns the API on a service that lets limit torrents
// download at once. The poll loop stays out of the way. The rows are saved
// before the service starts, so it restores them.
func newTorrentAPI(t *testing.T, limit int, rows ...store.Torrent) *torrentAPI {
	t.Helper()
	eng := fake.New()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), sqlite.FileName), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, err := db.CreateTorrent(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(t.TempDir(), "downloads")
	if err := os.Mkdir(root, 0o750); err != nil {
		t.Fatal(err)
	}
	svc, err := service.New(t.Context(), eng, db, service.Options{
		DownloadDir:        root,
		MaxActiveDownloads: limit,
		PollInterval:       time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := svc.Close(context.Background()); err != nil {
			t.Errorf("close the service: %v", err)
		}
		_ = eng.Close()
		_ = db.Close()
	})
	h := NewServer(Options{APIKey: testAPIKey, Engine: svc, Torrents: svc, DownloadRoot: svc, Settings: svc}).Handler()
	return &torrentAPI{t: t, c: newContract(t), h: h, svc: svc, eng: eng, root: root}
}

// add adds a magnet link derived from seed under dir.
func (a *torrentAPI) add(seed, dir string) engine.InfoHash {
	a.t.Helper()
	tr, err := a.svc.Add(a.t.Context(), service.Source{Magnet: enginetest.Magnet(enginetest.Hash(seed), seed)}, dir, false)
	if err != nil {
		a.t.Fatal(err)
	}
	return tr.InfoHash
}

// get sends GET target with the API key through the contract check and
// returns the response.
func (a *torrentAPI) get(target string) *httptest.ResponseRecorder {
	a.t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("X-API-Key", testAPIKey)
	return a.c.serve(a.t, a.h, req)
}

// decode decodes a 200 response into v.
func decode(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
}

// wantError checks an error response.
func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code gen.ErrorCode) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, status, rec.Body)
	}
	if got := decodeError(t, rec).Code; got != code {
		t.Errorf("code = %q, want %q", got, code)
	}
}

// TestTrackerMessage reports the message of a tracker, and null without one.
func TestTrackerMessage(t *testing.T) {
	a := newTorrentAPI(t, 2)
	refused := a.add("refused", "")
	fine := a.add("fine", "")
	if err := a.eng.Update(refused, func(st *engine.Status) { st.TrackerMessage = "client not allowed" }); err != nil {
		t.Fatal(err)
	}
	var tr gen.Torrent
	decode(t, a.get("/api/v1/torrents/"+refused.String()), &tr)
	if tr.TrackerMessage == nil || *tr.TrackerMessage != "client not allowed" || tr.Error != nil {
		t.Errorf("trackerMessage, error = %v, %v; want the message and null", tr.TrackerMessage, tr.Error)
	}
	rec := a.get("/api/v1/torrents/" + fine.String())
	if !strings.Contains(rec.Body.String(), `"trackerMessage":null`) {
		t.Errorf("body = %s, want trackerMessage null", rec.Body)
	}
}

// TestEngineDown checks the API while the torrent client is down: the list
// stays, a change is a 503, and all is well once it is back.
func TestEngineDown(t *testing.T) {
	a := newTorrentAPI(t, 2)
	hash := a.add("one", "")
	pause := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/torrents/"+hash.String()+"/pause", nil)
		req.Header.Set("X-API-Key", testAPIKey)
		return a.c.serve(t, a.h, req)
	}
	a.eng.SetAvailable(false)
	if rec := a.get("/api/v1/health"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("health: status = %d, want 503", rec.Code)
	}
	var list []gen.Torrent
	decode(t, a.get("/api/v1/torrents"), &list)
	if len(list) != 1 || list[0].State != gen.TorrentStateMetadata {
		t.Errorf("list = %+v, want the torrent as last known", list)
	}
	wantError(t, pause(), http.StatusServiceUnavailable, gen.ErrorCodeEngineUnavailable)
	wantError(t, a.get("/api/v1/torrents/"+hash.String()+"/files"), http.StatusServiceUnavailable, gen.ErrorCodeEngineUnavailable)
	a.eng.SetAvailable(true)
	if rec := a.get("/api/v1/health"); rec.Code != http.StatusOK {
		t.Errorf("health after the outage: status = %d, want 200", rec.Code)
	}
	if rec := pause(); rec.Code >= 300 {
		t.Errorf("pause after the outage: status = %d; body: %s", rec.Code, rec.Body)
	}
}

func TestListTorrents(t *testing.T) {
	a := newTorrentAPI(t, 2)
	first := a.add("first", "Linux/Debian")
	paused := a.add("paused", "")
	queued := a.add("queued", "")
	if err := a.svc.Pause(t.Context(), paused); err != nil {
		t.Fatal(err)
	}
	// The pause freed a slot, so this one starts; the next waits.
	last := a.add("last", "")
	if err := a.svc.Remove(t.Context(), first, false); err != nil {
		t.Fatal(err)
	}
	again := a.add("again", "Linux/Debian")

	var list []gen.Torrent
	decode(t, a.get("/api/v1/torrents"), &list)
	type place struct {
		id    string
		pos   int
		state gen.TorrentState
	}
	got := make([]place, len(list))
	for i, tr := range list {
		got[i] = place{tr.Id, tr.QueuePosition, tr.State}
	}
	want := []place{
		{paused.String(), 2, gen.TorrentStatePaused},
		{queued.String(), 3, gen.TorrentStateMetadata},
		{last.String(), 4, gen.TorrentStateMetadata},
		{again.String(), 5, gen.TorrentStateQueued},
	}
	if !slices.Equal(got, want) {
		t.Errorf("GET /torrents =\n%v\nwant\n%v", got, want)
	}
	if tr := list[0]; !tr.Paused || tr.Name != "paused" || tr.Path != "" {
		t.Errorf("paused torrent = %+v, want paused, name paused, in the root", tr)
	}
	if tr := list[3]; tr.Paused || tr.Path != "Linux/Debian" || tr.CompletedAt != nil || tr.Error != nil {
		t.Errorf("queued torrent = %+v, want not paused, under Linux/Debian, completedAt and error null", tr)
	}

	t.Run("state filter", func(t *testing.T) {
		for state, want := range map[gen.TorrentState][]string{
			gen.TorrentStateMetadata: {queued.String(), last.String()},
			gen.TorrentStateQueued:   {again.String()},
			gen.TorrentStatePaused:   {paused.String()},
			gen.TorrentStateSeeding:  {},
		} {
			var list []gen.Torrent
			decode(t, a.get("/api/v1/torrents?state="+string(state)), &list)
			got := []string{}
			for _, tr := range list {
				got = append(got, tr.Id)
			}
			if !slices.Equal(got, want) {
				t.Errorf("?state=%s: %v, want %v", state, got, want)
			}
		}
	})

	t.Run("unknown state", func(t *testing.T) {
		for _, state := range []string{"stalled", "Seeding", ""} {
			wantError(t, a.get("/api/v1/torrents?state="+state), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
		}
	})
}

func TestListTorrentsEmpty(t *testing.T) {
	a := newTorrentAPI(t, 1)
	rec := a.get("/api/v1/torrents")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("GET /torrents with no torrents = %d %s, want 200 []", rec.Code, rec.Body)
	}
}

func TestGetTorrent(t *testing.T) {
	a := newTorrentAPI(t, 1)
	data, hash := enginetest.Torrent("debian.iso", 1000)
	if _, err := a.svc.Add(t.Context(), service.Source{Torrent: data}, "Linux", false); err != nil {
		t.Fatal(err)
	}
	if err := a.eng.Update(hash, func(st *engine.Status) {
		st.BytesCompleted, st.Progress, st.DownloadRate, st.UploadRate, st.Peers = 400, 0.4, 5000, 100, 3
	}); err != nil {
		t.Fatal(err)
	}

	// The id may come in either case; the answer has it in lowercase.
	for _, id := range []string{hash.String(), strings.ToUpper(hash.String())} {
		var tr gen.Torrent
		decode(t, a.get("/api/v1/torrents/"+id), &tr)
		want := gen.Torrent{
			Id: hash.String(), Name: "debian.iso", State: gen.TorrentStateDownloading, Path: "Linux",
			SizeBytes: 1000, DoneBytes: 400, Progress: 0.4, DownRate: 5000, UpRate: 100, Peers: 3,
			QueuePosition: 1, AddedAt: tr.AddedAt,
		}
		if tr.AddedAt.IsZero() || tr.AddedAt.Location() != time.UTC {
			t.Errorf("addedAt = %v, want a time in UTC", tr.AddedAt)
		}
		if fmt.Sprint(tr) != fmt.Sprint(want) {
			t.Errorf("GET /torrents/%s =\n%+v\nwant\n%+v", id, tr, want)
		}
	}

	t.Run("errors", func(t *testing.T) {
		for _, tc := range []struct {
			id     string
			status int
			code   gen.ErrorCode
		}{
			{"xyz", http.StatusBadRequest, gen.ErrorCodeInvalidInput},
			{hash.String()[:39], http.StatusBadRequest, gen.ErrorCodeInvalidInput},
			{strings.Repeat("g", 40), http.StatusBadRequest, gen.ErrorCodeInvalidInput},
			{enginetest.Hash("unknown").String(), http.StatusNotFound, gen.ErrorCodeNotFound},
		} {
			for _, suffix := range []string{"", "/files"} {
				wantError(t, a.get("/api/v1/torrents/"+tc.id+suffix), tc.status, tc.code)
			}
		}
	})

	t.Run("without API key", func(t *testing.T) {
		for _, target := range []string{"/api/v1/torrents", "/api/v1/torrents/" + hash.String(), "/api/v1/torrents/" + hash.String() + "/files"} {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			wantError(t, a.c.serve(t, a.h, req), http.StatusUnauthorized, gen.ErrorCodeUnauthorized)
		}
	})
}

func TestListTorrentFiles(t *testing.T) {
	a := newTorrentAPI(t, 10)
	data, hash := enginetest.MultiFileTorrent("album",
		enginetest.TorrentFile{Path: "cover.jpg", Size: 1000},
		enginetest.TorrentFile{Path: "disc 1/01.flac", Size: 4000},
		enginetest.TorrentFile{Path: "empty.txt", Size: 0},
	)
	if _, err := a.svc.Add(t.Context(), service.Source{Torrent: data}, "", false); err != nil {
		t.Fatal(err)
	}
	if err := a.eng.Update(hash, func(st *engine.Status) { st.BytesCompleted = 2000 }); err != nil {
		t.Fatal(err)
	}
	var files []gen.TorrentFile
	decode(t, a.get("/api/v1/torrents/"+hash.String()+"/files"), &files)
	want := []gen.TorrentFile{
		{Index: 0, Path: "album/cover.jpg", SizeBytes: 1000, DoneBytes: 1000, Progress: 1, Selected: true},
		{Index: 1, Path: "album/disc 1/01.flac", SizeBytes: 4000, DoneBytes: 1000, Progress: 0.25, Selected: true},
		{Index: 2, Path: "album/empty.txt", SizeBytes: 0, DoneBytes: 0, Progress: 1, Selected: true},
	}
	if !slices.Equal(files, want) {
		t.Errorf("GET /files =\n%+v\nwant\n%+v", files, want)
	}

	// A magnet link has no files until its metadata arrives: [], not null.
	rec := a.get("/api/v1/torrents/" + a.add("magnet", "").String() + "/files")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("GET /files of a magnet link = %d %s, want 200 []", rec.Code, rec.Body)
	}
}

// TestListTorrentsFast checks that the list of 50 torrents is answered within
// 20 ms: it reads the current state, not the store or the network.
func TestListTorrentsFast(t *testing.T) {
	const n, limit = 50, 20 * time.Millisecond
	a := newTorrentAPI(t, 5)
	for i := range n {
		a.add(fmt.Sprint("torrent ", i), fmt.Sprint("dir", i%7))
	}
	var list []gen.Torrent
	decode(t, a.get("/api/v1/torrents"), &list)
	if len(list) != n {
		t.Fatalf("GET /torrents has %d torrents, want %d", len(list), n)
	}
	// The handler alone: the contract check above is slower than it.
	for range 5 {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/torrents", nil)
		req.Header.Set("X-API-Key", testAPIKey)
		rec := httptest.NewRecorder()
		start := time.Now()
		a.h.ServeHTTP(rec, req)
		took := time.Since(start)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if took > limit {
			t.Errorf("GET /torrents with %d torrents took %v, want at most %v", n, took, limit)
		}
		t.Logf("GET /torrents with %d torrents took %v", n, took)
	}
}

// TestTorrentDTO checks the mapping of the service's torrent to the API's.
func TestTorrentDTO(t *testing.T) {
	budapest := time.FixedZone("CET", 3600)
	added := time.Date(2026, 12, 14, 8, 30, 0, 0, budapest)
	completed := added.Add(time.Hour)
	base := service.Torrent{
		Status: engine.Status{InfoHash: enginetest.Hash("dto"), Name: "x", AddedAt: added},
		Dir:    "a/b", QueuePos: 7,
	}

	t.Run("times in UTC", func(t *testing.T) {
		tr := base
		tr.State, tr.CompletedAt = engine.StateSeeding, completed
		dto := torrentDTO(tr)
		if dto.AddedAt.Location() != time.UTC || !dto.AddedAt.Equal(added) {
			t.Errorf("addedAt = %v, want %v in UTC", dto.AddedAt, added)
		}
		if dto.CompletedAt == nil || dto.CompletedAt.Location() != time.UTC || !dto.CompletedAt.Equal(completed) {
			t.Errorf("completedAt = %v, want %v in UTC", dto.CompletedAt, completed)
		}
		if dto.QueuePosition != 7 || dto.Path != "a/b" || dto.Id != tr.InfoHash.String() {
			t.Errorf("dto = %+v", dto)
		}
	})

	t.Run("error only in the error state", func(t *testing.T) {
		tr := base
		tr.State, tr.Error, tr.Paused = engine.StateError, "disk full", true
		if dto := torrentDTO(tr); dto.Error == nil || *dto.Error != "disk full" || !dto.Paused || dto.State != gen.TorrentStateError {
			t.Errorf("torrent in the error state = %+v, want error %q, paused", dto, "disk full")
		}
		tr.State = engine.StateQueued
		if dto := torrentDTO(tr); dto.Error != nil {
			t.Errorf("queued torrent with an old error: error = %q, want null", *dto.Error)
		}
	})

	t.Run("pause reason and uploaded bytes", func(t *testing.T) {
		tr := base
		tr.State, tr.PauseReason, tr.UploadedBytes = engine.StatePaused, service.PauseSeedLimit, 5<<30
		dto := torrentDTO(tr)
		if dto.PauseReason == nil || *dto.PauseReason != gen.PauseReasonSeedLimit || dto.UploadedBytes != 5<<30 {
			t.Errorf("torrent paused by a seed limit = %+v, want pauseReason seedLimit, %d bytes uploaded", dto, int64(5<<30))
		}
		tr.State, tr.PauseReason = engine.StateSeeding, ""
		if dto := torrentDTO(tr); dto.PauseReason != nil {
			t.Errorf("seeding torrent: pauseReason = %q, want null", *dto.PauseReason)
		}
	})

	t.Run("every pause reason is in the spec", func(t *testing.T) {
		for _, reason := range []service.PauseReason{service.PauseUser, service.PauseSeedLimit} {
			if !gen.PauseReason(reason).Valid() {
				t.Errorf("pause reason %q is not a PauseReason of the spec", reason)
			}
		}
	})

	t.Run("every state is in the spec", func(t *testing.T) {
		for _, state := range []engine.State{
			engine.StateMetadata, engine.StateQueued, engine.StateDownloading,
			engine.StateSeeding, engine.StatePaused, engine.StateError,
		} {
			if !gen.TorrentState(state).Valid() {
				t.Errorf("state %q is not a TorrentState of the spec", state)
			}
		}
	})
}
