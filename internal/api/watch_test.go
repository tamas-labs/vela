package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/watch"
)

// fakeWatch is a watch folder that answers what the test sets.
type fakeWatch struct {
	rescanErr error
	rescans   int
	events    []watch.Event
	eventsErr error
}

func (f *fakeWatch) Rescan(context.Context) error {
	f.rescans++
	return f.rescanErr
}

func (f *fakeWatch) Events(context.Context) ([]watch.Event, error) {
	return f.events, f.eventsErr
}

// watchAPI sends requests to a server with only the watch folder behind it,
// checked against the spec.
func watchAPI(t *testing.T, w Watch) func(method, path string) *httptest.ResponseRecorder {
	t.Helper()
	c := newContract(t)
	h := NewServer(Options{APIKey: testAPIKey, Watch: w}).Handler()
	return func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-API-Key", testAPIKey)
		return c.serve(t, h, req)
	}
}

func TestRescanWatchFolder(t *testing.T) {
	w := &fakeWatch{}
	send := watchAPI(t, w)
	rec := send(http.MethodPost, "/api/v1/watch/rescan")
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Errorf("POST /watch/rescan = %d %q, want 202 without a body", rec.Code, rec.Body)
	}
	if w.rescans != 1 {
		t.Errorf("rescans = %d, want 1", w.rescans)
	}
}

func TestRescanWatchFolderErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		status int
		code   gen.ErrorCode
	}{
		{"off", watch.ErrDisabled, http.StatusConflict, gen.ErrorCodeWatchDisabled},
		{"shutting down", service.ErrShuttingDown, http.StatusServiceUnavailable, gen.ErrorCodeShuttingDown},
		{"other", errors.New("boom"), http.StatusInternalServerError, gen.ErrorCodeInternal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := watchAPI(t, &fakeWatch{rescanErr: tt.err})(http.MethodPost, "/api/v1/watch/rescan")
			wantError(t, rec, tt.status, tt.code)
		})
	}
}

func TestListWatchEvents(t *testing.T) {
	hash := enginetest.Hash("x")
	at := time.Date(2026, 12, 22, 18, 4, 5, 0, time.FixedZone("CET", 3600))
	w := &fakeWatch{events: []watch.Event{
		{Path: "Filmek/x.torrent", InfoHash: hash, Result: watch.ResultAdded, Time: at},
		{Path: "bad.torrent", Result: watch.ResultInvalid, Error: ".torrent file: no name", Time: at},
		{Path: "Filmek/x (1).torrent", InfoHash: hash, Result: watch.ResultAlreadyExists, Time: at},
		{Path: "Pack/in.torrent", Result: watch.ResultSkipped, Time: at},
	}}
	rec := watchAPI(t, w)(http.MethodGet, "/api/v1/watch/events")
	var got []gen.WatchEvent
	decode(t, rec, &got)
	h, msg := hash.String(), ".torrent file: no name"
	utc := at.UTC()
	want := []gen.WatchEvent{
		{Path: "Filmek/x.torrent", InfoHash: &h, Result: gen.WatchResultAdded, Time: utc},
		{Path: "bad.torrent", Result: gen.WatchResultInvalid, Error: &msg, Time: utc},
		{Path: "Filmek/x (1).torrent", InfoHash: &h, Result: gen.WatchResultAlreadyExists, Time: utc},
		{Path: "Pack/in.torrent", Result: gen.WatchResultSkipped, Time: utc},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GET /watch/events = %+v, want %+v", got, want)
	}

	// None yet is an empty list, not null.
	rec = watchAPI(t, &fakeWatch{})(http.MethodGet, "/api/v1/watch/events")
	if body := rec.Body.String(); body != "[]\n" {
		t.Errorf("GET /watch/events with none = %q, want []", body)
	}
	wantError(t, watchAPI(t, &fakeWatch{eventsErr: errors.New("boom")})(http.MethodGet, "/api/v1/watch/events"),
		http.StatusInternalServerError, gen.ErrorCodeInternal)
}

func TestUpdateWatchFolder(t *testing.T) {
	a := newTorrentAPI(t, 3)
	var got gen.Settings
	decode(t, a.patchSettings(`{"watchFolder": {"enabled": true, "rescanIntervalHours": 24}}`), &got)
	want := gen.WatchFolder{Enabled: true, RescanIntervalHours: 24, ProcessedAction: gen.ProcessedActionKeep}
	if got.WatchFolder != want {
		t.Errorf("PATCH /settings watchFolder = %+v, want %+v", got.WatchFolder, want)
	}
	decode(t, a.patchSettings(`{"watchFolder": {"processedAction": "rename"}}`), &got)
	want.ProcessedAction = gen.ProcessedActionRename
	if got.WatchFolder != want {
		t.Errorf("PATCH /settings watchFolder = %+v, want %+v", got.WatchFolder, want)
	}
	decode(t, a.patchSettings(`{"watchFolder": {}}`), &got)
	if got := a.settings().WatchFolder; got != want {
		t.Errorf("GET /settings after an empty watchFolder = %+v, want %+v", got, want)
	}
}

func TestUpdateWatchFolderInvalid(t *testing.T) {
	for _, tt := range []struct {
		name, body, message string
	}{
		{"interval over a week", `{"watchFolder": {"rescanIntervalHours": 169}}`, "watchFolder.rescanIntervalHours: 169 is out of range 0-168; 0 is never"},
		{"interval negative", `{"watchFolder": {"rescanIntervalHours": -1}}`, "watchFolder.rescanIntervalHours: -1 is out of range 0-168; 0 is never"},
		{"unknown action", `{"watchFolder": {"processedAction": "delete"}}`, `watchFolder.processedAction: "delete" is invalid, want keep or rename`},
		{"unknown field", `{"watchFolder": {"path": "_watch"}}`, ""},
		{"null", `{"watchFolder": {"enabled": null}}`, ""},
		{"wrong type", `{"watchFolder": {"enabled": "yes"}}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newTorrentAPI(t, 3)
			rec := a.patchSettings(tt.body)
			wantError(t, rec, http.StatusBadRequest, gen.ErrorCodeInvalidInput)
			if got := decodeError(t, rec).Message; tt.message != "" && got != tt.message {
				t.Errorf("message = %q, want %q", got, tt.message)
			}
			if got := a.settings().WatchFolder; got != watchOff() {
				t.Errorf("settings after the 400 = %+v, want %+v", got, watchOff())
			}
		})
	}
}
