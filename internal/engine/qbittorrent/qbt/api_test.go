package qbt

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/tamas-labs/vela/internal/engine"
)

// hashA and hashB are the torrents of the files in testdata.
func hashA() engine.InfoHash { return mustHash("8c212779b4abde7c6bc608063a0d008b7e40ce32") }
func hashB() engine.InfoHash { return mustHash("54eddd830a5b58480a6143d616a97e3a6c23c439") }

func mustHash(s string) engine.InfoHash {
	h, err := engine.ParseInfoHash(s)
	if err != nil {
		panic(err)
	}
	return h
}

// recorder records the forms of the calls of one method.
type recorder struct {
	mu    sync.Mutex
	forms []url.Values
}

func (r *recorder) handler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.forms = append(r.forms, req.PostForm)
		r.mu.Unlock()
		next(w, req)
	}
}

func (r *recorder) last(t *testing.T) url.Values {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.forms) == 0 {
		t.Fatal("the method was not called")
	}
	return r.forms[len(r.forms)-1]
}

func TestFormCalls(t *testing.T) {
	ok := textHandler("")
	tests := []struct {
		name   string
		method string
		reply  http.HandlerFunc
		call   func(context.Context, *Client) error
		want   url.Values
	}{
		{
			"Stop", "torrents/stop", ok, func(ctx context.Context, c *Client) error { return c.Stop(ctx, hashA(), hashB()) },
			url.Values{"hashes": {hashA().String() + "|" + hashB().String()}},
		},
		{
			"Start", "torrents/start", ok, func(ctx context.Context, c *Client) error { return c.Start(ctx, hashA()) },
			url.Values{"hashes": {hashA().String()}},
		},
		{
			"Recheck", "torrents/recheck", ok, func(ctx context.Context, c *Client) error { return c.Recheck(ctx, hashB()) },
			url.Values{"hashes": {hashB().String()}},
		},
		{
			"Delete with files", "torrents/delete", ok, func(ctx context.Context, c *Client) error { return c.Delete(ctx, true, hashA()) },
			url.Values{"hashes": {hashA().String()}, "deleteFiles": {"true"}},
		},
		{
			"Delete without files", "torrents/delete", ok, func(ctx context.Context, c *Client) error { return c.Delete(ctx, false, hashA(), hashB()) },
			url.Values{"hashes": {hashA().String() + "|" + hashB().String()}, "deleteFiles": {"false"}},
		},
		{"Torrents", "torrents/info", fileHandler(t, "torrents_info.json"), func(ctx context.Context, c *Client) error {
			_, err := c.Torrents(ctx, InfoFilter{Tag: "vela", Hashes: []engine.InfoHash{hashA(), hashB()}})
			return err
		}, url.Values{"tag": {"vela"}, "hashes": {hashA().String() + "|" + hashB().String()}}},
		{"Torrents unfiltered", "torrents/info", fileHandler(t, "torrents_info.json"), func(ctx context.Context, c *Client) error {
			_, err := c.Torrents(ctx, InfoFilter{})
			return err
		}, url.Values{}},
		{"MainData", "sync/maindata", fileHandler(t, "maindata_partial.json"), func(ctx context.Context, c *Client) error {
			_, err := c.MainData(ctx, 7)
			return err
		}, url.Values{"rid": {"7"}}},
		{"Export", "torrents/export", textHandler("d4:infod4:name1:xee"), func(ctx context.Context, c *Client) error {
			_, err := c.Export(ctx, hashA())
			return err
		}, url.Values{"hash": {hashA().String()}}},
		{"Files", "torrents/files", fileHandler(t, "files.json"), func(ctx context.Context, c *Client) error {
			_, err := c.Files(ctx, hashB())
			return err
		}, url.Values{"hash": {hashB().String()}}},
		{"SetFilePriority", "torrents/filePrio", ok, func(ctx context.Context, c *Client) error {
			return c.SetFilePriority(ctx, hashA(), []int{0, 2}, FilePriorityNone)
		}, url.Values{"hash": {hashA().String()}, "id": {"0|2"}, "priority": {"0"}}},
		{"Trackers", "torrents/trackers", fileHandler(t, "trackers.json"), func(ctx context.Context, c *Client) error {
			_, err := c.Trackers(ctx, hashA())
			return err
		}, url.Values{"hash": {hashA().String()}}},
		{"SetDownloadLimit", "transfer/setDownloadLimit", ok, func(ctx context.Context, c *Client) error {
			return c.SetDownloadLimit(ctx, 1<<20)
		}, url.Values{"limit": {"1048576"}}},
		{"SetUploadLimit", "transfer/setUploadLimit", ok, func(ctx context.Context, c *Client) error {
			return c.SetUploadLimit(ctx, 0)
		}, url.Values{"limit": {"0"}}},
		{"SetDownloadLimit over 32 bits", "transfer/setDownloadLimit", ok, func(ctx context.Context, c *Client) error {
			return c.SetDownloadLimit(ctx, 1<<40)
		}, url.Values{"limit": {"2147483647"}}},
		{"ToggleAltSpeedMode", "transfer/toggleSpeedLimitsMode", ok, func(ctx context.Context, c *Client) error {
			return c.ToggleAltSpeedMode(ctx)
		}, url.Values{}},
		{"SetPreferences", "app/setPreferences", ok, func(ctx context.Context, c *Client) error {
			return c.SetPreferences(ctx, map[string]any{"queueing_enabled": false, "listen_port": 51413, "save_path": "/volume1/downloads"})
		}, url.Values{"json": {`{"listen_port":51413,"queueing_enabled":false,"save_path":"/volume1/downloads"}`}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			var rec recorder
			f.handle(tt.method, rec.handler(tt.reply))
			c := newClient(t, f)
			if err := tt.call(t.Context(), c); err != nil {
				t.Fatalf("error = %v", err)
			}
			if got := rec.last(t); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("form = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNegativeLimit(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f)
	if err := c.SetDownloadLimit(t.Context(), -1); err == nil {
		t.Error("SetDownloadLimit(-1) error = nil, want an error")
	}
	if err := c.SetUploadLimit(t.Context(), -1); err == nil {
		t.Error("SetUploadLimit(-1) error = nil, want an error")
	}
	for _, method := range []string{"transfer/setDownloadLimit", "transfer/setUploadLimit"} {
		if n := f.callCount(method); n != 0 {
			t.Errorf("%s called %d times, want none", method, n)
		}
	}
}

func TestSetFilePriorityInvalid(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f)
	for name, call := range map[string]func() error{
		"no files":         func() error { return c.SetFilePriority(t.Context(), hashA(), nil, FilePriorityNone) },
		"negative index":   func() error { return c.SetFilePriority(t.Context(), hashA(), []int{-1}, FilePriorityNone) },
		"unknown priority": func() error { return c.SetFilePriority(t.Context(), hashA(), []int{0}, 2) },
	} {
		if err := call(); err == nil {
			t.Errorf("%s: error = nil, want an error", name)
		}
	}
	if n := f.callCount("torrents/filePrio"); n != 0 {
		t.Errorf("torrents/filePrio called %d times, want none", n)
	}
}

func TestNoHashes(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f)
	calls := map[string]func() error{
		"Stop":    func() error { return c.Stop(t.Context()) },
		"Start":   func() error { return c.Start(t.Context()) },
		"Recheck": func() error { return c.Recheck(t.Context()) },
		"Delete":  func() error { return c.Delete(t.Context(), true) },
	}
	for name, call := range calls {
		if err := call(); err == nil {
			t.Errorf("%s without hashes error = nil, want an error", name)
		}
	}
	if n := f.loginCount(); n != 0 {
		t.Errorf("logins = %d, want 0: nothing goes to qBittorrent", n)
	}
}

func TestTorrents(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/info", fileHandler(t, "torrents_info.json"))
	list, err := newClient(t, f).Torrents(t.Context(), InfoFilter{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Torrent{
		{
			Hash: hashA().String(), InfohashV1: hashA().String(),
			Name: "debian-13.2.0-arm64-netinst.iso", State: "stalledUP", SavePath: "/volume1/downloads/Linux",
			ContentPath: "/volume1/downloads/Linux/debian-13.2.0-arm64-netinst.iso",
			Size:        734003200, TotalSize: 734003200, Completed: 734003200, Progress: 1,
			UPSpeed: 16384, Uploaded: 792723456, NumLeechs: 1, AddedOn: 1765900000, CompletionOn: 1765903600,
			Tags: "vela", Tracker: "http://bttracker.debian.org:6969/announce", TrackersCount: 1,
		},
		{
			Hash: hashB().String(), InfohashV1: hashB().String(),
			Name: hashB().String(), State: "metaDL", SavePath: "/volume1/downloads/Filmek",
			ContentPath: "/volume1/downloads/Filmek/" + hashB().String(),
			TotalSize:   -1, AddedOn: 1765995000, CompletionOn: -28800, Tags: "kezi, vela",
		},
	}
	if !reflect.DeepEqual(list, want) {
		t.Errorf("Torrents =\n%+v\nwant\n%+v", list, want)
	}
}

func TestHasTag(t *testing.T) {
	tests := []struct {
		tags string
		want bool
	}{
		{"vela", true},
		{"kezi, vela", true},
		{"vela,kezi", true},
		{"vela-dev", false},
		{"", false},
		{"nem vela", false},
	}
	for _, tt := range tests {
		if got := (Torrent{Tags: tt.tags}).HasTag("vela"); got != tt.want {
			t.Errorf("HasTag(vela) of tags %q = %v, want %v", tt.tags, got, tt.want)
		}
	}
}

func TestMainData(t *testing.T) {
	f := newFake(t)
	f.handle("sync/maindata", func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("rid") == "0" {
			fileHandler(t, "maindata_full.json")(w, r)
			return
		}
		fileHandler(t, "maindata_partial.json")(w, r)
	})
	c := newClient(t, f)

	full, err := c.MainData(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if full.RID != 1 || !full.FullUpdate || len(full.Torrents) != 2 || len(full.TorrentsRemoved) != 0 {
		t.Fatalf("full MainData = rid %d, full %v, %d torrents, %d removed; want 1, true, 2, 0",
			full.RID, full.FullUpdate, len(full.Torrents), len(full.TorrentsRemoved))
	}
	snapshot := map[string]*Torrent{}
	for hash, u := range full.Torrents {
		tor := &Torrent{Hash: hash}
		if err := u.ApplyTo(tor); err != nil {
			t.Fatal(err)
		}
		snapshot[hash] = tor
	}

	part, err := c.MainData(t.Context(), full.RID)
	if err != nil {
		t.Fatal(err)
	}
	if part.RID != 2 || part.FullUpdate || len(part.Torrents) != 1 {
		t.Fatalf("partial MainData = rid %d, full %v, %d torrents; want 2, false, 1", part.RID, part.FullUpdate, len(part.Torrents))
	}
	if !reflect.DeepEqual(part.TorrentsRemoved, []string{hashA().String()}) {
		t.Errorf("TorrentsRemoved = %v, want [%s]", part.TorrentsRemoved, hashA())
	}
	if err := part.Torrents[hashB().String()].ApplyTo(snapshot[hashB().String()]); err != nil {
		t.Fatal(err)
	}
	got := *snapshot[hashB().String()]
	want := Torrent{
		Hash: hashB().String(), InfohashV1: hashB().String(),
		Name: "Big Buck Bunny", State: "downloading", SavePath: "/volume1/downloads/Filmek",
		Size: 276445467, TotalSize: 276445467, Completed: 1048576, Progress: 0.0037,
		DLSpeed: 1048576, NumSeeds: 4, AddedOn: 1765995000, CompletionOn: -28800, Tags: "vela",
	}
	if got != want {
		t.Errorf("after the partial update =\n%+v\nwant\n%+v (the fields not in the update kept)", got, want)
	}
}

func TestTorrentUpdateEmpty(t *testing.T) {
	tor := Torrent{Name: "kept"}
	if err := (TorrentUpdate{}).ApplyTo(&tor); err != nil || tor.Name != "kept" {
		t.Errorf("ApplyTo of an empty update = %+v, %v; want the torrent unchanged", tor, err)
	}
}

func TestFiles(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/files", fileHandler(t, "files.json"))
	files, err := newClient(t, f).Files(t.Context(), hashB())
	if err != nil {
		t.Fatal(err)
	}
	want := []File{
		{Index: 0, Name: "Big Buck Bunny/Big Buck Bunny.en.srt", Size: 140, Progress: 1, Priority: 1},
		{Index: 1, Name: "Big Buck Bunny/Big Buck Bunny.mp4", Size: 276134947, Progress: 0.0038, Priority: 1},
		{Index: 2, Name: "Big Buck Bunny/poster.jpg", Size: 310380, Priority: 0},
	}
	if !reflect.DeepEqual(files, want) {
		t.Errorf("Files =\n%+v\nwant\n%+v", files, want)
	}
}

func TestTrackers(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/trackers", fileHandler(t, "trackers.json"))
	trackers, err := newClient(t, f).Trackers(t.Context(), hashA())
	if err != nil {
		t.Fatal(err)
	}
	if len(trackers) != 4 {
		t.Fatalf("Trackers = %d entries, want 4", len(trackers))
	}
	want := Tracker{URL: "https://tracker.example/announce", Status: TrackerNotWorking, NumPeers: -1, Msg: "client not allowed"}
	if trackers[3] != want {
		t.Errorf("Trackers[3] = %+v, want %+v", trackers[3], want)
	}
	if trackers[0].Status != TrackerWorking || trackers[0].URL != "** [DHT] **" {
		t.Errorf("Trackers[0] = %+v, want the working DHT entry", trackers[0])
	}
}

func TestPreferences(t *testing.T) {
	f := newFake(t)
	f.handle("app/preferences", fileHandler(t, "preferences.json"))
	prefs, err := newClient(t, f).Preferences(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"queueing_enabled":       "false",
		"listen_port":            "51413",
		"torrent_content_layout": `"Original"`,
		"scan_dirs":              "{}",
	} {
		if got := string(prefs[key]); got != want {
			t.Errorf("preference %s = %s, want %s", key, got, want)
		}
	}
}

func TestAltSpeedMode(t *testing.T) {
	for _, tt := range []struct {
		reply   string
		want    bool
		wantErr bool
	}{
		{"1", true, false},
		{"0", false, false},
		{"0\n", false, false},
		{"2", false, true},
		{"", false, true},
	} {
		t.Run(tt.reply, func(t *testing.T) {
			f := newFake(t)
			f.handle("transfer/speedLimitsMode", textHandler(tt.reply))
			got, err := newClient(t, f).AltSpeedMode(t.Context())
			if (err != nil) != tt.wantErr {
				t.Fatalf("AltSpeedMode() error = %v, want error: %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("AltSpeedMode() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExport(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/export", textHandler("d4:infod4:name1:xee"))
	data, err := newClient(t, f).Export(t.Context(), hashA())
	if err != nil || string(data) != "d4:infod4:name1:xee" {
		t.Errorf("Export = %q, %v; want the .torrent file", data, err)
	}

	f.handle("torrents/export", statusHandler(http.StatusConflict, "Conflict"))
	if _, err := newClient(t, f).Export(t.Context(), hashB()); err == nil {
		t.Error("Export without metadata error = nil, want an error")
	}
}

// addedPart is a part of a torrents/add request.
type addedPart struct {
	filename, contentType, value string
}

// recordAdd records the parts of the torrents/add requests, by name, and
// answers them with reply.
func recordAdd(t *testing.T, f *fakeQBT, reply http.HandlerFunc) func() map[string]addedPart {
	t.Helper()
	var mu sync.Mutex
	var parts map[string]addedPart
	f.handle("torrents/add", func(w http.ResponseWriter, r *http.Request) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got := map[string]addedPart{}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(p)
			got[p.FormName()] = addedPart{p.FileName(), p.Header.Get("Content-Type"), string(data)}
		}
		mu.Lock()
		parts = got
		mu.Unlock()
		reply(w, r)
	})
	return func() map[string]addedPart {
		mu.Lock()
		defer mu.Unlock()
		return parts
	}
}

func TestAddMagnet(t *testing.T) {
	f := newFake(t)
	parts := recordAdd(t, f, textHandler("Ok."))
	magnet := "magnet:?xt=urn:btih:" + hashA().String() + "&dn=debian"
	err := newClient(t, f).Add(t.Context(), AddOptions{
		Magnet: magnet, SavePath: "/volume1/downloads/Linux", Stopped: true,
		Tags: []string{"vela", "teszt"}, ContentLayout: "Original", StopCondition: StopAfterMetadata,
	})
	if err != nil {
		t.Fatalf("Add error = %v", err)
	}
	want := map[string]addedPart{
		"urls":          {value: magnet},
		"savepath":      {value: "/volume1/downloads/Linux"},
		"stopped":       {value: "true"},
		"autoTMM":       {value: "false"},
		"tags":          {value: "vela,teszt"},
		"contentLayout": {value: "Original"},
		"stopCondition": {value: "MetadataReceived"},
	}
	if got := parts(); !reflect.DeepEqual(got, want) {
		t.Errorf("parts =\n%+v\nwant\n%+v", got, want)
	}
}

func TestAddTorrentFile(t *testing.T) {
	f := newFake(t)
	parts := recordAdd(t, f, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	data := "d4:infod6:lengthi5e4:name5:a.bin12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee"
	if err := newClient(t, f).Add(t.Context(), AddOptions{Torrent: []byte(data), SavePath: "/volume1/downloads"}); err != nil {
		t.Fatalf("Add error = %v", err)
	}
	want := map[string]addedPart{
		"torrents": {filename: "add.torrent", contentType: "application/x-bittorrent", value: data},
		"savepath": {value: "/volume1/downloads"},
		"stopped":  {value: "false"},
		"autoTMM":  {value: "false"},
	}
	if got := parts(); !reflect.DeepEqual(got, want) {
		t.Errorf("parts =\n%+v\nwant\n%+v", got, want)
	}
}

func TestAddNotAdded(t *testing.T) {
	tests := []struct {
		name  string
		reply http.HandlerFunc
		want  error
	}{
		{"409 since 5.2", statusHandler(http.StatusConflict, "Conflict"), ErrNotAdded},
		{"Fails. before 5.2", textHandler("Fails."), ErrNotAdded},
		{"invalid torrent file", statusHandler(http.StatusUnsupportedMediaType, "Unsupported Media Type"), ErrInvalidTorrent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			recordAdd(t, f, tt.reply)
			err := newClient(t, f).Add(t.Context(), AddOptions{Magnet: "magnet:?xt=urn:btih:" + hashA().String(), SavePath: "/volume1/downloads"})
			if !errors.Is(err, tt.want) {
				t.Errorf("Add error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestAddInvalidOptions(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:" + hashA().String()
	for name, opts := range map[string]AddOptions{
		"no source":     {SavePath: "/volume1/downloads"},
		"two sources":   {Magnet: magnet, Torrent: []byte("d4:infodee"), SavePath: "/volume1/downloads"},
		"no save path":  {Magnet: magnet},
		"empty tag":     {Magnet: magnet, SavePath: "/volume1/downloads", Tags: []string{""}},
		"tag a comma":   {Magnet: magnet, SavePath: "/volume1/downloads", Tags: []string{"a,b"}},
		"second tag ok": {Magnet: magnet, SavePath: "/volume1/downloads", Tags: []string{"vela", "x,y"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			if err := newClient(t, f).Add(t.Context(), opts); err == nil {
				t.Error("Add error = nil, want an error")
			}
			if n := f.loginCount(); n != 0 {
				t.Errorf("logins = %d, want 0: nothing goes to qBittorrent", n)
			}
		})
	}
}

func TestSetPreferencesJSON(t *testing.T) {
	f := newFake(t)
	var rec recorder
	f.handle("app/setPreferences", rec.handler(textHandler("")))
	if err := newClient(t, f).SetPreferences(t.Context(), map[string]any{"scan_dirs": map[string]int{}, "max_ratio": -1.0}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(rec.last(t).Get("json")), &got); err != nil {
		t.Fatalf("json form value: %v", err)
	}
	if !reflect.DeepEqual(got, map[string]any{"scan_dirs": map[string]any{}, "max_ratio": -1.0}) {
		t.Errorf("json = %v", got)
	}
}

func TestEveryCallIsPost(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f)
	if _, err := c.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("no request recorded")
	}
	for _, r := range f.requests {
		if !strings.HasPrefix(r, "POST ") {
			t.Errorf("request %s, want POST", r)
		}
	}
}
