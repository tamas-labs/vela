package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
)

const testHash = "c9e15763f722f23e98a29decdfae341b98d53056"

// TestSpecValid loads the spec and validates it as OpenAPI 3.1, with the
// examples of its schemas.
func TestSpecValid(t *testing.T) {
	doc, err := loadSpec(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !doc.IsOpenAPI31OrLater() {
		t.Errorf("openapi = %q, want 3.1", doc.OpenAPI)
	}
	if n := len(operations(t)); n != 18 {
		t.Errorf("the spec has %d operations, want the 12 of phase 3, the 2 of the settings, the 2 of the queue and the files and the 2 of the watch folder", n)
	}
	// Only /health is open without the API key.
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			open := op.Security != nil && len(*op.Security) == 0
			if want := path == "/api/v1/health"; open != want {
				t.Errorf("%s %s: open without the API key = %v, want %v", method, path, open, want)
			}
		}
	}
}

// operation is a route of the spec, with a valid value for its path parameter.
type operation struct {
	method, path string
}

// operations returns every operation of the spec, sorted.
func operations(t *testing.T) []operation {
	t.Helper()
	doc, err := loadSpec(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ops []operation
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			ops = append(ops, operation{method, strings.ReplaceAll(path, "{id}", testHash)})
		}
	}
	slices.SortFunc(ops, func(a, b operation) int {
		return strings.Compare(a.path+" "+a.method, b.path+" "+b.method)
	})
	return ops
}

// TestStubNotImplemented checks that every operation of the spec is routed to
// the Server, and that each one not written yet answers 501.
func TestStubNotImplemented(t *testing.T) {
	// The operations written so far.
	implemented := []string{
		"GET /api/v1/health",
		"GET /api/v1/version",
		"GET /api/v1/torrents",
		"GET /api/v1/torrents/" + testHash,
		"GET /api/v1/torrents/" + testHash + "/files",
		"PUT /api/v1/torrents/" + testHash + "/files",
		"POST /api/v1/torrents",
		"PATCH /api/v1/torrents/" + testHash,
		"DELETE /api/v1/torrents/" + testHash,
		"POST /api/v1/torrents/" + testHash + "/pause",
		"POST /api/v1/torrents/" + testHash + "/resume",
		"POST /api/v1/torrents/" + testHash + "/redownload",
		"GET /api/v1/folders",
		"GET /api/v1/stats",
		"GET /api/v1/settings",
		"PATCH /api/v1/settings",
		"POST /api/v1/watch/rescan",
		"GET /api/v1/watch/events",
	}
	h := NewServer(Options{APIKey: testAPIKey}).Handler()
	for _, op := range operations(t) {
		if slices.Contains(implemented, op.method+" "+op.path) {
			continue
		}
		t.Run(op.method+" "+op.path, func(t *testing.T) {
			req := httptest.NewRequest(op.method, op.path, nil)
			req.Header.Set("X-API-Key", testAPIKey)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotImplemented {
				t.Fatalf("status = %d, want 501; body: %s", rec.Code, rec.Body)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			var body gen.Error
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body is not an Error: %v; body: %s", err, rec.Body)
			}
			if body.Error.Code != gen.ErrorCodeNotImplemented {
				t.Errorf("code = %q, want %q", body.Error.Code, gen.ErrorCodeNotImplemented)
			}
		})
	}
}

// TestBindErrorIsJSON checks that a parameter the generated code cannot bind
// is answered with a 400 in the error format of the spec.
func TestBindErrorIsJSON(t *testing.T) {
	c := newContract(t)
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/torrents/"+testHash+"?deleteFiles=maybe", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	rec := c.serve(t, NewServer(Options{APIKey: testAPIKey}).Handler(), req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body)
	}
	var body gen.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not an Error: %v", err)
	}
	if body.Error.Code != gen.ErrorCodeInvalidInput {
		t.Errorf("code = %q, want %q", body.Error.Code, gen.ErrorCodeInvalidInput)
	}
}

// torrentServer answers GetTorrent with a torrent, through the generated
// types; everything else is the stub.
type torrentServer struct {
	*Server
}

func (torrentServer) GetTorrent(_ context.Context, req gen.GetTorrentRequestObject) (gen.GetTorrentResponseObject, error) {
	if req.Id != testHash {
		return gen.GetTorrent404JSONResponse{NotFoundJSONResponse: gen.NotFoundJSONResponse{
			Error: gen.ErrorBody{Code: gen.ErrorCodeNotFound, Message: "torrent not found"},
		}}, nil
	}
	// Renaming a field of Torrent in the spec breaks this literal at compile
	// time, after `make gen`.
	return gen.GetTorrent200JSONResponse{
		Id:            testHash,
		Name:          "debian-13.2.0-amd64-netinst.iso",
		State:         gen.TorrentStateDownloading,
		Path:          "Linux/Debian",
		SizeBytes:     754974720,
		DoneBytes:     301989888,
		Progress:      0.4,
		DownRate:      5242880,
		UpRate:        131072,
		Peers:         23,
		QueuePosition: 1,
		Paused:        false,
		AddedAt:       time.Date(2026, 12, 14, 7, 30, 0, 0, time.UTC),
		CompletedAt:   nil,
		Error:         nil,
	}, nil
}

// TestContractAccepts checks that responses built from the generated types
// pass the contract check.
func TestContractAccepts(t *testing.T) {
	c := newContract(t)
	s := NewServer(Options{APIKey: testAPIKey})
	h := s.handler(torrentServer{s})
	for _, tc := range []struct {
		id   string
		want int
	}{
		{testHash, http.StatusOK},
		{strings.Repeat("0", 40), http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/torrents/"+tc.id, nil)
		req.Header.Set("X-API-Key", testAPIKey)
		if rec := c.serve(t, h, req); rec.Code != tc.want {
			t.Errorf("GET %s: status = %d, want %d", tc.id, rec.Code, tc.want)
		}
	}
}

// TestContractAdd checks that the contract check understands both bodies of
// POST /torrents, JSON and multipart, and the Location header of its answer.
func TestContractAdd(t *testing.T) {
	c := newContract(t)

	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	if err := mw.WriteField("path", "Linux/Debian"); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("paused", "true"); err != nil {
		t.Fatal(err)
	}
	fw, err := mw.CreateFormFile("file", "debian.torrent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte("d4:infod4:name1:xee")); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, ctype, body string
		location          bool
		wantErr           bool
	}{
		{"json", "application/json", `{"magnet":"magnet:?xt=urn:btih:` + testHash + `","path":"Linux/Debian","paused":true}`, true, false},
		{"json with paused of the wrong type", "application/json", `{"magnet":"magnet:?xt=urn:btih:` + testHash + `","paused":"yes"}`, true, true},
		{"multipart", mw.FormDataContentType(), form.String(), true, false},
		{"json without magnet", "application/json", `{"path":"Linux/Debian"}`, true, true},
		{"no Location header", "application/json", `{"magnet":"magnet:?xt=urn:btih:` + testHash + `"}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/torrents", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.ctype)
			req.Header.Set("X-API-Key", testAPIKey)
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if tc.location {
				rec.Header().Set("Location", "/api/v1/torrents/"+testHash)
			}
			rec.WriteHeader(http.StatusCreated)
			rec.Body.WriteString(`{"id":"` + testHash + `","name":"x","state":"metadata","path":"Linux/Debian","sizeBytes":0,"doneBytes":0,"progress":0,` +
				`"downRate":0,"upRate":0,"peers":0,"queuePosition":3,"paused":false,"pauseReason":null,"uploadedBytes":0,"addedAt":"2026-12-14T07:30:00Z","completedAt":null,"error":null,"trackerMessage":null}`)
			err := c.check(req, rec)
			if err != nil {
				t.Log(err)
			}
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("check = %v, want error: %v", err, tc.wantErr)
			}
		})
	}
}

// TestContractPauseReason checks that the contract check takes every pause
// reason of a paused torrent, and null.
func TestContractPauseReason(t *testing.T) {
	c := newContract(t)
	for _, reason := range []string{`"user"`, `"seedLimit"`, `null`} {
		t.Run(reason, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/torrents/"+testHash, nil)
			req.Header.Set("X-API-Key", testAPIKey)
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			rec.WriteHeader(http.StatusOK)
			rec.Body.WriteString(`{"id":"` + testHash + `","name":"x","state":"paused","path":"","sizeBytes":1,"doneBytes":1,"progress":1,` +
				`"downRate":0,"upRate":0,"peers":0,"queuePosition":1,"paused":false,"pauseReason":` + reason +
				`,"uploadedBytes":2,"addedAt":"2026-12-14T07:30:00Z","completedAt":"2026-12-14T08:30:00Z","error":null,"trackerMessage":null}`)
			if err := c.check(req, rec); err != nil {
				t.Errorf("check = %v, want none", err)
			}
		})
	}
}

// TestContractRejects checks that the contract check catches a response the
// spec does not describe, and a success the spec would not allow.
func TestContractRejects(t *testing.T) {
	c := newContract(t)
	torrent := `{"id":"` + testHash + `","name":"x","state":"seeding","path":"","sizeBytes":1,"doneBytes":1,"progress":1,` +
		`"downRate":0,"upRate":0,"peers":0,"queuePosition":1,"paused":false,"pauseReason":null,"uploadedBytes":0,"addedAt":"2026-12-14T07:30:00Z","completedAt":null,"error":null,"trackerMessage":null}`
	for _, tc := range []struct {
		name   string
		target string
		key    bool
		status int
		ctype  string
		body   string
	}{
		{"undocumented status", "/api/v1/torrents/" + testHash, true, http.StatusTeapot, "application/json", torrent},
		{"missing field", "/api/v1/torrents/" + testHash, true, http.StatusOK, "application/json", `{"id":"` + testHash + `"}`},
		{"unknown state", "/api/v1/torrents/" + testHash, true, http.StatusOK, "application/json", strings.Replace(torrent, "seeding", "stalled", 1)},
		{"nullable field of the wrong type", "/api/v1/torrents/" + testHash, true, http.StatusOK, "application/json", strings.Replace(torrent, `"error":null`, `"error":1`, 1)},
		{"unknown pause reason", "/api/v1/torrents/" + testHash, true, http.StatusOK, "application/json", strings.Replace(torrent, `"pauseReason":null`, `"pauseReason":"tired"`, 1)},
		{"wrong content type", "/api/v1/torrents/" + testHash, true, http.StatusOK, "text/plain", torrent},
		{"error not in the error format", "/api/v1/torrents/" + testHash, true, http.StatusNotFound, "application/json", `{"message":"not found"}`},
		{"unknown error code", "/api/v1/torrents/" + testHash, true, http.StatusNotFound, "application/json", `{"error":{"code":"gone","message":"x"}}`},
		{"success without API key", "/api/v1/torrents/" + testHash, false, http.StatusOK, "application/json", torrent},
		{"success for invalid id", "/api/v1/torrents/xyz", true, http.StatusOK, "application/json", torrent},
		{"route not in the spec", "/api/v1/nothing", true, http.StatusOK, "application/json", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			if tc.key {
				req.Header.Set("X-API-Key", testAPIKey)
			}
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", tc.ctype)
			rec.WriteHeader(tc.status)
			rec.Body.WriteString(tc.body)
			err := c.check(req, rec)
			if err == nil {
				t.Fatal("check passed, want an error")
			}
			t.Log(err)
		})
	}
}
