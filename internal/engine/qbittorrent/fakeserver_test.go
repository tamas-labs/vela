package qbittorrent

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
	"github.com/tamas-labs/vela/internal/engine/torrentmeta"
)

// fakeQBT is a qBittorrent in memory, with what the engine uses of the
// WebAPI. It moves no data: a file is complete if it is on the disk with its
// full size and is not all zeros. Like the real one, it reports the states
// and sizes late, answers 200 to a command for an unknown hash, and gives each
// session its own changes in sync/maindata.
type fakeQBT struct {
	// lag is how old the states of torrents/info and sync/maindata can be.
	lag time.Duration

	mu       sync.Mutex
	prefs    map[string]any
	torrents []*fakeTorrent
	reported time.Time // when the states were last refreshed
	calls    []string  // the methods called, without the login, app/ and sync/
	sessions map[string]*fakeSession
	down     bool // no request is answered
	// hook, if set, sees each request first and returns whether it answered
	// it.
	hook func(method string, w http.ResponseWriter, r *http.Request) bool
}

// fakeSession is a login: the rid of the last sync/maindata, and what it has
// sent.
type fakeSession struct {
	rid  int64
	sent map[string]map[string]any
}

type fakeTorrent struct {
	id, v1        string
	name          string // of the magnet link, if it has one
	metaName      string
	metaInfo      []byte // nil until the metadata is there
	files         []qbt.File
	padding       int64
	savePath      string
	tags          string
	addedOn       int64
	stopped       bool
	stopAfterMeta bool
	checked       bool   // the data on the disk is known
	broken        string // a state that replaces the real one, e.g. missingFiles
	uploaded      int64  // on top of the 5000 bytes every torrent has uploaded
	report        map[string]any
	trackers      []qbt.Tracker
}

// newFake starts a fakeQBT with the preferences vela wants.
func newFake(t *testing.T) (*fakeQBT, Options) {
	t.Helper()
	f := &fakeQBT{lag: 20 * time.Millisecond, prefs: map[string]any{}, sessions: map[string]*fakeSession{}}
	for _, p := range preferences(settings()) {
		f.prefs[p.key] = p.value
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	logger, _ := testLogger()
	return f, Options{
		URL: srv.URL, Username: "vela", Password: testPassword, Preferences: settings(), Logger: logger,
		settleTime: 2 * time.Second, pollInterval: 5 * time.Millisecond,
	}
}

func startFakeEngine(t *testing.T, opts Options) *Engine {
	t.Helper()
	e, err := New(t.Context(), opts)
	if err != nil {
		t.Fatalf("New error = %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

// newFakeEngine starts an engine on a new fakeQBT.
func newFakeEngine(t *testing.T) (*Engine, *fakeQBT) {
	t.Helper()
	f, opts := newFake(t)
	return startFakeEngine(t, opts), f
}

// refresh computes the reports of the torrents again.
func (f *fakeQBT) refresh() {
	f.reported = time.Now()
	for _, t := range f.torrents {
		t.report = t.info()
	}
}

func (t *fakeTorrent) info() map[string]any {
	name, content := t.name, filepath.Join(t.savePath, t.v1)
	size, completed, total := int64(0), int64(0), int64(-1)
	if t.metaInfo != nil {
		content = filepath.Join(t.savePath, t.metaName)
		if name == "" {
			name = t.metaName
		}
		total = t.padding
		for _, file := range t.files {
			total += file.Size
			if file.Priority > 0 {
				size += file.Size
				completed += completedBytes(file)
			}
		}
	}
	suffix := "DL"
	if t.metaInfo != nil && t.checked && completed == size {
		suffix = "UP"
	}
	state := "stalled" + suffix
	switch {
	case t.broken != "":
		state = t.broken
	case t.stopped:
		state = "stopped" + suffix
	case t.metaInfo == nil:
		state = "metaDL"
	}
	refused, failed := false, false
	for _, tr := range t.trackers {
		refused = refused || tr.Status == qbt.TrackerError
		failed = failed || tr.Status == qbt.TrackerNotWorking || tr.Status == qbt.TrackerUnreachable
	}
	return map[string]any{
		"hash": t.id, "infohash_v1": t.v1, "name": name, "state": state, "save_path": t.savePath,
		"content_path": content, "size": size, "total_size": total, "completed": completed,
		"added_on": t.addedOn, "tags": t.tags, "num_seeds": 2, "num_leechs": 1, "dlspeed": 10, "upspeed": 20,
		"uploaded": 5000 + t.uploaded, "has_tracker_error": refused && !t.stopped, "has_other_announce_error": failed && !t.stopped,
	}
}

// check looks for the data on the disk.
func (t *fakeTorrent) check() {
	t.checked = true
	for i := range t.files {
		file := &t.files[i]
		file.Progress = 0
		data, err := os.ReadFile(filepath.Join(t.savePath, filepath.FromSlash(file.Name)))
		if err == nil && int64(len(data)) == file.Size && len(bytes.Trim(data, "\x00")) > 0 {
			file.Progress = 1
		}
	}
}

// setMetaInfo gives the torrent its metadata.
func (t *fakeTorrent) setMetaInfo(data []byte) error {
	mi, err := torrentmeta.Parse(data)
	if err != nil {
		return err
	}
	t.metaInfo, t.metaName = data, mi.Name
	for _, file := range mi.Files {
		if file.Padding {
			t.padding += file.Length
			continue
		}
		t.files = append(t.files, qbt.File{Index: len(t.files), Name: path.Join(file.Path...), Size: file.Length, Priority: 1})
	}
	return nil
}

func (f *fakeQBT) find(hash string) *fakeTorrent {
	for _, t := range f.torrents {
		if t.id == hash {
			return t
		}
	}
	return nil
}

// change runs fn on the torrent with the v1 hash.
func (f *fakeQBT) change(t *testing.T, hash engine.InfoHash, fn func(*fakeTorrent)) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, torrent := range f.torrents {
		if torrent.v1 == hash.String() {
			fn(torrent)
			return
		}
	}
	t.Fatalf("qbittorrent does not have torrent %s", hash)
}

// giveMetadata has the metadata of a magnet link arrive.
func (f *fakeQBT) giveMetadata(t *testing.T, hash engine.InfoHash, data []byte) {
	t.Helper()
	f.change(t, hash, func(torrent *fakeTorrent) {
		if err := torrent.setMetaInfo(data); err != nil {
			t.Fatal(err)
		}
		torrent.stopped = torrent.stopped || torrent.stopAfterMeta
		torrent.checked = !torrent.stopped
	})
}

func (f *fakeQBT) setHook(hook func(method string, w http.ResponseWriter, r *http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = hook
}

// failOn answers the method with the status code.
func (f *fakeQBT) failOn(method string, code int) {
	f.setHook(func(got string, w http.ResponseWriter, _ *http.Request) bool {
		if got != method {
			return false
		}
		http.Error(w, "refused by the test", code)
		return true
	})
}

// takeCalls returns the methods called since the last takeCalls.
func (f *fakeQBT) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

// setDown stops answering, or answers again.
func (f *fakeQBT) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// restart ends every session, as a restart of qBittorrent does.
func (f *fakeQBT) restart() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions, f.down = map[string]*fakeSession{}, false
}

// reports returns what is reported of the torrents, refreshed if it is older
// than the lag.
func (f *fakeQBT) reports() []map[string]any {
	if time.Since(f.reported) >= f.lag {
		f.refresh()
	}
	list := make([]map[string]any, len(f.torrents))
	for i, t := range f.torrents {
		// Only the state and the sizes of the files are late.
		now := t.info()
		for _, key := range []string{"hash", "name", "total_size", "save_path", "content_path", "tags"} {
			t.report[key] = now[key]
		}
		list[i] = t.report
	}
	return list
}

// mainData returns what changed since the last reply to the session, or
// everything if rid is not that of the reply.
func (f *fakeQBT) mainData(s *fakeSession, rid string) map[string]any {
	full := s.rid == 0 || rid != strconv.FormatInt(s.rid, 10)
	if full {
		s.sent = map[string]map[string]any{}
	}
	s.rid++
	changes, removed := map[string]map[string]any{}, []string{}
	now := map[string]map[string]any{}
	for _, report := range f.reports() {
		id := report["hash"].(string)
		now[id] = maps.Clone(report)
		delete(now[id], "hash")
		for key, value := range now[id] {
			if old, ok := s.sent[id][key]; !ok || old != value {
				if changes[id] == nil {
					changes[id] = map[string]any{}
				}
				changes[id][key] = value
			}
		}
	}
	for id := range s.sent {
		if now[id] == nil {
			removed = append(removed, id)
		}
	}
	s.sent = now
	data := map[string]any{"rid": s.rid, "torrents": changes}
	if full {
		data["full_update"] = true
	} else if len(removed) > 0 {
		data["torrents_removed"] = removed
	}
	return data
}

func (f *fakeQBT) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.torrents)
}

func (f *fakeQBT) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/api/v2/")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		panic(http.ErrAbortHandler) // closes the connection
	}
	if f.hook != nil && f.hook(method, w, r) {
		return
	}
	var session *fakeSession
	if cookie, err := r.Cookie("SID"); err == nil {
		session = f.sessions[cookie.Value]
	}
	if session == nil && method != "auth/login" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(method, "auth/") && !strings.HasPrefix(method, "app/") && !strings.HasPrefix(method, "sync/") {
		f.calls = append(f.calls, method)
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	each := func(fn func(*fakeTorrent)) {
		for hash := range strings.SplitSeq(r.PostFormValue("hashes"), "|") {
			if t := f.find(hash); t != nil {
				fn(t)
			}
		}
	}

	switch method {
	case "auth/login":
		sid := rand.Text()
		f.sessions[sid] = &fakeSession{}
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: sid, Path: "/"})
		w.WriteHeader(http.StatusNoContent)
	case "auth/logout", "transfer/setDownloadLimit", "transfer/setUploadLimit":
	case "app/webapiVersion":
		_, _ = io.WriteString(w, "2.16.2")
	case "app/version":
		_, _ = io.WriteString(w, "v5.3.2")
	case "app/preferences":
		reply(f.prefs)
	case "app/setPreferences":
		var prefs map[string]any
		_ = json.Unmarshal([]byte(r.PostFormValue("json")), &prefs)
		maps.Copy(f.prefs, prefs)
	case "transfer/speedLimitsMode":
		_, _ = io.WriteString(w, "0")
	case "torrents/add":
		f.add(w, r)
	case "torrents/info":
		list := []map[string]any{}
		tag, ids := r.PostFormValue("tag"), r.PostFormValue("hashes")
		for _, t := range f.reports() {
			if (tag == "" || t["tags"] == tag) && (ids == "" || slices.Contains(strings.Split(ids, "|"), t["hash"].(string))) {
				list = append(list, t)
			}
		}
		reply(list)
	case "sync/maindata":
		reply(f.mainData(session, r.PostFormValue("rid")))
	case "torrents/start":
		each(func(t *fakeTorrent) {
			t.stopped, t.stopAfterMeta, t.broken = false, false, ""
			if t.metaInfo != nil && !t.checked {
				t.check()
			}
		})
	case "torrents/stop":
		each(func(t *fakeTorrent) { t.stopped = true })
	case "torrents/recheck":
		each((*fakeTorrent).check)
	case "torrents/delete":
		each(func(t *fakeTorrent) {
			if r.PostFormValue("deleteFiles") == "true" && t.metaInfo != nil {
				_ = os.RemoveAll(filepath.Join(t.savePath, t.metaName))
			}
			f.torrents = slices.DeleteFunc(f.torrents, func(o *fakeTorrent) bool { return o == t })
		})
	case "torrents/files", "torrents/export", "torrents/filePrio", "torrents/trackers":
		t := f.find(r.PostFormValue("hash"))
		switch {
		case t == nil:
			http.Error(w, "", http.StatusNotFound)
		case method == "torrents/trackers":
			reply(append([]qbt.Tracker{{URL: "** [DHT] **", Status: qbt.TrackerWorking}}, t.trackers...))
		case method == "torrents/files":
			reply(append([]qbt.File{}, t.files...))
		case t.metaInfo == nil:
			http.Error(w, "Missing metadata", http.StatusConflict)
		case method == "torrents/export":
			_, _ = w.Write(t.metaInfo)
		default:
			priority, _ := strconv.Atoi(r.PostFormValue("priority"))
			for id := range strings.SplitSeq(r.PostFormValue("id"), "|") {
				i, err := strconv.Atoi(id)
				if err != nil || i >= len(t.files) {
					http.Error(w, "", http.StatusConflict)
					return
				}
				t.files[i].Priority = priority
			}
		}
	default:
		http.Error(w, "the fake does not have "+method, http.StatusNotFound)
	}
}

func (f *fakeQBT) add(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t := &fakeTorrent{
		savePath: r.FormValue("savepath"), tags: r.FormValue("tags"), addedOn: time.Now().Unix(),
		stopped: r.FormValue("stopped") == "true", stopAfterMeta: r.FormValue("stopCondition") == qbt.StopAfterMetadata,
	}
	if r.FormValue("autoTMM") != "false" || r.FormValue("contentLayout") != "Original" {
		http.Error(w, "the engine must turn autoTMM off and keep the content layout", http.StatusBadRequest)
		return
	}
	if r.FormValue("stopCondition") == "" {
		http.Error(w, "the engine must not leave the stop condition to the preferences", http.StatusBadRequest)
		return
	}
	if magnet := r.FormValue("urls"); magnet != "" {
		hash, name, err := torrentmeta.ParseMagnet(magnet)
		if err != nil {
			http.Error(w, "", http.StatusConflict)
			return
		}
		t.v1, t.name = hash.String(), name
	} else {
		file, _, err := r.FormFile("torrents")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(file)
		mi, err := torrentmeta.Parse(data)
		if err != nil || t.setMetaInfo(data) != nil {
			http.Error(w, "not a valid torrent file", http.StatusUnsupportedMediaType)
			return
		}
		t.v1 = mi.InfoHash.String()
		if !t.stopped {
			t.check()
		}
	}
	t.id = t.v1
	if f.find(t.id) != nil {
		http.Error(w, "", http.StatusConflict)
		return
	}
	t.report = t.info()
	t.report["state"] = "checkingResumeData"
	f.torrents = append(f.torrents, t)
	_, _ = fmt.Fprintf(w, `{"added_torrent_ids":[%q]}`, t.id)
}
