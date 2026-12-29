package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// mkdirs creates the folders under the download root.
func (a *torrentAPI) mkdirs(dirs ...string) {
	a.t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(a.root, filepath.FromSlash(dir)), 0o750); err != nil {
			a.t.Fatal(err)
		}
	}
}

// folders lists target and returns the answer.
func (a *torrentAPI) folders(target string) []gen.Folder {
	a.t.Helper()
	var got []gen.Folder
	decode(a.t, a.get(target), &got)
	return got
}

func TestListFolders(t *testing.T) {
	a := newTorrentAPI(t, 1)
	a.mkdirs("Filmek", "Sorozatok/Valami/S01", "Sorozatok/Más/@eaDir", "@eaDir", "#recycle", ".git", "Sorozatok/#recycle")
	if err := os.WriteFile(filepath.Join(a.root, "notes.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Filmek", filepath.Join(a.root, "link")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		target string
		want   []gen.Folder
	}{
		{"/api/v1/folders", []gen.Folder{{Name: "Filmek", Path: "Filmek"}, {Name: "Sorozatok", Path: "Sorozatok", HasChildren: true}}},
		{"/api/v1/folders?path=", []gen.Folder{{Name: "Filmek", Path: "Filmek"}, {Name: "Sorozatok", Path: "Sorozatok", HasChildren: true}}},
		{"/api/v1/folders?path=Sorozatok", []gen.Folder{
			{Name: "Más", Path: "Sorozatok/Más"},
			{Name: "Valami", Path: "Sorozatok/Valami", HasChildren: true},
		}},
		{"/api/v1/folders?path=Sorozatok%2FValami", []gen.Folder{{Name: "S01", Path: "Sorozatok/Valami/S01"}}},
		{"/api/v1/folders?path=Sorozatok%2FValami%2FS01", []gen.Folder{}},
	} {
		got := a.folders(tc.target)
		if got == nil || !slices.Equal(got, tc.want) {
			t.Errorf("GET %s = %+v, want %+v", tc.target, got, tc.want)
		}
	}

	for target, want := range map[string]struct {
		status int
		code   gen.ErrorCode
	}{
		"/api/v1/folders?path=..":                     {http.StatusBadRequest, gen.ErrorCodeInvalidPath},
		"/api/v1/folders?path=Filmek%2F..%2F..":       {http.StatusBadRequest, gen.ErrorCodeInvalidPath},
		"/api/v1/folders?path=%2Fetc":                 {http.StatusBadRequest, gen.ErrorCodeInvalidPath},
		"/api/v1/folders?path=link":                   {http.StatusBadRequest, gen.ErrorCodeInvalidPath},
		"/api/v1/folders?path=notes.txt":              {http.StatusBadRequest, gen.ErrorCodeInvalidPath},
		"/api/v1/folders?path=Hi%C3%A1nyzik":          {http.StatusNotFound, gen.ErrorCodeNotFound},
		"/api/v1/folders?path=Filmek%2FHi%C3%A1nyzik": {http.StatusNotFound, gen.ErrorCodeNotFound},
	} {
		t.Run(target, func(t *testing.T) {
			wantError(t, a.get(target), want.status, want.code)
		})
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/folders", nil)
	wantError(t, a.c.serve(t, a.h, req), http.StatusUnauthorized, gen.ErrorCodeUnauthorized)
}

// TestStats checks the totals against the torrent list, in every state.
func TestStats(t *testing.T) {
	a := newTorrentAPI(t, 4)
	downloading := a.add("downloading", "")
	a.add("metadata", "")
	seeding := a.add("seeding", "")
	broken := a.add("error", "")
	a.add("queued", "")
	paused := a.add("paused", "")
	if err := a.svc.Pause(t.Context(), paused); err != nil {
		t.Fatal(err)
	}
	for hash, fn := range map[engine.InfoHash]func(*engine.Status){
		downloading: func(st *engine.Status) {
			st.State, st.Size, st.BytesCompleted, st.DownloadRate, st.UploadRate = engine.StateDownloading, 1000, 400, 5000, 70
		},
		seeding: func(st *engine.Status) {
			st.State, st.Size, st.BytesCompleted, st.UploadRate = engine.StateSeeding, 1000, 1000, 300
		},
		broken: func(st *engine.Status) { st.State, st.Error = engine.StateError, "disk full" },
	} {
		if err := a.eng.Update(hash, fn); err != nil {
			t.Fatal(err)
		}
	}

	var list []gen.Torrent
	decode(t, a.get("/api/v1/torrents"), &list)
	var want gen.Stats
	for _, tr := range list {
		want.DownRate += tr.DownRate
		want.UpRate += tr.UpRate
		if err := count(&want.Torrents, tr.State); err != nil {
			t.Fatal(err)
		}
	}
	if one := (gen.StateCounts{Metadata: 1, Queued: 1, Downloading: 1, Seeding: 1, Paused: 1, Error: 1}); want.Torrents != one {
		t.Fatalf("the list has %+v, want one torrent in each state", want.Torrents)
	}

	var got gen.Stats
	decode(t, a.get("/api/v1/stats"), &got)
	if got.DownRate != want.DownRate || got.UpRate != want.UpRate || got.Torrents != want.Torrents {
		t.Errorf("stats = %d down, %d up, %+v; want %d, %d, %+v from the list",
			got.DownRate, got.UpRate, got.Torrents, want.DownRate, want.UpRate, want.Torrents)
	}
	if got.DownRate != 5000 || got.UpRate != 370 {
		t.Errorf("stats rates = %d down, %d up; want 5000 and 370", got.DownRate, got.UpRate)
	}

	sp, err := a.svc.Space(t.Context())
	switch {
	case runtime.GOOS != "linux":
		if got.FreeBytes != nil || got.TotalBytes != nil {
			t.Errorf("stats space on %s = %v, %v; want null", runtime.GOOS, got.FreeBytes, got.TotalBytes)
		}
	case err != nil:
		t.Fatal(err)
	case got.FreeBytes == nil || got.TotalBytes == nil:
		t.Errorf("stats space = %v, %v; want numbers", got.FreeBytes, got.TotalBytes)
	case *got.TotalBytes != sp.Total || *got.FreeBytes > sp.Total:
		t.Errorf("stats space = %d free of %d; want at most %d of %d", *got.FreeBytes, *got.TotalBytes, sp.Total, sp.Total)
	}
}

// TestStatsEmpty checks that every state is counted, zeros included.
func TestStatsEmpty(t *testing.T) {
	a := newTorrentAPI(t, 1)
	rec := a.get("/api/v1/stats")
	var got map[string]any
	decode(t, rec, &got)
	counts, ok := got["torrents"].(map[string]any)
	if !ok {
		t.Fatalf("torrents = %v, want an object", got["torrents"])
	}
	for _, state := range []string{"metadata", "queued", "downloading", "seeding", "paused", "error"} {
		if n, ok := counts[state].(float64); !ok || n != 0 {
			t.Errorf("torrents.%s = %v, want 0", state, counts[state])
		}
	}
	if got["downRate"] != 0.0 || got["upRate"] != 0.0 {
		t.Errorf("rates = %v down, %v up; want 0", got["downRate"], got["upRate"])
	}
	if got["altSpeedActive"] != false {
		t.Errorf("altSpeedActive = %v, want false", got["altSpeedActive"])
	}
	if got["lowDiskSpaceActive"] != false {
		t.Errorf("lowDiskSpaceActive = %v, want false", got["lowDiskSpaceActive"])
	}
}

// TestStatsEngine checks that /stats describes the torrent client, with a null
// warning if there is none.
func TestStatsEngine(t *testing.T) {
	a := newTorrentAPI(t, 1)
	for _, tc := range []struct {
		info engine.Info
		want map[string]any
	}{
		{
			engine.Info{Name: "qbittorrent", Version: "v5.3.2"},
			map[string]any{"name": "qbittorrent", "version": "v5.3.2", "warning": nil},
		},
		{
			engine.Info{Name: "qbittorrent", Version: "v5.4.0rc1", Warning: "a pre-release"},
			map[string]any{"name": "qbittorrent", "version": "v5.4.0rc1", "warning": "a pre-release"},
		},
	} {
		a.eng.SetInfo(tc.info)
		var got map[string]any
		decode(t, a.get("/api/v1/stats"), &got)
		if !reflect.DeepEqual(got["engine"], tc.want) {
			t.Errorf("engine of the stats = %v, want %v", got["engine"], tc.want)
		}
	}
}

// TestStatsAltSpeedActive checks that /stats reports the alternative rate
// limits while they apply.
func TestStatsAltSpeedActive(t *testing.T) {
	a := newTorrentAPI(t, 1)
	stats := func() bool {
		t.Helper()
		var got gen.Stats
		decode(t, a.get("/api/v1/stats"), &got)
		return got.AltSpeedActive
	}
	if stats() {
		t.Error("altSpeedActive = true before the alternative limits are on")
	}
	// Every day, the whole day: they apply whenever the test runs.
	decode(t, a.patchSettings(`{"altSpeed": {"enabled": true, "from": "00:00", "to": "00:00"}}`), &gen.Settings{})
	if !stats() {
		t.Error("altSpeedActive = false while the alternative limits apply")
	}
	decode(t, a.patchSettings(`{"altSpeed": {"enabled": false}}`), &gen.Settings{})
	if stats() {
		t.Error("altSpeedActive = true after the alternative limits are off")
	}
}

// stubSettings are the settings of svc, but AltSpeedActive and
// LowDiskSpaceActive fail with err.
type stubSettings struct {
	svc Settings
	err error
}

func (s stubSettings) Settings(ctx context.Context) (service.Settings, error) {
	return s.svc.Settings(ctx)
}

func (s stubSettings) UpdateSettings(ctx context.Context, p service.SettingsPatch) (service.Settings, error) {
	return s.svc.UpdateSettings(ctx, p)
}

func (s stubSettings) AltSpeedActive(context.Context) (bool, error) {
	return false, s.err
}

func (s stubSettings) LowDiskSpaceActive(context.Context) (bool, error) {
	return false, s.err
}

func TestStatsAltSpeedError(t *testing.T) {
	a := newTorrentAPI(t, 1)
	h := NewServer(Options{APIKey: testAPIKey, Engine: a.svc, Torrents: a.svc, DownloadRoot: a.svc, Settings: stubSettings{a.svc, service.ErrShuttingDown}}).Handler()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stats", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	if rec := a.c.serve(t, h, req); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("GET /stats = %d, want 503; body: %s", rec.Code, rec.Body)
	}
}

// stubRoot is a download root whose calls fail with err.
type stubRoot struct {
	err error
}

func (r stubRoot) ListFolders(context.Context, string) ([]service.Folder, error) {
	return nil, r.err
}

func (r stubRoot) Space(context.Context) (service.Space, error) {
	return service.Space{}, r.err
}

// TestDownloadRootErrors checks how the errors of the download root are
// answered.
func TestDownloadRootErrors(t *testing.T) {
	a := newTorrentAPI(t, 1)
	for _, tc := range []struct {
		err            error
		folders, stats int
	}{
		{fmt.Errorf("space: %w", errors.ErrUnsupported), http.StatusInternalServerError, http.StatusOK},
		{fmt.Errorf("list: %w", service.ErrShuttingDown), http.StatusServiceUnavailable, http.StatusServiceUnavailable},
		{errors.New("statfs /volume1/downloads: input/output error"), http.StatusInternalServerError, http.StatusInternalServerError},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			h := NewServer(Options{APIKey: testAPIKey, Engine: a.svc, Torrents: a.svc, DownloadRoot: stubRoot{tc.err}, Settings: a.svc}).Handler()
			for target, want := range map[string]int{"/api/v1/folders": tc.folders, "/api/v1/stats": tc.stats} {
				req := httptest.NewRequest(http.MethodGet, target, nil)
				req.Header.Set("X-API-Key", testAPIKey)
				rec := a.c.serve(t, h, req)
				if rec.Code != want {
					t.Errorf("GET %s = %d, want %d; body: %s", target, rec.Code, want, rec.Body)
				}
			}
		})
	}

	// Unsupported: the space is null.
	h := NewServer(Options{APIKey: testAPIKey, Engine: a.svc, Torrents: a.svc, DownloadRoot: stubRoot{errors.ErrUnsupported}, Settings: a.svc}).Handler()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stats", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	var got map[string]any
	decode(t, a.c.serve(t, h, req), &got)
	for _, key := range []string{"freeBytes", "totalBytes"} {
		if v, ok := got[key]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", key, v, ok)
		}
	}
}

// TestStatsLowDiskSpace sets the threshold of the free space guard over any
// free space there can be: /stats reports the guard on, the download paused
// for low disk space, and a resume queues it; 0 ends the guard. It needs a
// system that can tell the free space.
func TestStatsLowDiskSpace(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("the free space guard does not work on %s", runtime.GOOS)
	}
	a := newTorrentAPI(t, 2)
	id := a.add("a", "").String()
	stats := func() bool {
		t.Helper()
		var got gen.Stats
		decode(t, a.get("/api/v1/stats"), &got)
		return got.LowDiskSpaceActive
	}
	torrent := func() gen.Torrent {
		t.Helper()
		var tr gen.Torrent
		decode(t, a.get("/api/v1/torrents/"+id), &tr)
		return tr
	}
	if stats() {
		t.Error("lowDiskSpaceActive = true while the guard is off")
	}

	var st gen.Settings
	decode(t, a.patchSettings(`{"minFreeSpaceBytes": 4611686018427387904}`), &st)
	if st.MinFreeSpaceBytes != 1<<62 || a.settings().MinFreeSpaceBytes != 1<<62 {
		t.Errorf("minFreeSpaceBytes = %d, GET %d; want %d", st.MinFreeSpaceBytes, a.settings().MinFreeSpaceBytes, int64(1)<<62)
	}
	if !stats() {
		t.Error("lowDiskSpaceActive = false over the threshold")
	}
	if tr := torrent(); tr.State != gen.TorrentStatePaused || tr.PauseReason == nil || *tr.PauseReason != gen.PauseReasonLowDiskSpace {
		t.Errorf("torrent = %s, pause reason %v; want paused, lowDiskSpace", tr.State, tr.PauseReason)
	}
	var tr gen.Torrent
	decodeAs(t, a.send(http.MethodPost, "/api/v1/torrents/"+id+"/resume", "", nil), http.StatusOK, &tr)
	if tr.State != gen.TorrentStateQueued || tr.PauseReason != nil {
		t.Errorf("resumed under the guard: %s, pause reason %v; want queued, null", tr.State, tr.PauseReason)
	}
	for _, body := range []string{`{"minFreeSpaceBytes": -1}`, `{"minFreeSpaceBytes": null}`, `{"minFreeSpaceBytes": 1.5}`} {
		wantError(t, a.patchSettings(body), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	}

	decode(t, a.patchSettings(`{"minFreeSpaceBytes": 0}`), &st)
	if stats() {
		t.Error("lowDiskSpaceActive = true with the guard off")
	}
	if tr := torrent(); tr.State != gen.TorrentStateMetadata {
		t.Errorf("torrent after the guard = %s, want metadata", tr.State)
	}
}

// lowSpaceFailing are the settings of stubSettings, whose AltSpeedActive
// answers false, but LowDiskSpaceActive fails with err.
type lowSpaceFailing struct {
	stubSettings
	err error
}

func (s lowSpaceFailing) LowDiskSpaceActive(context.Context) (bool, error) {
	return false, s.err
}

func TestStatsLowDiskSpaceError(t *testing.T) {
	a := newTorrentAPI(t, 1)
	h := NewServer(Options{APIKey: testAPIKey, Engine: a.svc, Torrents: a.svc, DownloadRoot: a.svc, Settings: lowSpaceFailing{stubSettings{svc: a.svc}, service.ErrShuttingDown}}).Handler()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stats", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	if rec := a.c.serve(t, h, req); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("GET /stats = %d, want 503; body: %s", rec.Code, rec.Body)
	}
}
