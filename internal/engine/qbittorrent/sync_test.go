package qbittorrent

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// waitReport polls the last report of the torrent until ok accepts it.
func waitReport(t *testing.T, e *Engine, hash engine.InfoHash, what string, ok func(*qbt.Torrent) bool) {
	t.Helper()
	waitStatus(t, e, hash, what, func(engine.Status) bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		r := e.torrents[hash].report
		return r != nil && ok(r)
	})
}

// waitAvailable waits until Available is want.
func waitAvailable(t *testing.T, e *Engine, want bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); e.Available() != want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("Available is not %v in time", want)
		}
	}
}

// TestSnapshot applies recorded replies of sync/maindata, one after another.
func TestSnapshot(t *testing.T) {
	const (
		own      = "8c212779b4abde7c6bc608063a0d008b7e40ce32"
		untagged = "54eddd830a5b58480a6143d616a97e3a6c23c439"
		foreign  = "1111111111111111111111111111111111111111"
		hybrid   = "2222222222222222222222222222222222222222"
		hybridV2 = "3333333333333333333333333333333333333333"
	)
	torrent := func(id, v1, tags string, completed int) string {
		return fmt.Sprintf(`%q:{"infohash_v1":%q,"name":"n","state":"downloading","tags":%q,"size":100,"total_size":100,
			"completed":%d,"dlspeed":7,"save_path":"/d","content_path":"/d/n","tracker":"http://t/passkey","eta":8640000}`, id, v1, tags, completed)
	}
	e := &Engine{tag: "vela", settle: 5 * time.Second, logger: slog.New(slog.DiscardHandler), torrents: map[engine.InfoHash]*entry{}}
	for _, v1 := range []string{own, untagged, hybrid} {
		hash, err := engine.ParseInfoHash(v1)
		if err != nil {
			t.Fatal(err)
		}
		ent := &entry{hash: hash, magnet: v1 == hybrid}
		ent.id, ent.ready, ent.report = hash, true, &qbt.Torrent{State: "metaDL", TotalSize: -1}
		e.torrents[hash], e.order = ent, append(e.order, ent)
	}
	start := time.Now()
	// want is each torrent of the engine as state/completed, and the IDs kept.
	for _, step := range []struct {
		name, reply string
		after       time.Duration
		want        string
		kept        []string
	}{
		{
			"full", `{"rid":1,"full_update":true,"server_state":{"x":1},"torrents":{` +
				torrent(own, own, "a, vela", 10) + "," + torrent(untagged, untagged, "", 20) + "," + torrent(foreign, foreign, "other", 30) + "," +
				`"` + hybrid + `":{"infohash_v1":"` + hybrid + `","name":"n","state":"metaDL","tags":"vela","total_size":-1}}}`,
			0, "downloading/10 downloading/20 metadata/0",
			[]string{own, hybrid, untagged},
		},
		{
			"changes", `{"rid":2,"torrents":{"` + own + `":{"completed":100,"state":"uploading"},"` + foreign + `":{"completed":31}}}`,
			time.Second, "seeding/100 downloading/20 metadata/0",
			[]string{own, hybrid, untagged},
		},
		{"no change", `{"rid":3}`, 2 * time.Second, "seeding/100 downloading/20 metadata/0", []string{own, hybrid, untagged}},
		{
			"a foreign torrent gets the tag, a hybrid its ID", `{"rid":4,"torrents":{"` + foreign + `":{"tags":"vela"},` +
				torrent(hybridV2, hybrid, "vela", 5) + `},"torrents_removed":["` + hybrid + `"]}`,
			3 * time.Second, "seeding/100 downloading/20 downloading/5",
			[]string{own, hybridV2, untagged},
		},
		{
			"removed", `{"rid":5,"torrents_removed":["` + own + `","` + foreign + `"]}`,
			4 * time.Second, "seeding/100 downloading/20 downloading/5",
			[]string{hybridV2, untagged},
		},
		{"still removed", `{"rid":6}`, 9 * time.Second, "error/0 downloading/20 downloading/5", []string{hybridV2, untagged}},
		{
			"full again", `{"rid":7,"full_update":true,"torrents":{` + torrent(own, own, "vela", 50) + "," + torrent(hybridV2, hybrid, "vela", 6) + `}}`,
			10 * time.Second, "downloading/50 downloading/20 downloading/6",
			[]string{own, hybridV2},
		},
	} {
		var data qbt.MainData
		if err := json.Unmarshal([]byte(step.reply), &data); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if err := e.apply(data, start.Add(step.after)); err != nil {
			t.Fatalf("%s: apply error = %v", step.name, err)
		}
		var got, kept []string
		list, err := e.List(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range list {
			got = append(got, fmt.Sprintf("%s/%d", st.State, st.BytesCompleted))
		}
		for id := range e.snapshot.torrents {
			kept = append(kept, id)
		}
		slices.Sort(kept)
		slices.Sort(step.kept)
		if s := strings.Join(got, " "); s != step.want || !slices.Equal(kept, step.kept) {
			t.Errorf("%s: torrents = %s, kept %v; want %s, %v", step.name, s, kept, step.want, step.kept)
		}
	}
	if id := e.order[2].id.String(); id != hybridV2 {
		t.Errorf("the ID of the hybrid torrent = %s, want %s", id, hybridV2)
	}

	var bad qbt.MainData
	if err := json.Unmarshal([]byte(`{"rid":8,"torrents":{"`+own+`":{"completed":"x"}}}`), &bad); err != nil {
		t.Fatal(err)
	}
	if err := e.apply(bad, start); err == nil {
		t.Error("apply of a malformed torrent: no error")
	}
}

// TestUploadedDoesNotShrink checks the count of the uploaded bytes when
// qBittorrent goes on from an older one after a crash, and when it does not
// have the torrent any more: the service counts what it grows by.
func TestUploadedDoesNotShrink(t *testing.T) {
	hash := enginetest.Hash("uploaded")
	ent := &entry{hash: hash}
	ent.id, ent.ready, ent.report = hash, true, &qbt.Torrent{}
	e := &Engine{
		tag: "vela", settle: time.Second, logger: slog.New(slog.DiscardHandler),
		torrents: map[engine.InfoHash]*entry{hash: ent}, order: []*entry{ent},
	}
	at := time.Now()
	for i, step := range []struct {
		reported string // empty if the torrent is not there
		want     int64
	}{{"100", 100}, {"90", 100}, {"", 100}, {"", 100}, {"110", 110}} {
		torrents := ""
		if step.reported != "" {
			torrents = fmt.Sprintf(`"%s":{"infohash_v1":"%s","state":"stalledUP","uploaded":%s}`, hash, hash, step.reported)
		}
		var data qbt.MainData
		if err := json.Unmarshal([]byte(`{"rid":1,"full_update":true,"torrents":{`+torrents+`}}`), &data); err != nil {
			t.Fatal(err)
		}
		if err := e.apply(data, at.Add(time.Duration(i)*2*time.Second)); err != nil {
			t.Fatal(err)
		}
		if st, err := e.Get(t.Context(), hash); err != nil || st.BytesUploaded != step.want {
			t.Errorf("step %d: BytesUploaded = %d, %v; want %d", i, st.BytesUploaded, err, step.want)
		}
	}
}

// TestUploadedAddedAgain checks that a torrent removed in the WebUI and added
// there again, whose count starts from zero, is counted on top of what it had
// before, but one that was only away is not.
func TestUploadedAddedAgain(t *testing.T) {
	hash := enginetest.Hash("uploaded again")
	ent := &entry{hash: hash}
	ent.id, ent.ready, ent.report = hash, true, &qbt.Torrent{}
	e := &Engine{
		tag: "vela", settle: time.Second, logger: slog.New(slog.DiscardHandler),
		torrents: map[engine.InfoHash]*entry{hash: ent}, order: []*entry{ent},
	}
	at := time.Now()
	for i, step := range []struct {
		name              string
		addedOn, reported int64 // addedOn is 0 if the torrent is not there
		want              int64
	}{
		{"first", 1000, 100, 100},
		{"missing", 0, 0, 100},
		{"gone", 0, 0, 100},
		{"back, the same one", 1000, 100, 100},
		{"missing again", 0, 0, 100},
		{"gone again", 0, 0, 100},
		{"added again", 2000, 0, 100},
		{"it uploads", 2000, 50, 150},
		{"an older count after a crash", 2000, 40, 150},
		{"it goes on", 2000, 70, 170},
		{"added again between two rounds, with an earlier clock", 1500, 5, 175},
		{"it uploads too", 1500, 10, 180},
	} {
		torrents := ""
		if step.addedOn != 0 {
			torrents = fmt.Sprintf(`"%s":{"infohash_v1":"%s","state":"stalledUP","added_on":%d,"uploaded":%d}`,
				hash, hash, step.addedOn, step.reported)
		}
		var data qbt.MainData
		if err := json.Unmarshal([]byte(`{"rid":1,"full_update":true,"torrents":{`+torrents+`}}`), &data); err != nil {
			t.Fatal(err)
		}
		if err := e.apply(data, at.Add(time.Duration(i)*2*time.Second)); err != nil {
			t.Fatal(err)
		}
		if st, err := e.Get(t.Context(), hash); err != nil || st.BytesUploaded != step.want {
			t.Errorf("%s: BytesUploaded = %d, %v; want %d", step.name, st.BytesUploaded, err, step.want)
		}
	}
}

// TestReadsDoNotCall checks that Get and List send no request.
func TestReadsDoNotCall(t *testing.T) {
	e, f := newFakeEngine(t)
	data, hash := enginetest.Torrent("reads.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	f.takeCalls()
	for range 10 {
		if _, err := e.Get(t.Context(), hash); err != nil {
			t.Errorf("Get error = %v", err)
		}
		if _, err := e.List(t.Context()); err != nil {
			t.Errorf("List error = %v", err)
		}
	}
	if calls := f.takeCalls(); len(calls) != 0 {
		t.Errorf("Get and List called %v, want no request", calls)
	}
}

// TestOutage stops qBittorrent and starts it again.
func TestOutage(t *testing.T) {
	f, opts := newFake(t)
	opts.settleTime = 50 * time.Millisecond
	logger, logs := testLogger()
	opts.Logger = logger
	e := startFakeEngine(t, opts)
	ctx := t.Context()
	data, hash := enginetest.Torrent("outage.bin", 1000)
	lost, lostHash := enginetest.Torrent("lost.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	add(t, e, engine.AddRequest{Torrent: lost})
	if err := e.SetRateLimits(ctx, engine.RateLimits{Download: 1000, Upload: 2000}); err != nil {
		t.Fatalf("SetRateLimits error = %v", err)
	}
	for _, h := range []engine.InfoHash{hash, lostHash} {
		waitStatus(t, e, h, "reported", func(st engine.Status) bool { return st.Peers > 0 })
	}
	if !e.Available() {
		t.Error("Available = false while qbittorrent runs")
	}

	f.setDown(true)
	waitAvailable(t, e, false)
	time.Sleep(3 * opts.settleTime)
	list, err := e.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("List during the outage = %+v, %v; want both torrents", list, err)
	}
	for _, st := range list {
		if st.State != engine.StateDownloading || st.Peers != 3 {
			t.Errorf("status during the outage = %+v, want the last known one", st)
		}
	}
	other, _ := enginetest.Torrent("other.bin", 1000)
	for name, call := range map[string]func() error{
		"Add": func() error {
			_, err := e.Add(ctx, engine.AddRequest{Torrent: other, SavePath: "/x"})
			return err
		},
		"Pause":            func() error { return e.Pause(ctx, hash) },
		"Resume":           func() error { return e.Resume(ctx, hash) },
		"Verify":           func() error { return e.Verify(ctx, hash) },
		"Remove":           func() error { return e.Remove(ctx, hash, false) },
		"MetaInfo":         func() error { _, err := e.MetaInfo(ctx, hash); return err },
		"Files":            func() error { _, err := e.Files(ctx, hash); return err },
		"SetFileSelection": func() error { return e.SetFileSelection(ctx, hash, nil) },
		"SetRateLimits":    func() error { return e.SetRateLimits(ctx, engine.RateLimits{}) },
	} {
		if err := call(); !errors.Is(err, engine.ErrUnavailable) {
			t.Errorf("%s during the outage: error = %v, want ErrUnavailable", name, err)
		}
	}
	if err := e.Pause(ctx, enginetest.Hash("unknown")); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Pause of an unknown torrent during the outage: error = %v, want ErrNotFound", err)
	}

	// It comes back without a torrent and with a preference changed.
	f.takeCalls()
	f.mu.Lock()
	f.torrents = slices.DeleteFunc(f.torrents, func(ft *fakeTorrent) bool { return ft.v1 == lostHash.String() })
	f.prefs["queueing_enabled"] = true
	f.mu.Unlock()
	f.restart()
	waitAvailable(t, e, true)
	f.mu.Lock()
	queueing := f.prefs["queueing_enabled"]
	f.mu.Unlock()
	if queueing != false {
		t.Error("the preferences are not enforced after the outage")
	}
	if calls := f.takeCalls(); !slices.Contains(calls, "transfer/setDownloadLimit") || !slices.Contains(calls, "transfer/setUploadLimit") {
		t.Errorf("calls after the outage = %v, want the rate limits set again", calls)
	}
	st := waitStatus(t, e, lostHash, "in error", func(st engine.Status) bool { return st.State == engine.StateError })
	if st.Error != errGone.Error() {
		t.Errorf("Error = %q, want %q", st.Error, errGone)
	}
	if err := e.Pause(ctx, hash); err != nil {
		t.Errorf("Pause after the outage: error = %v", err)
	}
	_ = e.Close() // nothing writes to the log after it
	for _, line := range []string{"qbittorrent is not available, trying again", "qbittorrent is available again"} {
		if n := strings.Count(logs.String(), line); n != 1 {
			t.Errorf("the log has %q %d times, want once:\n%s", line, n, logs)
		}
	}
}

// TestNewSession restarts qBittorrent between two rounds: the engine finds it
// up all the time, but its preferences may have changed.
func TestNewSession(t *testing.T) {
	e, f := newFakeEngine(t)
	f.mu.Lock()
	f.prefs["queueing_enabled"] = true
	f.sessions = map[string]*fakeSession{}
	f.mu.Unlock()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		f.mu.Lock()
		queueing := f.prefs["queueing_enabled"]
		f.mu.Unlock()
		if queueing == false {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the preferences are not enforced in a new session")
		}
	}
	if !e.Available() {
		t.Error("Available = false after a new session")
	}
}

// TestUnansweredCommand breaks the connection of a command.
func TestUnansweredCommand(t *testing.T) {
	e, f := newFakeEngine(t)
	data, hash := enginetest.Torrent("unanswered.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	f.setHook(func(method string, _ http.ResponseWriter, _ *http.Request) bool {
		if method == "torrents/stop" {
			panic(http.ErrAbortHandler)
		}
		return false
	})
	if err := e.Pause(t.Context(), hash); !errors.Is(err, engine.ErrUnavailable) {
		t.Errorf("Pause error = %v, want ErrUnavailable", err)
	}
}

func TestRetryWait(t *testing.T) {
	for failures, want := range map[int]time.Duration{
		1: time.Second, 2: 2 * time.Second, 5: 16 * time.Second, 6: maxRetryWait, 1000: maxRetryWait,
	} {
		if got := retryWait(time.Second, failures); got != want {
			t.Errorf("retryWait(%d) = %s, want %s", failures, got, want)
		}
	}
}

func TestOutageCause(t *testing.T) {
	a := fmt.Errorf("%w (not trying again for 59s)", qbt.ErrLoginFailed)
	b := fmt.Errorf("%w (not trying again for 58s)", qbt.ErrLoginFailed)
	if outageCause(a) != outageCause(b) {
		t.Error("two refused logins have a different cause")
	}
	if outageCause(a) == outageCause(qbt.ErrUnreachable) {
		t.Error("a refused login and no answer have the same cause")
	}
}
