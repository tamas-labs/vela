package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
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
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// send sends a request with the API key, and the body with its content type
// if body is not nil, through the contract check.
func (a *torrentAPI) send(method, target, ctype string, body []byte) *httptest.ResponseRecorder {
	a.t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if body != nil {
		req = httptest.NewRequest(method, target, bytes.NewReader(body))
		req.Header.Set("Content-Type", ctype)
	}
	req.Header.Set("X-API-Key", testAPIKey)
	return a.c.serve(a.t, a.h, req)
}

// addJSON adds a magnet link with the JSON body.
func (a *torrentAPI) addJSON(body string) *httptest.ResponseRecorder {
	a.t.Helper()
	return a.send(http.MethodPost, "/api/v1/torrents", "application/json", []byte(body))
}

// field is a field of a multipart form; one with a filename is a file.
type field struct {
	name, filename string
	data           []byte
}

// form encodes the fields as multipart/form-data and returns the content
// type and the body.
func form(t *testing.T, fields ...field) (string, []byte) {
	t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, f := range fields {
		var err error
		if f.filename != "" {
			w, cerr := mw.CreateFormFile(f.name, f.filename)
			if cerr != nil {
				t.Fatal(cerr)
			}
			_, err = w.Write(f.data)
		} else {
			err = mw.WriteField(f.name, string(f.data))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return mw.FormDataContentType(), b.Bytes()
}

// addForm adds a .torrent file with the multipart body.
func (a *torrentAPI) addForm(fields ...field) *httptest.ResponseRecorder {
	a.t.Helper()
	ctype, body := form(a.t, fields...)
	return a.send(http.MethodPost, "/api/v1/torrents", ctype, body)
}

// decodeAs decodes a response with the given status into v.
func decodeAs(t *testing.T, rec *httptest.ResponseRecorder, status int, v any) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, status, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
}

// wantCreated checks the answer to an added torrent and returns it.
func wantCreated(t *testing.T, rec *httptest.ResponseRecorder) gen.Torrent {
	t.Helper()
	var tr gen.Torrent
	decodeAs(t, rec, http.StatusCreated, &tr)
	if loc := rec.Header().Get("Location"); loc != "/api/v1/torrents/"+tr.Id {
		t.Errorf("Location = %q, want /api/v1/torrents/%s", loc, tr.Id)
	}
	return tr
}

func TestAddTorrentMagnet(t *testing.T) {
	a := newTorrentAPI(t, 1)
	hash := enginetest.Hash("debian")
	link := enginetest.Magnet(hash, "debian.iso")

	body, _ := json.Marshal(gen.AddTorrentRequest{Magnet: link, Path: new("Linux/Debian")})
	tr := wantCreated(t, a.addJSON(string(body)))
	if tr.Id != hash.String() || tr.Name != "debian.iso" || tr.State != gen.TorrentStateMetadata || tr.Path != "Linux/Debian" || tr.QueuePosition != 1 {
		t.Errorf("added torrent = %+v, want %s, debian.iso, metadata, under Linux/Debian, first in the queue", tr, hash)
	}
	if fi, err := os.Stat(filepath.Join(a.root, "Linux", "Debian")); err != nil || !fi.IsDir() {
		t.Errorf("the save path is not created: %v", err)
	}
	// What the API answered is what it reports.
	var got gen.Torrent
	decode(t, a.get("/api/v1/torrents/"+tr.Id), &got)
	if got != tr {
		t.Errorf("GET after the add = %+v, want %+v", got, tr)
	}

	t.Run("no path", func(t *testing.T) {
		other := enginetest.Magnet(enginetest.Hash("root"), "")
		tr := wantCreated(t, a.addJSON(`{"magnet":"`+other+`"}`))
		// The limit is 1: it waits.
		if tr.Path != "" || tr.State != gen.TorrentStateQueued {
			t.Errorf("added without a path = %q, %s; want the root, queued", tr.Path, tr.State)
		}
	})

	t.Run("duplicate", func(t *testing.T) {
		wantError(t, a.addJSON(`{"magnet":"`+link+`","path":"Other"}`), http.StatusConflict, gen.ErrorCodeAlreadyExists)
	})

	t.Run("invalid", func(t *testing.T) {
		for name, body := range map[string]string{
			"bad magnet":    `{"magnet":"magnet:?xt=urn:btih:xyz"}`,
			"not a magnet":  `{"magnet":"https://example.com/a.torrent"}`,
			"empty magnet":  `{"magnet":""}`,
			"no magnet":     `{"path":"Linux"}`,
			"not JSON":      `magnet:?xt=urn:btih:` + testHash,
			"wrong type":    `{"magnet":42}`,
			"path not text": `{"magnet":"` + enginetest.Magnet(enginetest.Hash("path not text"), "") + `","path":1}`,
		} {
			t.Run(name, func(t *testing.T) {
				wantError(t, a.addJSON(body), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
			})
		}
	})

	t.Run("other content type", func(t *testing.T) {
		for _, ctype := range []string{"text/plain", "application/x-bittorrent", "application/x-www-form-urlencoded"} {
			rec := a.send(http.MethodPost, "/api/v1/torrents", ctype, []byte(`{"magnet":"`+link+`"}`))
			wantError(t, rec, http.StatusBadRequest, gen.ErrorCodeInvalidInput)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/torrents", nil)
		req.Header.Set("X-API-Key", testAPIKey)
		wantError(t, a.c.serve(t, a.h, req), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	})

	t.Run("no key", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/torrents", strings.NewReader(`{"magnet":"`+link+`"}`))
		req.Header.Set("Content-Type", "application/json")
		wantError(t, a.c.serve(t, a.h, req), http.StatusUnauthorized, gen.ErrorCodeUnauthorized)
	})
}

func TestAddTorrentFile(t *testing.T) {
	a := newTorrentAPI(t, 2)
	data, hash := enginetest.Torrent("debian.iso", 1000)

	// The path may come before the file.
	tr := wantCreated(t, a.addForm(
		field{name: "path", data: []byte("Linux")},
		field{name: "file", filename: "debian.torrent", data: data},
	))
	if tr.Id != hash.String() || tr.Name != "debian.iso" || tr.State != gen.TorrentStateDownloading || tr.Path != "Linux" || tr.SizeBytes != 1000 {
		t.Errorf("added torrent = %+v, want %s, debian.iso, downloading, under Linux, 1000 bytes", tr, hash)
	}
	mi, err := a.eng.MetaInfo(t.Context(), hash)
	if err != nil || !bytes.Equal(mi, data) {
		t.Errorf("the engine got %d bytes of metainfo, %v; want the %d of the file", len(mi), err, len(data))
	}

	t.Run("no path", func(t *testing.T) {
		data, _ := enginetest.Torrent("root.iso", 1000)
		if tr := wantCreated(t, a.addForm(field{name: "file", filename: "root.torrent", data: data})); tr.Path != "" {
			t.Errorf("path = %q, want the root", tr.Path)
		}
	})

	t.Run("duplicate", func(t *testing.T) {
		wantError(t, a.addForm(field{name: "file", filename: "again.torrent", data: data}), http.StatusConflict, gen.ErrorCodeAlreadyExists)
	})

	t.Run("invalid", func(t *testing.T) {
		other, _ := enginetest.Torrent("other.iso", 1000)
		for name, fields := range map[string][]field{
			"no file":      {{name: "path", data: []byte("Linux")}},
			"empty file":   {{name: "file", filename: "a.torrent"}},
			"not .torrent": {{name: "file", filename: "a.torrent", data: []byte("d4:infoi1ee")}},
			"two files":    {{name: "file", filename: "a.torrent", data: other}, {name: "file", filename: "b.torrent", data: other}},
			"two paths":    {{name: "path", data: []byte("a")}, {name: "path", data: []byte("b")}, {name: "file", filename: "a.torrent", data: other}},
			"other field":  {{name: "comment", data: []byte("x")}, {name: "file", filename: "a.torrent", data: other}},
			"long path":    {{name: "path", data: bytes.Repeat([]byte("a"), maxPathField+1)}, {name: "file", filename: "a.torrent", data: other}},
		} {
			t.Run(name, func(t *testing.T) {
				wantError(t, a.addForm(fields...), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
			})
		}
		// The body breaks off in the middle of the file.
		ctype, body := form(t, field{name: "file", filename: "a.torrent", data: other})
		wantError(t, a.send(http.MethodPost, "/api/v1/torrents", ctype, body[:len(body)/2]), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
		// No boundary to split the parts at.
		wantError(t, a.send(http.MethodPost, "/api/v1/torrents", "multipart/form-data", body), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	})

	if got := a.list(); len(got) != 2 {
		t.Errorf("torrents after the failed adds = %d, want the 2 added", len(got))
	}
}

// list returns the ids of the torrents the API reports.
func (a *torrentAPI) list() []string {
	a.t.Helper()
	var list []gen.Torrent
	decode(a.t, a.get("/api/v1/torrents"), &list)
	ids := make([]string, len(list))
	for i, tr := range list {
		ids[i] = tr.Id
	}
	return ids
}

// TestAddTorrentInvalidPath refuses save paths outside the download root,
// before anything is created on the disk.
func TestAddTorrentInvalidPath(t *testing.T) {
	a := newTorrentAPI(t, 2)
	// outside is a directory next to the root; link, in the root, points to
	// it.
	outside := filepath.Join(filepath.Dir(a.root), "outside")
	if err := os.Mkdir(outside, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(a.root, "link")); err != nil {
		t.Fatal(err)
	}
	snapshot := func() []string {
		var paths []string
		err := filepath.WalkDir(filepath.Dir(a.root), func(path string, _ os.DirEntry, err error) error {
			paths = append(paths, path)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	before := snapshot()

	data, _ := enginetest.Torrent("evil.iso", 1000)
	for _, path := range []string{"../outside/x", "../x", "/etc/vela", "a/../../x", "link", "link/sub"} {
		t.Run(path, func(t *testing.T) {
			link := enginetest.Magnet(enginetest.Hash(path), "")
			body, _ := json.Marshal(gen.AddTorrentRequest{Magnet: link, Path: &path})
			wantError(t, a.addJSON(string(body)), http.StatusBadRequest, gen.ErrorCodeInvalidPath)
			rec := a.addForm(field{name: "path", data: []byte(path)}, field{name: "file", filename: "evil.torrent", data: data})
			wantError(t, rec, http.StatusBadRequest, gen.ErrorCodeInvalidPath)
		})
	}
	if after := snapshot(); !slices.Equal(after, before) {
		t.Errorf("the disk changed:\nbefore %v\nafter  %v", before, after)
	}
	if got := a.list(); len(got) != 0 {
		t.Errorf("torrents after the refused adds = %v, want none", got)
	}
}

// brokenRow is a saved torrent that cannot be restored: its magnet link is
// damaged.
func brokenRow() store.Torrent {
	return store.Torrent{InfoHash: enginetest.Hash("broken"), Name: "broken", Magnet: "magnet:?xt=urn:btih:damaged", AddedAt: time.Now().UTC()}
}

func TestPauseResumeTorrent(t *testing.T) {
	broken := brokenRow()
	a := newTorrentAPI(t, 1, broken)
	hash := a.add("debian", "Linux")
	other := a.add("other", "")
	id := hash.String()

	for i := range 2 { // the second call changes nothing and is no error
		var tr gen.Torrent
		decodeAs(t, a.send(http.MethodPost, "/api/v1/torrents/"+id+"/pause", "", nil), http.StatusOK, &tr)
		if tr.Id != id || tr.State != gen.TorrentStatePaused || !tr.Paused {
			t.Errorf("pause #%d = %s, %s, paused %v; want %s, paused", i+1, tr.Id, tr.State, tr.Paused, id)
		}
	}
	// The pause freed the slot.
	var tr gen.Torrent
	decode(t, a.get("/api/v1/torrents/"+other.String()), &tr)
	if tr.State != gen.TorrentStateMetadata {
		t.Errorf("the other torrent after the pause = %s, want metadata", tr.State)
	}
	for i := range 2 {
		var tr gen.Torrent
		decodeAs(t, a.send(http.MethodPost, "/api/v1/torrents/"+id+"/resume", "", nil), http.StatusOK, &tr)
		// The other torrent has the slot now.
		if tr.Id != id || tr.State != gen.TorrentStateQueued || tr.Paused {
			t.Errorf("resume #%d = %s, %s, paused %v; want %s, queued, not paused", i+1, tr.Id, tr.State, tr.Paused, id)
		}
	}

	for _, action := range []string{"pause", "resume"} {
		t.Run(action+" errors", func(t *testing.T) {
			post := func(id string) *httptest.ResponseRecorder {
				return a.send(http.MethodPost, "/api/v1/torrents/"+id+"/"+action, "", nil)
			}
			wantError(t, post(enginetest.Hash("unknown").String()), http.StatusNotFound, gen.ErrorCodeNotFound)
			wantError(t, post("abc"), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
			wantError(t, post(broken.InfoHash.String()), http.StatusConflict, gen.ErrorCodeNotRestored)
		})
	}
}

func TestRedownloadTorrent(t *testing.T) {
	broken := brokenRow()
	a := newTorrentAPI(t, 1, broken)
	data, hash := enginetest.Torrent("debian.iso", 1000)
	if _, err := a.svc.Add(t.Context(), service.Source{Torrent: data}, "", false); err != nil {
		t.Fatal(err)
	}
	if err := a.eng.Update(hash, func(st *engine.Status) { st.State, st.Error = engine.StateError, "files are missing: debian.iso" }); err != nil {
		t.Fatal(err)
	}

	var tr gen.Torrent
	decodeAs(t, a.send(http.MethodPost, "/api/v1/torrents/"+hash.String()+"/redownload", "", nil), http.StatusAccepted, &tr)
	if tr.Id != hash.String() || tr.State != gen.TorrentStateDownloading || tr.Error != nil || tr.CompletedAt != nil {
		t.Errorf("redownload = %s, %s, error %v, completedAt %v; want %s, downloading, both null", tr.Id, tr.State, tr.Error, tr.CompletedAt, hash)
	}
	if n := a.eng.Verifies(hash); n != 1 {
		t.Errorf("engine Verify calls = %d, want 1", n)
	}

	post := func(id string) *httptest.ResponseRecorder {
		return a.send(http.MethodPost, "/api/v1/torrents/"+id+"/redownload", "", nil)
	}
	wantError(t, post(enginetest.Hash("unknown").String()), http.StatusNotFound, gen.ErrorCodeNotFound)
	wantError(t, post("abc"), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	wantError(t, post(broken.InfoHash.String()), http.StatusConflict, gen.ErrorCodeNotRestored)
}

func TestDeleteTorrent(t *testing.T) {
	broken := brokenRow()
	a := newTorrentAPI(t, 1, broken)
	kept := a.add("kept", "")
	removed := a.add("removed", "")
	withFiles := a.add("files", "")

	del := func(target string) *httptest.ResponseRecorder {
		return a.send(http.MethodDelete, target, "", nil)
	}
	for _, target := range []string{
		"/api/v1/torrents/" + removed.String(),
		"/api/v1/torrents/" + withFiles.String() + "?deleteFiles=true",
		// Only removing works on a torrent that could not be restored.
		"/api/v1/torrents/" + broken.InfoHash.String() + "?deleteFiles=false",
	} {
		if rec := del(target); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Errorf("DELETE %s = %d %q, want 204 and no body", target, rec.Code, rec.Body)
		}
	}
	if got, want := a.list(), []string{kept.String()}; !slices.Equal(got, want) {
		t.Errorf("torrents after the removals = %v, want %v", got, want)
	}

	wantError(t, del("/api/v1/torrents/"+removed.String()), http.StatusNotFound, gen.ErrorCodeNotFound)
	wantError(t, del("/api/v1/torrents/abc"), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	wantError(t, del("/api/v1/torrents/"+kept.String()+"?deleteFiles=yes"), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
}

func TestAddTorrentPaused(t *testing.T) {
	a := newTorrentAPI(t, 1)
	data, _ := enginetest.Torrent("paused.iso", 1000)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"json":      a.addJSON(`{"magnet":"` + enginetest.Magnet(enginetest.Hash("paused"), "") + `","paused":true}`),
		"multipart": a.addForm(field{name: "file", filename: "paused.torrent", data: data}, field{name: "paused", data: []byte("true")}),
	} {
		tr := wantCreated(t, rec)
		if tr.State != gen.TorrentStatePaused || !tr.Paused || tr.PauseReason == nil || *tr.PauseReason != gen.PauseReasonUser {
			t.Errorf("%s: added %s, paused %v, reason %v; want paused by the user", name, tr.State, tr.Paused, tr.PauseReason)
		}
	}
	// Not paused: it takes the free slot.
	tr := wantCreated(t, a.addJSON(`{"magnet":"`+enginetest.Magnet(enginetest.Hash("running"), "")+`","paused":false}`))
	if tr.State != gen.TorrentStateMetadata || tr.Paused {
		t.Errorf("added %s, paused %v; want metadata, not paused", tr.State, tr.Paused)
	}

	other, _ := enginetest.Torrent("other.iso", 1000)
	file := field{name: "file", filename: "other.torrent", data: other}
	for _, paused := range []string{"yes", "1", "", "TRUE"} {
		wantError(t, a.addForm(file, field{name: "paused", data: []byte(paused)}), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	}
	wantError(t, a.addForm(file, field{name: "paused", data: []byte("true")}, field{name: "paused", data: []byte("true")}),
		http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	wantError(t, a.addJSON(`{"magnet":"`+enginetest.Magnet(enginetest.Hash("x"), "")+`","paused":"yes"}`), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
}

func TestUpdateTorrent(t *testing.T) {
	broken := brokenRow()
	a := newTorrentAPI(t, 1, broken)
	first := a.add("first", "")
	second := a.add("second", "")
	third := a.add("third", "")
	patch := func(id, body string) *httptest.ResponseRecorder {
		return a.send(http.MethodPatch, "/api/v1/torrents/"+id, "application/json", []byte(body))
	}

	var tr gen.Torrent
	decode(t, patch(third.String(), `{"queuePosition":1}`), &tr)
	if tr.Id != third.String() || tr.QueuePosition != 1 || tr.State != gen.TorrentStateQueued {
		t.Errorf("PATCH = %s at %d, %s; want %s at 1, queued", tr.Id, tr.QueuePosition, tr.State, third)
	}
	// The broken torrent was first; it is renumbered with the others.
	if got, want := a.list(), []string{third.String(), broken.InfoHash.String(), first.String(), second.String()}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	// Past the end is the end; an empty object changes nothing.
	decode(t, patch(third.String(), `{"queuePosition":99}`), &tr)
	if tr.QueuePosition != 4 {
		t.Errorf("queuePosition after a move past the end = %d, want 4", tr.QueuePosition)
	}
	decode(t, patch(third.String(), `{}`), &tr)
	if tr.QueuePosition != 4 {
		t.Errorf("queuePosition after an empty PATCH = %d, want 4", tr.QueuePosition)
	}

	for _, body := range []string{`{"queuePosition":0}`, `{"queuePosition":null}`, `{"queuePosition":"1"}`, `{"queuePosition":1.5}`, `{"name":"x"}`, `[]`, `nope`} {
		wantError(t, patch(first.String(), body), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	}
	wantError(t, patch(enginetest.Hash("unknown").String(), `{"queuePosition":1}`), http.StatusNotFound, gen.ErrorCodeNotFound)
	wantError(t, patch("abc", `{"queuePosition":1}`), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	wantError(t, patch(broken.InfoHash.String(), `{"queuePosition":1}`), http.StatusConflict, gen.ErrorCodeNotRestored)
}

func TestSelectTorrentFiles(t *testing.T) {
	broken := brokenRow()
	a := newTorrentAPI(t, 10, broken)
	data, hash := enginetest.MultiFileTorrent("album",
		enginetest.TorrentFile{Path: "cover.jpg", Size: 1000},
		enginetest.TorrentFile{Path: "disc 1/01.flac", Size: 4000},
		enginetest.TorrentFile{Path: "empty.txt", Size: 0},
	)
	tr := wantCreated(t, a.addForm(field{name: "file", filename: "album.torrent", data: data}, field{name: "paused", data: []byte("true")}))
	put := func(id, body string) *httptest.ResponseRecorder {
		return a.send(http.MethodPut, "/api/v1/torrents/"+id+"/files", "application/json", []byte(body))
	}

	var files []gen.TorrentFile
	decode(t, put(tr.Id, `{"selected":[2,0]}`), &files)
	want := []gen.TorrentFile{
		{Index: 0, Path: "album/cover.jpg", SizeBytes: 1000, Progress: 0, Selected: true},
		{Index: 1, Path: "album/disc 1/01.flac", SizeBytes: 4000, Progress: 0, Selected: false},
		{Index: 2, Path: "album/empty.txt", SizeBytes: 0, Progress: 1, Selected: true},
	}
	if !slices.Equal(files, want) {
		t.Errorf("PUT /files =\n%+v\nwant\n%+v", files, want)
	}
	decode(t, a.get("/api/v1/torrents/"+tr.Id+"/files"), &files)
	if !slices.Equal(files, want) {
		t.Errorf("GET /files after the PUT =\n%+v\nwant\n%+v", files, want)
	}
	var got gen.Torrent
	decode(t, a.get("/api/v1/torrents/"+tr.Id), &got)
	if got.SizeBytes != 1000 {
		t.Errorf("sizeBytes = %d, want 1000: only the selected files count", got.SizeBytes)
	}

	for _, body := range []string{
		`{"selected":[]}`, `{"selected":[3]}`, `{"selected":[-1]}`, `{"selected":[0,0]}`, `{}`,
		`{"selected":null}`, `{"selected":[0],"all":true}`, `{"selected":["0"]}`,
	} {
		wantError(t, put(tr.Id, body), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
	}
	// The refused bodies changed nothing.
	if got := a.eng.Skipped(hash); !slices.Equal(got, []int{1}) {
		t.Errorf("engine skips %v, want [1]", got)
	}
	wantError(t, put(a.add("magnet", "").String(), `{"selected":[0]}`), http.StatusConflict, gen.ErrorCodeMetadataPending)
	wantError(t, put(broken.InfoHash.String(), `{"selected":[0]}`), http.StatusConflict, gen.ErrorCodeNotRestored)
	wantError(t, put(enginetest.Hash("unknown").String(), `{"selected":[0]}`), http.StatusNotFound, gen.ErrorCodeNotFound)
	wantError(t, put("abc", `{"selected":[0]}`), http.StatusBadRequest, gen.ErrorCodeInvalidInput)
}
