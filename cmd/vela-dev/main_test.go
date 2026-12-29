package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"go.uber.org/goleak"

	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/anacrolix"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// testEnv returns a valid environment in a temporary directory (the download
// root exists), a free peer port, no DHT and the engine that needs no other
// program, plus the extra variables.
func testEnv(t *testing.T, extra map[string]string) map[string]string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "downloads"), 0o750); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"VELA_DATA_DIR":     filepath.Join(root, "data"),
		"VELA_DOWNLOAD_DIR": filepath.Join(root, "downloads"),
		"VELA_PEER_PORT":    strconv.Itoa(freePort(t)),
		"VELA_DHT":          "false",
		"VELA_ENGINE":       "anacrolix",
		"VELA_LOG_LEVEL":    "warn",
	}
	maps.Copy(vars, extra)
	return vars
}

func lookup(vars map[string]string) config.LookupEnvFunc {
	return func(key string) (string, bool) {
		v, ok := vars[key]
		return v, ok
	}
}

// freePort returns a TCP port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // only the port number is needed
	return l.Addr().(*net.TCPAddr).Port
}

// syncBuffer is a bytes.Buffer that run's goroutines can write into while
// the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// seed is a torrent seeded on 127.0.0.1 by a separate engine.
type seed struct {
	magnet string // with the seeder as peer (x.pe), so no tracker or DHT is needed
	name   string // the file's name
	sha256 string // of the file
}

// startSeeder generates a random file of size bytes and seeds it.
func startSeeder(t *testing.T, size int64) seed {
	t.Helper()
	dir := t.TempDir()
	const name = "test.bin"
	data := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{7}).Read(data)
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)

	info := metainfo.Info{PieceLength: 64 << 10}
	if err := info.BuildFromFilePath(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	var file bytes.Buffer
	if err := (&metainfo.MetaInfo{InfoBytes: infoBytes}).Write(&file); err != nil {
		t.Fatal(err)
	}

	eng, err := anacrolix.New(t.Context(), anacrolix.Options{
		DataDir:            t.TempDir(),
		DownloadDir:        dir,
		ListenHost:         "127.0.0.1",
		MaxConnsPerTorrent: 25,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	st, err := eng.Add(t.Context(), engine.AddRequest{Torrent: file.Bytes(), SavePath: dir})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for st.State != engine.StateSeeding {
		if time.Now().After(deadline) {
			t.Fatalf("seeder state %s after 10s, want seeding", st.State)
		}
		time.Sleep(10 * time.Millisecond)
		if st, err = eng.Get(t.Context(), st.InfoHash); err != nil {
			t.Fatal(err)
		}
	}
	return seed{
		magnet: fmt.Sprintf("magnet:?xt=urn:btih:%s&x.pe=127.0.0.1:%d", st.InfoHash, eng.Port()),
		name:   name,
		sha256: hex.EncodeToString(sum[:]),
	}
}

// fileSHA256 returns the SHA-256 of a file.
func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // read only
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// start runs vela-dev in the background and returns its output buffers and
// a channel with its result.
func start(ctx context.Context, args []string, vars map[string]string) (stdout, stderr *syncBuffer, done <-chan error) {
	stdout, stderr = &syncBuffer{}, &syncBuffer{}
	ch := make(chan error, 1)
	go func() { ch <- run(ctx, args, stdout, stderr, lookup(vars)) }()
	return stdout, stderr, ch
}

// wait returns run's result, failing the test after timeout.
func wait(t *testing.T, done <-chan error, timeout time.Duration, stdout, stderr *syncBuffer) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("run did not return within %s\nstdout:\n%s\nstderr:\n%s", timeout, stdout, stderr)
		return nil
	}
}

// waitOutput waits until stdout contains want.
func waitOutput(t *testing.T, stdout, stderr *syncBuffer, done <-chan error, want string) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !strings.Contains(stdout.String(), want) {
		select {
		case err := <-done:
			t.Fatalf("run returned %v before printing %q\nstdout:\n%s\nstderr:\n%s", err, want, stdout, stderr)
		case <-deadline:
			t.Fatalf("no %q in the output after 20s\nstdout:\n%s\nstderr:\n%s", want, stdout, stderr)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestDownload(t *testing.T) {
	s := startSeeder(t, 3<<20+17)
	vars := testEnv(t, nil)

	stdout, stderr, done := start(t.Context(), []string{"-dest", "Filmek/Teszt", "-interval", "50ms", s.magnet}, vars)
	if err := wait(t, done, 30*time.Second, stdout, stderr); err != nil {
		t.Fatalf("run() error = %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	saved := filepath.Join(vars["VELA_DOWNLOAD_DIR"], "Filmek", "Teszt", s.name)
	if got := fileSHA256(t, saved); got != s.sha256 {
		t.Errorf("SHA-256 of %s = %s, want %s", saved, got, s.sha256)
	}
	out := stdout.String()
	for _, want := range []string{
		"added ",
		" to " + filepath.Join(vars["VELA_DOWNLOAD_DIR"], "Filmek", "Teszt"),
		"] " + s.name + "  seeding  100.0% of 3.0 MiB",
		"complete in ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout does not contain %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat("/proc/self/status"); err == nil {
		for _, want := range []string{" rss ", "peak RSS "} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout does not contain %q:\n%s", want, out)
			}
		}
	}
	// Without -persist the daemon's database is left alone.
	if _, err := os.Stat(filepath.Join(vars["VELA_DATA_DIR"], sqlite.FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("database in DataDir: stat error = %v, want not exist", err)
	}
}

// TestPersist adds a torrent with -persist: it is saved in the daemon's
// database, so the daemon restores it, and a second run restores it too and
// refuses to add it again.
func TestPersist(t *testing.T) {
	s := startSeeder(t, 1<<20)
	vars := testEnv(t, nil)

	stdout, stderr, done := start(t.Context(), []string{"-persist", "-dest", "Teszt", "-interval", "50ms", s.magnet}, vars)
	if err := wait(t, done, 30*time.Second, stdout, stderr); err != nil {
		t.Fatalf("run() error = %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got := fileSHA256(t, filepath.Join(vars["VELA_DOWNLOAD_DIR"], "Teszt", s.name)); got != s.sha256 {
		t.Errorf("SHA-256 of the download = %s, want %s", got, s.sha256)
	}

	db, err := sqlite.Open(t.Context(), filepath.Join(vars["VELA_DATA_DIR"], sqlite.FileName), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListTorrents(t.Context())
	if cerr := db.Close(); cerr != nil {
		t.Errorf("close the database: %v", cerr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Magnet != s.magnet || rows[0].SavePath != "Teszt" {
		t.Fatalf("saved torrents = %+v, want one with the magnet link and save path Teszt", rows)
	}

	vars["VELA_LOG_LEVEL"] = "info" // for the "torrents restored" line
	stdout, stderr, done = start(t.Context(), []string{"-persist", "-interval", "50ms", s.magnet}, vars)
	err = wait(t, done, 30*time.Second, stdout, stderr)
	if !errors.Is(err, engine.ErrAlreadyExists) || !strings.Contains(err.Error(), "vela resumes it") {
		t.Fatalf("second run() error = %v, want ErrAlreadyExists with a hint\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if !strings.Contains(stderr.String(), "count=1") {
		t.Errorf("the second run did not restore the saved torrent; stderr:\n%s", stderr)
	}
}

func TestSeedUntilInterrupted(t *testing.T) {
	s := startSeeder(t, 1<<20)
	vars := testEnv(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stdout, stderr, done := start(ctx, []string{"-seed", "-interval", "50ms", s.magnet}, vars)
	waitOutput(t, stdout, stderr, done, "seeding; press Ctrl+C to stop")
	// Still running: -seed does not exit when the download completes.
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("run returned %v while seeding", err)
	default:
	}

	cancel()
	if err := wait(t, done, 10*time.Second, stdout, stderr); err != nil {
		t.Fatalf("run() after interrupt while seeding error = %v, want nil", err)
	}
	if !strings.Contains(stdout.String(), "stopped seeding") {
		t.Errorf("stdout does not contain %q:\n%s", "stopped seeding", stdout)
	}
	if got := fileSHA256(t, filepath.Join(vars["VELA_DOWNLOAD_DIR"], s.name)); got != s.sha256 {
		t.Errorf("SHA-256 of the download = %s, want %s", got, s.sha256)
	}
}

func TestInterruptedBeforeComplete(t *testing.T) {
	// No peer: the magnet stays without metadata.
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20)
	vars := testEnv(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stdout, stderr, done := start(ctx, []string{"-interval", "20ms", magnet}, vars)
	waitOutput(t, stdout, stderr, done, "  metadata  0.0%")
	cancel()
	err := wait(t, done, 10*time.Second, stdout, stderr)
	if err == nil || !strings.Contains(err.Error(), "interrupted before the downloads completed") {
		t.Fatalf("run() error = %v, want an interrupted error", err)
	}
}

// TestInterruptedAtStart sends the signal before the start: the start, the
// adding of the torrent included, runs to the end, and the run ends as an
// interrupted one rather than with the error of a start step.
func TestInterruptedAtStart(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20)
	vars := testEnv(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	stdout, stderr, done := start(ctx, []string{"-interval", "20ms", magnet}, vars)
	err := wait(t, done, 10*time.Second, stdout, stderr)
	if err == nil || err.Error() != "interrupted before the downloads completed" {
		t.Fatalf("run() error = %v, want only the interrupted error\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if !strings.Contains(stdout.String(), "added ") {
		t.Errorf("stdout does not contain %q:\n%s", "added ", stdout)
	}
}

func TestStorageError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	s := startSeeder(t, 1<<20)
	vars := testEnv(t, nil)
	ro := filepath.Join(vars["VELA_DOWNLOAD_DIR"], "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })

	stdout, stderr, done := start(t.Context(), []string{"-dest", "ro", "-interval", "20ms", s.magnet}, vars)
	err := wait(t, done, 30*time.Second, stdout, stderr)
	if err == nil || !strings.HasPrefix(err.Error(), s.name+": ") {
		t.Fatalf("run() error = %v, want the storage error of %s\nstdout:\n%s", err, s.name, stdout)
	}
	if !strings.Contains(stdout.String(), "] "+s.name+"  error") {
		t.Errorf("stdout has no error status line:\n%s", stdout)
	}
}

func TestTorrentFileAndQueue(t *testing.T) {
	// Three torrents with a limit of one: the second and third wait.
	vars := testEnv(t, map[string]string{"VELA_MAX_ACTIVE_DOWNLOADS": "1"})
	dir := t.TempDir()
	var args []string
	for i := range 3 {
		info := fmt.Sprintf("d6:lengthi1024e4:name%d:%s12:piece lengthi16384e6:pieces20:%se", len(fmt.Sprint("f", i)), fmt.Sprint("f", i), strings.Repeat("x", 20))
		path := filepath.Join(dir, fmt.Sprint(i, ".torrent"))
		if err := os.WriteFile(path, []byte("d4:info"+info+"e"), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, path)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stdout, stderr, done := start(ctx, append([]string{"-interval", "20ms"}, args...), vars)
	waitOutput(t, stdout, stderr, done, "] f2  queued")
	cancel()
	_ = wait(t, done, 10*time.Second, stdout, stderr)
	out := stdout.String()
	for _, want := range []string{"f0 (", ", downloading\n", "f1 (", ", queued\n", "] f0  downloading", "] f1  queued"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout does not contain %q:\n%s", want, out)
		}
	}
}

// reconciler is the engine in memory as one whose client keeps its torrents.
type reconciler struct{ *fake.Engine }

func (reconciler) Restored(context.Context) error { return nil }

// TestRemoveAdded checks that the torrents are taken out of a torrent client
// that would keep them, that one failure does not stop the rest, and that any
// other engine is left alone.
func TestRemoveAdded(t *testing.T) {
	for _, keeps := range []bool{true, false} {
		mem := fake.New()
		var eng engine.Engine = mem
		if keeps {
			eng = reconciler{mem}
		}
		db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), sqlite.FileName), slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		svc, err := service.New(t.Context(), eng, db, service.Options{DownloadDir: t.TempDir(), MaxActiveDownloads: 1})
		if err != nil {
			t.Fatal(err)
		}
		hashes := []engine.InfoHash{enginetest.Hash("unknown")}
		for _, name := range []string{"a", "b"} {
			hash := enginetest.Hash(name)
			if _, err := svc.Add(t.Context(), service.Source{Magnet: enginetest.Magnet(hash, name)}, "", false); err != nil {
				t.Fatal(err)
			}
			hashes = append(hashes, hash)
		}
		err = removeAdded(eng, svc, hashes)
		left, lerr := mem.List(t.Context())
		if lerr != nil {
			t.Fatal(lerr)
		}
		if keeps && (!errors.Is(err, engine.ErrNotFound) || len(left) != 0) {
			t.Errorf("removeAdded() = %v, %d torrents left; want ErrNotFound for the unknown one, and none left", err, len(left))
		}
		if !keeps && (err != nil || len(left) != 2) {
			t.Errorf("removeAdded() of an engine that keeps nothing = %v, %d torrents left; want nothing done", err, len(left))
		}
		if err := errors.Join(svc.Close(context.Background()), eng.Close(), db.Close()); err != nil {
			t.Error(err)
		}
	}
}

func TestArgErrors(t *testing.T) {
	vars := testEnv(t, nil)
	tooBig := filepath.Join(t.TempDir(), "big.torrent")
	if err := os.WriteFile(tooBig, make([]byte, maxTorrentFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("cd", 20)

	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no source", nil, "no magnet link or .torrent file given"},
		{"missing file", []string{"/nonexistent.torrent"}, "torrent file: open /nonexistent.torrent"},
		{"file too big", []string{tooBig}, "is larger than 16.0 MiB"},
		{"bad interval", []string{"-interval", "0s", magnet}, "-interval 0s is invalid"},
		{"unknown flag", []string{"-nope", magnet}, "flag provided but not defined"},
		{"unknown engine", []string{"-engine", "transmission", magnet}, `invalid Engine "transmission"`},
		{"engine without its login", []string{"-engine", "qbittorrent", magnet}, "QBittorrent.Username is empty"},
		{"dest outside the root", []string{"-dest", "../x", magnet}, "leads outside the download root"},
		{"bad magnet", []string{"magnet:?xt=urn:btih:nope"}, "invalid input"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A bug that lets the run start would wait for peers forever.
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var stdout, stderr bytes.Buffer
			err := run(ctx, tt.args, &stdout, &stderr, lookup(vars))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("run() error = %v, want one containing %q", err, tt.want)
			}
		})
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := run(ctx, []string{"-dest", "../x", magnet}, &stdout, &stderr, lookup(vars))
	if !errors.Is(err, service.ErrInvalidPath) {
		t.Errorf("run() with -dest ../x error = %v, want ErrInvalidPath", err)
	}
}

func TestVersionAndHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), []string{"-version"}, &stdout, &stderr, lookup(nil)); err != nil {
		t.Fatalf("run(-version) error = %v", err)
	}
	if got := stdout.String(); got != "vela-dev dev\n" {
		t.Errorf("run(-version) stdout = %q, want %q", got, "vela-dev dev\n")
	}

	stdout.Reset()
	stderr.Reset()
	if err := run(t.Context(), []string{"-h"}, &stdout, &stderr, lookup(nil)); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("run(-h) error = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(stderr.String(), "usage: vela-dev [flags] magnet-link|file.torrent") {
		t.Errorf("run(-h) stderr has no usage line:\n%s", stderr.String())
	}
}

func TestParseProcStatus(t *testing.T) {
	status := "Name:\tvela-dev\nVmHWM:\t   51200 kB\nVmRSS:\t   40960 kB\nThreads:\t9\n"
	for field, want := range map[string]int64{"VmHWM": 50 << 20, "VmRSS": 40 << 20} {
		if got, ok := parseProcStatus(status, field); !ok || got != want {
			t.Errorf("parseProcStatus(%s) = %d, %v; want %d, true", field, got, ok, want)
		}
	}
	for _, field := range []string{"VmSwap", "Threads", "Vm"} {
		if got, ok := parseProcStatus(status, field); ok {
			t.Errorf("parseProcStatus(%s) = %d, true; want false", field, got)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0:                  "0 B",
		1023:               "1023 B",
		1024:               "1.0 KiB",
		11*1<<20 + 300<<10: "11.3 MiB",
		754 << 20:          "754.0 MiB",
		3 << 30:            "3.0 GiB",
	} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// failWriter fails every write.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestStdoutError(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("ef", 20)
	var stderr syncBuffer
	err := run(t.Context(), []string{magnet}, failWriter{}, &stderr, lookup(testEnv(t, nil)))
	if err == nil || !strings.Contains(err.Error(), "broken pipe") {
		t.Fatalf("run() with a failing stdout error = %v, want broken pipe", err)
	}
}
