package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// patchSettings sends PATCH /api/v1/settings with body.
func (a *torrentAPI) patchSettings(body string) *httptest.ResponseRecorder {
	a.t.Helper()
	return a.send(http.MethodPatch, "/api/v1/settings", "application/json", []byte(body))
}

// settings returns the settings through GET /api/v1/settings.
func (a *torrentAPI) settings() gen.Settings {
	a.t.Helper()
	var got gen.Settings
	decode(a.t, a.get("/api/v1/settings"), &got)
	return got
}

// altOff is the altSpeed of a service with the zero options: off, on every
// day, the whole day.
func altOff() gen.AltSpeed {
	return gen.AltSpeed{Days: []gen.Weekday{gen.Mon, gen.Tue, gen.Wed, gen.Thu, gen.Fri, gen.Sat, gen.Sun}, From: "00:00", To: "00:00"}
}

// watchOff is the watchFolder of a service with the zero options.
func watchOff() gen.WatchFolder {
	return gen.WatchFolder{ProcessedAction: gen.ProcessedActionKeep}
}

// wantSettingsDTO checks settings the API answered with.
func wantSettingsDTO(t *testing.T, what string, got, want gen.Settings) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %+v, want %+v", what, got, want)
	}
}

func TestGetSettings(t *testing.T) {
	a := newTorrentAPI(t, 4)
	wantSettingsDTO(t, "GET /settings", a.settings(), gen.Settings{MaxActiveDownloads: 4, AltSpeed: altOff(), WatchFolder: watchOff()})
}

// TestUpdateSettings checks that a raised limit starts a queued torrent at
// once, and that the answer and GET report it.
func TestUpdateSettings(t *testing.T) {
	a := newTorrentAPI(t, 1)
	first, second := a.add("first", ""), a.add("second", "")
	state := func(hash engine.InfoHash) gen.TorrentState {
		t.Helper()
		var got gen.Torrent
		decode(t, a.get("/api/v1/torrents/"+hash.String()), &got)
		return got.State
	}
	if got := state(second); got != gen.TorrentStateQueued {
		t.Fatalf("second torrent with a limit of 1 is %s, want queued", got)
	}

	var got gen.Settings
	decode(t, a.patchSettings(`{"maxActiveDownloads": 2}`), &got)
	wantSettingsDTO(t, "PATCH /settings", got, gen.Settings{MaxActiveDownloads: 2, AltSpeed: altOff(), WatchFolder: watchOff()})
	if got := state(second); got != gen.TorrentStateMetadata {
		t.Errorf("second torrent after raising the limit is %s, want metadata", got)
	}
	if got := state(first); got != gen.TorrentStateMetadata {
		t.Errorf("first torrent after raising the limit is %s, want metadata", got)
	}
	if got := a.settings(); got.MaxActiveDownloads != 2 {
		t.Errorf("GET /settings after PATCH = %+v, want maxActiveDownloads 2", got)
	}

	// An empty object changes nothing.
	decode(t, a.patchSettings(`{}`), &got)
	if got.MaxActiveDownloads != 2 {
		t.Errorf("PATCH /settings with {} = %+v, want maxActiveDownloads 2", got)
	}
}

// TestUpdateRateLimits checks that the rate limits reach the engine at once.
func TestUpdateRateLimits(t *testing.T) {
	a := newTorrentAPI(t, 3)
	var got gen.Settings
	decode(t, a.patchSettings(`{"downloadRateLimit": 1048576, "uploadRateLimit": 524288}`), &got)
	wantSettingsDTO(t, "PATCH /settings", got, gen.Settings{MaxActiveDownloads: 3, DownloadRateLimit: 1 << 20, UploadRateLimit: 512 << 10, AltSpeed: altOff(), WatchFolder: watchOff()})
	if got, want := a.eng.RateLimits(), (engine.RateLimits{Download: 1 << 20, Upload: 512 << 10}); got != want {
		t.Errorf("engine rate limits = %+v, want %+v", got, want)
	}
	decode(t, a.patchSettings(`{"downloadRateLimit": 0}`), &got)
	if got, want := a.eng.RateLimits(), (engine.RateLimits{Upload: 512 << 10}); got != want {
		t.Errorf("engine rate limits after lifting the download limit = %+v, want %+v", got, want)
	}
	if got := a.settings(); got.DownloadRateLimit != 0 || got.UploadRateLimit != 512<<10 {
		t.Errorf("GET /settings = %+v, want no download limit and an upload limit of 512 KiB/s", got)
	}
}

// TestUpdateSettingsInvalid checks the answer to an invalid body, and that it
// changes nothing.
func TestUpdateSettingsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name, body, message string
	}{
		{"above the range", `{"maxActiveDownloads": 25}`, "maxActiveDownloads: 25 is out of range 1-20"},
		{"below the range", `{"maxActiveDownloads": 0}`, "maxActiveDownloads: 0 is out of range 1-20"},
		{"null", `{"maxActiveDownloads": null}`, "invalid input: maxActiveDownloads: must not be null"},
		{"string", `{"maxActiveDownloads": "5"}`, "invalid input: maxActiveDownloads: want an integer, got string"},
		{"fraction", `{"maxActiveDownloads": 2.5}`, "invalid input: maxActiveDownloads: want an integer, got number 2.5"},
		{"negative upload limit", `{"uploadRateLimit": -1}`, "uploadRateLimit: -1 is negative; 0 is no limit"},
		{"negative download limit next to a valid field", `{"maxActiveDownloads": 5, "downloadRateLimit": -1}`, "downloadRateLimit: -1 is negative; 0 is no limit"},
		{"rate limit as a string", `{"downloadRateLimit": "1M"}`, "invalid input: downloadRateLimit: want an integer, got string"},
		{"unknown field", `{"maxActiveDownload": 5}`, "invalid input: maxActiveDownload: unknown field"},
		{"unknown field next to a valid one", `{"maxActiveDownloads": 5, "x": 1}`, "invalid input: x: unknown field"},
		{"altSpeed without days", `{"altSpeed": {"days": []}}`, "altSpeed.days: no day given, want at least one"},
		{"altSpeed with an unknown day", `{"altSpeed": {"enabled": true, "days": ["mon", "holiday"]}}`, `altSpeed.days: "holiday" is not a day, want one of mon, tue, wed, thu, fri, sat, sun`},
		{"altSpeed with a day twice", `{"altSpeed": {"days": ["sat", "sat"]}}`, `altSpeed.days: "sat" is given twice`},
		{"altSpeed with a bad time", `{"altSpeed": {"from": "8:00"}}`, `altSpeed.from: "8:00" is not a time of day, want hh:mm, e.g. 08:00`},
		{"altSpeed with a time past the day", `{"altSpeed": {"to": "24:00"}}`, `altSpeed.to: "24:00" is not a time of day, want hh:mm from 00:00 to 23:59`},
		{"altSpeed negative limit", `{"altSpeed": {"uploadRateLimit": -1}}`, "altSpeed.uploadRateLimit: -1 is negative; 0 is no limit"},
		{"altSpeed null field", `{"altSpeed": {"from": null}}`, "invalid input: altSpeed.from: must not be null"},
		{"altSpeed null", `{"altSpeed": null}`, "invalid input: altSpeed: must not be null"},
		{"altSpeed unknown field", `{"altSpeed": {"start": "08:00"}}`, "invalid input: altSpeed.start: unknown field"},
		{"altSpeed days as a string", `{"altSpeed": {"days": "mon"}}`, "invalid input: altSpeed.days: want an array, got string"},
		{"altSpeed as a number", `{"altSpeed": 1}`, "invalid input: altSpeed: want an object, got number"},
		{"seed ratio below the lowest", `{"seedRatioLimit": 0.05}`, "seedRatioLimit: 0.05 is invalid, want 0 (no limit) or at least 0.1"},
		{"seed ratio negative", `{"seedRatioLimit": -1}`, "seedRatioLimit: -1 is invalid, want 0 (no limit) or at least 0.1"},
		{"seed ratio as a string", `{"seedRatioLimit": "2"}`, "invalid input: seedRatioLimit: want a number, got string"},
		{"seed ratio null", `{"seedRatioLimit": null}`, "invalid input: seedRatioLimit: must not be null"},
		{"seed time negative", `{"seedTimeLimitMinutes": -1}`, "seedTimeLimitMinutes: -1 is negative; 0 is no limit"},
		{"seed time fraction", `{"seedTimeLimitMinutes": 1.5}`, "invalid input: seedTimeLimitMinutes: want an integer, got number 1.5"},
		{"null body", `null`, "invalid input: the body must be a JSON object"},
		{"array", `[]`, "invalid input: the body must be a JSON object"},
		{"number", `5`, "invalid input: the body must be a JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTorrentAPI(t, 3)
			rec := a.patchSettings(tc.body)
			wantError(t, rec, http.StatusBadRequest, gen.ErrorCodeInvalidInput)
			if got := decodeError(t, rec).Message; got != tc.message {
				t.Errorf("message = %q, want %q", got, tc.message)
			}
			wantSettingsDTO(t, "settings after the 400", a.settings(), gen.Settings{MaxActiveDownloads: 3, AltSpeed: altOff(), WatchFolder: watchOff()})
			if got := a.eng.RateLimits(); got != (engine.RateLimits{}) {
				t.Errorf("engine rate limits after the 400 = %+v, want none", got)
			}
		})
	}
	t.Run("broken JSON", func(t *testing.T) {
		a := newTorrentAPI(t, 3)
		wantError(t, a.patchSettings(`{"maxActiveDownloads": `), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	})
	t.Run("no body", func(t *testing.T) {
		a := newTorrentAPI(t, 3)
		wantError(t, a.patchSettings(``), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	})
	t.Run("too large", func(t *testing.T) {
		a := newTorrentAPI(t, 3)
		body := `{"maxActiveDownloads": 5` + strings.Repeat(" ", maxJSONBody) + `}`
		wantError(t, a.patchSettings(body), http.StatusRequestEntityTooLarge, gen.ErrorCodeRequestTooLarge)
	})
}

// TestUpdateSettingsPersists checks that a change holds after a restart: a
// new service on the same database reports it, not the configured value.
func TestUpdateSettingsPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), sqlite.FileName)
	root := t.TempDir()
	start := func() (http.Handler, func()) {
		t.Helper()
		db, err := sqlite.Open(t.Context(), path, nil)
		if err != nil {
			t.Fatal(err)
		}
		eng := fake.New()
		svc, err := service.New(t.Context(), eng, db, service.Options{
			DownloadDir:        root,
			MaxActiveDownloads: 3,
			PollInterval:       time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := func() {
			if err := svc.Close(context.Background()); err != nil {
				t.Errorf("close the service: %v", err)
			}
			_ = eng.Close()
			_ = db.Close()
		}
		return NewServer(Options{APIKey: testAPIKey, Settings: svc}).Handler(), stop
	}
	c := newContract(t)
	call := func(h http.Handler, method, body string) gen.Settings {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/settings", strings.NewReader(body))
		req.Header.Set("X-API-Key", testAPIKey)
		req.Header.Set("Content-Type", "application/json")
		var got gen.Settings
		decode(t, c.serve(t, h, req), &got)
		return got
	}

	h, stop := start()
	call(h, http.MethodPatch, `{"maxActiveDownloads": 7, "uploadRateLimit": 1000, "altSpeed": {"days": ["sun", "sat"], "to": "06:30"}}`)
	stop()

	h, stop = start()
	defer stop()
	alt := altOff()
	alt.Days, alt.To = []gen.Weekday{gen.Sat, gen.Sun}, "06:30"
	wantSettingsDTO(t, "GET /settings after a restart", call(h, http.MethodGet, ""), gen.Settings{MaxActiveDownloads: 7, UploadRateLimit: 1000, AltSpeed: alt, WatchFolder: watchOff()})
}

// TestUpdateAltSpeed checks a change of the alternative rate limits: the
// fields sent change, the others stay, and the limits reach the engine at
// once while they apply.
func TestUpdateAltSpeed(t *testing.T) {
	a := newTorrentAPI(t, 3)
	var got gen.Settings
	decode(t, a.patchSettings(`{"downloadRateLimit": 5000, "altSpeed": {"enabled": true, "downloadRateLimit": 1000, "uploadRateLimit": 200, "days": ["fri", "mon"], "from": "22:00", "to": "06:00"}}`), &got)
	want := gen.Settings{MaxActiveDownloads: 3, DownloadRateLimit: 5000, AltSpeed: gen.AltSpeed{
		Enabled: true, DownloadRateLimit: 1000, UploadRateLimit: 200, Days: []gen.Weekday{gen.Mon, gen.Fri}, From: "22:00", To: "06:00",
	}, WatchFolder: watchOff()}
	wantSettingsDTO(t, "PATCH /settings", got, want)

	// Every day, the whole day: the alternative limits apply now.
	decode(t, a.patchSettings(`{"altSpeed": {"days": ["mon", "tue", "wed", "thu", "fri", "sat", "sun"], "from": "12:00", "to": "12:00"}}`), &got)
	want.AltSpeed.Days, want.AltSpeed.From, want.AltSpeed.To = altOff().Days, "12:00", "12:00"
	wantSettingsDTO(t, "PATCH /settings", got, want)
	if got, want := a.eng.RateLimits(), (engine.RateLimits{Download: 1000, Upload: 200}); got != want {
		t.Errorf("engine rate limits = %+v, want the alternative %+v", got, want)
	}
	wantSettingsDTO(t, "GET /settings", a.settings(), want)

	// An empty altSpeed changes nothing.
	decode(t, a.patchSettings(`{"altSpeed": {}}`), &got)
	wantSettingsDTO(t, "PATCH /settings with an empty altSpeed", got, want)

	decode(t, a.patchSettings(`{"altSpeed": {"enabled": false}}`), &got)
	if got, want := a.eng.RateLimits(), (engine.RateLimits{Download: 5000}); got != want {
		t.Errorf("engine rate limits after turning them off = %+v, want the global %+v", got, want)
	}
}

func TestUpdateSeedLimits(t *testing.T) {
	a := newTorrentAPI(t, 3)
	var got gen.Settings
	decode(t, a.patchSettings(`{"seedRatioLimit": 1.5, "seedTimeLimitMinutes": 10080}`), &got)
	want := gen.Settings{MaxActiveDownloads: 3, AltSpeed: altOff(), SeedRatioLimit: 1.5, SeedTimeLimitMinutes: 10080, WatchFolder: watchOff()}
	wantSettingsDTO(t, "PATCH /settings", got, want)
	wantSettingsDTO(t, "GET /settings", a.settings(), want)

	// A whole number is a ratio too; 0 turns a limit off.
	decode(t, a.patchSettings(`{"seedRatioLimit": 2, "seedTimeLimitMinutes": 0}`), &got)
	want.SeedRatioLimit, want.SeedTimeLimitMinutes = 2, 0
	wantSettingsDTO(t, "PATCH /settings", got, want)
	decode(t, a.patchSettings(`{"seedRatioLimit": 0}`), &got)
	want.SeedRatioLimit = 0
	wantSettingsDTO(t, "PATCH /settings", got, want)
}

// TestSettingErrorNamesTheAPIField checks that a SettingError of the service
// is answered with the field in the API's name.
func TestSettingErrorNamesTheAPIField(t *testing.T) {
	err := &service.SettingError{Field: "AltSpeed.From", Err: os.ErrInvalid}
	got := classify(err)
	if got.status != http.StatusBadRequest || got.code != gen.ErrorCodeInvalidInput {
		t.Errorf("classify() = %d %s, want 400 invalid_input", got.status, got.code)
	}
	if want := "altSpeed.from: invalid argument"; got.message != want {
		t.Errorf("message = %q, want %q", got.message, want)
	}
}

func TestUpdateAutoRedownloadMissing(t *testing.T) {
	a := newTorrentAPI(t, 3)
	if a.settings().AutoRedownloadMissing {
		t.Fatal("GET /settings autoRedownloadMissing = true, want the default false")
	}
	var got gen.Settings
	decode(t, a.patchSettings(`{"autoRedownloadMissing": true}`), &got)
	if !got.AutoRedownloadMissing || !a.settings().AutoRedownloadMissing {
		t.Errorf("after PATCH true: autoRedownloadMissing = %v, GET %v; want true", got.AutoRedownloadMissing, a.settings().AutoRedownloadMissing)
	}
	for _, body := range []string{`{"autoRedownloadMissing": null}`, `{"autoRedownloadMissing": "yes"}`} {
		wantError(t, a.patchSettings(body), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	}
	decode(t, a.patchSettings(`{"autoRedownloadMissing": false}`), &got)
	if got.AutoRedownloadMissing {
		t.Error("after PATCH false: autoRedownloadMissing = true, want false")
	}
}
