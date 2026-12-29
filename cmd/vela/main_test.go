package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/config"
)

// runMainEnv makes the test binary run main() instead of the tests, so the
// signal handling can be tested in a real process.
const runMainEnv = "GO_TEST_VELA_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		os.Args = []string{"vela"}
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// testEnv returns a valid environment with the directories in a temporary
// directory (the download root exists, the data directory does not yet), a
// free peer port, a free API port on the loopback, the API key testAPIKey, no
// DHT (no network traffic) and the engine that needs no other program, plus
// the extra variables.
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
		"VELA_LISTEN_ADDR":  "127.0.0.1:" + strconv.Itoa(freePort(t)),
		"VELA_DHT":          "false",
		"VELA_ENGINE":       "anacrolix",
		"VELA_API_KEY":      testAPIKey,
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

// syncBuffer is a bytes.Buffer that the daemon's goroutines can log into.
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

// listening reports whether something accepts TCP connections on port.
func listening(port string) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// apiPort returns the port of VELA_LISTEN_ADDR.
func apiPort(vars map[string]string) string {
	_, port, _ := net.SplitHostPort(vars["VELA_LISTEN_ADDR"])
	return port
}

// runUntilListening runs the daemon until it accepts connections on its API
// port, which it opens last, calls while, if any, then cancels it like a
// signal would, and returns its output.
func runUntilListening(t *testing.T, args []string, vars map[string]string, while ...func()) (stdout, stderr string, err error) {
	t.Helper()
	return runUntilListeningOn(t, args, vars, apiPort(vars), while...)
}

// runUntilListeningOn is runUntilListening for an API port that does not come
// from VELA_LISTEN_ADDR.
func runUntilListeningOn(t *testing.T, args []string, vars map[string]string, port string, while ...func()) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var outBuf, errBuf syncBuffer
	done := make(chan error, 1)
	go func() { done <- run(ctx, args, &outBuf, &errBuf, lookup(vars)) }()

	deadline := time.After(10 * time.Second)
	for !listening(port) {
		select {
		case err := <-done:
			return outBuf.String(), errBuf.String(), fmt.Errorf("run returned before listening: %w", err)
		case <-deadline:
			t.Fatalf("the daemon does not listen on port %s after 10s:\n%s", port, errBuf.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	for _, f := range while {
		f()
	}
	cancel()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return within 10s after cancel")
	}
	return outBuf.String(), errBuf.String(), err
}

// messages returns the msg values of text log lines, in order.
func messages(log string) []string {
	var msgs []string
	for line := range strings.SplitSeq(strings.TrimSpace(log), "\n") {
		_, rest, ok := strings.Cut(line, " msg=")
		if !ok {
			continue
		}
		if msg, ok := strings.CutPrefix(rest, `"`); ok {
			msg, _, _ = strings.Cut(msg, `"`)
			msgs = append(msgs, msg)
		} else {
			msg, _, _ = strings.Cut(rest, " ")
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

func TestRunVersion(t *testing.T) {
	for _, arg := range []string{"--version", "-version"} {
		t.Run(arg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			// No environment: --version must not need a valid config.
			if err := run(context.Background(), []string{arg}, &stdout, &stderr, lookup(nil)); err != nil {
				t.Fatalf("run(%q) error = %v", arg, err)
			}
			if got, want := stdout.String(), "vela dev\n"; got != want {
				t.Errorf("stdout = %q, want %q", got, want)
			}
		})
	}
}

// withoutMigrations returns the log messages without the database migrated
// lines, whose number depends on the migrations, and that number.
func withoutMigrations(msgs []string) (rest []string, migrated int) {
	for _, m := range msgs {
		if m == "database migrated" {
			migrated++
			continue
		}
		rest = append(rest, m)
	}
	return rest, migrated
}

func TestRunStartsAndStops(t *testing.T) {
	vars := testEnv(t, nil)
	stdout, stderr, err := runUntilListening(t, nil, vars)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}

	msgs, migrated := withoutMigrations(messages(stderr))
	if want := "starting,database opened,torrent client started,torrents restored,api listening,stopping,torrent client stopped,database closed,stopped"; strings.Join(msgs, ",") != want {
		t.Fatalf("log messages = %s, want %s (besides the migrations); log:\n%s", strings.Join(msgs, ","), want, stderr)
	}
	if migrated == 0 {
		t.Errorf("no database migrated line on the first run; log:\n%s", stderr)
	}
	first, _, _ := strings.Cut(stderr, "\n")
	for _, want := range []string{
		"version=dev",
		"config.ListenAddr=" + vars["VELA_LISTEN_ADDR"],
		"config.DataDir=" + vars["VELA_DATA_DIR"],
		"config.LogLevel=info",
		"config.PeerPort=" + vars["VELA_PEER_PORT"],
		"config.DHT=false",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("first log line %q does not contain %q", first, want)
		}
	}
	for _, want := range []string{
		"component=torrent port=" + vars["VELA_PEER_PORT"],
		`msg="api listening" component=api addr=` + vars["VELA_LISTEN_ADDR"],
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("log does not contain %q:\n%s", want, stderr)
		}
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if _, err := os.Stat(vars["VELA_DATA_DIR"]); err != nil {
		t.Errorf("DataDir was not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vars["VELA_DATA_DIR"], "vela.db")); err != nil {
		t.Errorf("the database was not created: %v", err)
	}
	if want := "component=store path=" + filepath.Join(vars["VELA_DATA_DIR"], "vela.db"); !strings.Contains(stderr, want) {
		t.Errorf("log does not contain %q:\n%s", want, stderr)
	}
}

func TestRunMigratesOnce(t *testing.T) {
	vars := testEnv(t, nil)
	if _, _, err := runUntilListening(t, nil, vars); err != nil {
		t.Fatalf("first run() error = %v", err)
	}
	_, stderr, err := runUntilListening(t, nil, vars)
	if err != nil {
		t.Fatalf("second run() error = %v", err)
	}
	got := strings.Join(messages(stderr), ",")
	if want := "starting,database opened,torrent client started,torrents restored,api listening,stopping,torrent client stopped,database closed,stopped"; got != want {
		t.Fatalf("second run log messages = %s, want %s; log:\n%s", got, want, stderr)
	}
}

// TestRunCancelledAtStart sends the signal before the start: the start still
// runs to the end, then the daemon stops the normal way, without an error.
func TestRunCancelledAtStart(t *testing.T) {
	vars := testEnv(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr bytes.Buffer
	if err := run(ctx, nil, &stdout, &stderr, lookup(vars)); err != nil {
		t.Fatalf("run() with a cancelled context error = %v, want nil; log:\n%s", err, stderr.String())
	}
	msgs, _ := withoutMigrations(messages(stderr.String()))
	if want := "starting,database opened,torrent client started,torrents restored,api listening,stopping,torrent client stopped,database closed,stopped"; strings.Join(msgs, ",") != want {
		t.Fatalf("log messages = %s, want %s (besides the migrations); log:\n%s", strings.Join(msgs, ","), want, stderr.String())
	}
}

func TestRunDatabaseCannotOpen(t *testing.T) {
	vars := testEnv(t, nil)
	if err := os.MkdirAll(vars["VELA_DATA_DIR"], 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vars["VELA_DATA_DIR"], "vela.db"), bytes.Repeat([]byte("not a database "), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), nil, &stdout, &stderr, lookup(vars))
	if err == nil || !strings.Contains(err.Error(), "database: open database") {
		t.Fatalf("run() error = %v, want a database error", err)
	}
	if strings.Contains(stderr.String(), "torrent client started") {
		t.Errorf("the torrent client started despite the database error:\n%s", stderr.String())
	}
}

func TestRunConfigFile(t *testing.T) {
	// The API listens on the address of the file: no VELA_LISTEN_ADDR.
	vars := testEnv(t, nil)
	port := strconv.Itoa(freePort(t))
	addr := "127.0.0.1:" + port
	delete(vars, "VELA_LISTEN_ADDR")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ListenAddr: \""+addr+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runUntilListeningOn(t, []string{"--config", path}, vars, port)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if !strings.Contains(stderr, "config.ListenAddr="+addr) {
		t.Errorf("log does not show the ListenAddr from the file:\n%s", stderr)
	}
}

func TestRunJSONLog(t *testing.T) {
	vars := testEnv(t, map[string]string{"VELA_LOG_FORMAT": "json"})
	_, stderr, err := runUntilListening(t, nil, vars)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}

	var msgs []string
	for line := range strings.SplitSeq(strings.TrimSpace(stderr), "\n") {
		var rec struct {
			Msg    string         `json:"msg"`
			Config map[string]any `json:"config"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q: %v", line, err)
		}
		if rec.Msg == "starting" && rec.Config["LogFormat"] != "json" {
			t.Errorf("starting line config = %v, want LogFormat json", rec.Config)
		}
		msgs = append(msgs, rec.Msg)
	}
	msgs, migrated := withoutMigrations(msgs)
	if got, want := strings.Join(msgs, ","), "starting,database opened,torrent client started,torrents restored,api listening,stopping,torrent client stopped,database closed,stopped"; got != want || migrated == 0 {
		t.Errorf("log messages = %s and %d migrations, want %s and at least one migration", got, migrated, want)
	}
}

func TestRunLogLevel(t *testing.T) {
	vars := testEnv(t, map[string]string{"VELA_LOG_LEVEL": "warn"})
	_, stderr, err := runUntilListening(t, nil, vars)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if stderr != "" {
		t.Errorf("info lines logged at level warn, the torrent client's included:\n%s", stderr)
	}
}

func TestRunInvalid(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		env     map[string]string
		wantErr string
	}{
		{"invalid log level", nil, map[string]string{"VELA_LOG_LEVEL": "verbose"}, `config: LogLevel "verbose" is invalid`},
		{"missing config file", []string{"--config", "/nonexistent/vela.yaml"}, nil, "config: open config file"},
		{"extra argument", []string{"serve"}, nil, "unexpected arguments"},
		{"unknown engine", nil, map[string]string{"VELA_ENGINE": "transmission"}, `config: invalid Engine "transmission"`},
		{"no login of qBittorrent", nil, map[string]string{"VELA_ENGINE": "qbittorrent", "VELA_QBITTORRENT_USERNAME": "admin"}, "config: QBittorrent.Password is empty"},
		{"invalid peer port", nil, map[string]string{"VELA_PEER_PORT": "0"}, "config: PeerPort 0 is invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), tt.args, &stdout, &stderr, lookup(testEnv(t, tt.env)))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("run() error = %v, want it to contain %q", err, tt.wantErr)
			}
			if strings.Contains(stderr.String(), "starting") {
				t.Errorf("the daemon started despite the error:\n%s", stderr.String())
			}
		})
	}
}

// TestRunQBittorrentDown selects qBittorrent where nothing answers: the daemon
// does not start, and its password is not in the log.
func TestRunQBittorrentDown(t *testing.T) {
	const password = "secret-password-0123"
	vars := testEnv(t, map[string]string{
		"VELA_ENGINE":               "qbittorrent",
		"VELA_QBITTORRENT_URL":      "http://127.0.0.1:" + strconv.Itoa(freePort(t)),
		"VELA_QBITTORRENT_USERNAME": "admin",
		"VELA_QBITTORRENT_PASSWORD": password,
		"VELA_LOG_LEVEL":            "debug",
	})
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), nil, &stdout, &stderr, lookup(vars))
	if err == nil || !strings.Contains(err.Error(), "torrent client: connect to qbittorrent") {
		t.Fatalf("run() error = %v, want one about the connection to qBittorrent", err)
	}
	if !strings.Contains(stderr.String(), "config.Engine=qbittorrent") || !strings.Contains(stderr.String(), "config.QBittorrent.Password=set") {
		t.Errorf("the log does not show the engine and that the password is set:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String()+err.Error(), password) {
		t.Errorf("the password is in the output: %v\n%s", err, stderr.String())
	}
}

func TestRunUnwritableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), nil, &stdout, &stderr, lookup(testEnv(t, map[string]string{"VELA_DOWNLOAD_DIR": dir})))
	if err == nil || !strings.Contains(err.Error(), "DownloadDir: "+dir+" is not writable") {
		t.Fatalf("run() error = %v, want a not writable error", err)
	}
}

func TestRunMissingDownloadDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-mounted")
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), nil, &stdout, &stderr, lookup(testEnv(t, map[string]string{"VELA_DOWNLOAD_DIR": dir})))
	if err == nil || !strings.Contains(err.Error(), "DownloadDir: "+dir+" does not exist") {
		t.Fatalf("run() error = %v, want a does not exist error", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("DownloadDir after run: Stat error = %v, want ErrNotExist", err)
	}
	if stderr.Len() != 0 {
		t.Errorf("log = %q, want nothing: the daemon must not start", stderr.String())
	}
}

func TestRunPeerPortInUse(t *testing.T) {
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // test cleanup
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)

	var stdout, stderr bytes.Buffer
	err = run(context.Background(), nil, &stdout, &stderr, lookup(testEnv(t, map[string]string{"VELA_PEER_PORT": port})))
	if err == nil || !strings.Contains(err.Error(), "torrent client: start torrent client") {
		t.Fatalf("run() error = %v, want a torrent client start error", err)
	}
}

func TestRunPieceCompletionCannotOpen(t *testing.T) {
	vars := testEnv(t, nil)
	if err := os.MkdirAll(filepath.Join(vars["VELA_DATA_DIR"], ".torrent.bolt.db"), 0o750); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), nil, &stdout, &stderr, lookup(vars))
	if err == nil || !strings.Contains(err.Error(), "torrent client: open piece completion database") {
		t.Fatalf("run() error = %v, want a piece completion database error", err)
	}
}

func TestRunUnknownFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"--nope"}, &stdout, &stderr, lookup(nil))
	if err == nil || errors.Is(err, flag.ErrHelp) {
		t.Fatalf("run(--nope) error = %v, want a parse error", err)
	}
}

// startDaemon runs main() in a child process with vars as the only VELA_
// variables. It returns once the daemon has logged its starting line.
func startDaemon(t *testing.T, vars map[string]string) (*exec.Cmd, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "VELA_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	// A -race binary sleeps 1s at exit by default; that would hide the
	// shutdown time being measured.
	cmd.Env = append(cmd.Env, runMainEnv+"=1", "GORACE=atexit_sleep_ms=0 "+os.Getenv("GORACE"))
	for k, v := range vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	pipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd, bufio.NewReader(pipe)
}

// waitExit reads the rest of the output and waits for the process to exit.
func waitExit(t *testing.T, cmd *exec.Cmd, out io.Reader) (exitCode int, rest string) {
	t.Helper()
	type result struct {
		code int
		rest string
	}
	done := make(chan result, 1)
	go func() {
		b, _ := io.ReadAll(out)
		_ = cmd.Wait()
		done <- result{cmd.ProcessState.ExitCode(), string(b)}
	}()
	select {
	case r := <-done:
		return r.code, r.rest
	case <-time.After(10 * time.Second):
		t.Fatal("the process did not exit within 10s")
		return 0, ""
	}
}

func TestShutdownOnSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			vars := testEnv(t, nil)
			cmd, out := startDaemon(t, vars)

			line, err := out.ReadString('\n')
			if err != nil || !strings.Contains(line, "msg=starting") {
				t.Fatalf("first line = %q, %v; want the starting line", line, err)
			}
			// The API comes last.
			for !strings.Contains(line, `msg="api listening"`) {
				if line, err = out.ReadString('\n'); err != nil {
					t.Fatalf("reading the log up to the api listening line: %v", err)
				}
			}
			for _, port := range []string{vars["VELA_PEER_PORT"], apiPort(vars)} {
				if !listening(port) {
					t.Fatalf("the daemon does not listen on port %s", port)
				}
			}

			sent := time.Now()
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			code, rest := waitExit(t, cmd, out)
			elapsed := time.Since(sent)

			if code != 0 {
				t.Errorf("exit code = %d, want 0; output:\n%s", code, rest)
			}
			if elapsed > 5*time.Second {
				t.Errorf("stopped %v after the signal, want within 5s", elapsed)
			}
			t.Logf("stopped %v after the signal", elapsed)
			if !strings.Contains(rest, "msg=stopped") {
				t.Errorf("output after the signal = %q, want msg=stopped", rest)
			}
		})
	}
}

// part stands for the HTTP server, the service, the torrent client or the
// database in a shutdown: it records its name in order when it is closed,
// and blocks until release is closed if that is set.
type part struct {
	name     string
	order    *[]string
	mu       *sync.Mutex
	release  chan struct{}
	deadline time.Duration // the time left on the context Close got
}

func (p *part) record(name string) {
	p.mu.Lock()
	*p.order = append(*p.order, name)
	p.mu.Unlock()
}

func (p *part) close() error {
	p.record(p.name)
	if p.release != nil {
		<-p.release
	}
	return nil
}

func (p *part) Close() error { return p.close() }

// servicePart is the service: its Close takes a context, and records the time
// left on it.
type servicePart struct{ *part }

func (p servicePart) Close(ctx context.Context) error {
	if d, ok := ctx.Deadline(); ok {
		p.deadline = time.Until(d)
	}
	return p.close()
}

// httpPart is the HTTP server. Its Shutdown records the time left on its
// context; if hang is set, it waits for the context to end, as for a request
// that does not finish. Close is recorded as "http close".
type httpPart struct {
	*part
	hang bool
}

func (p *httpPart) Shutdown(ctx context.Context) error {
	if d, ok := ctx.Deadline(); ok {
		p.deadline = time.Until(d)
	}
	p.record(p.name)
	if p.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (p *httpPart) Close() error {
	p.record("http close")
	return nil
}

// newParts returns an HTTP server, a watch folder, a service, a torrent
// client and a database that record the order they are closed in.
func newParts() (srv *httpPart, wat, svc servicePart, eng, db *part, order func() []string) {
	var mu sync.Mutex
	var closed []string
	srv = &httpPart{part: &part{name: "http server", order: &closed, mu: &mu}}
	wat = servicePart{&part{name: "watch folder", order: &closed, mu: &mu}}
	svc = servicePart{&part{name: "service", order: &closed, mu: &mu}}
	eng = &part{name: "torrent client", order: &closed, mu: &mu}
	db = &part{name: "database", order: &closed, mu: &mu}
	return srv, wat, svc, eng, db, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(closed)
	}
}

func TestShutdownOrder(t *testing.T) {
	srv, wat, svc, eng, db, order := newParts()
	var log bytes.Buffer
	if err := shutdown(srv, wat, svc, eng, db, slog.New(slog.NewTextHandler(&log, nil)), time.Minute, time.Hour); err != nil {
		t.Fatalf("shutdown() error = %v", err)
	}
	if got, want := strings.Join(order(), ","), "http server,watch folder,service,torrent client,database"; got != want {
		t.Errorf("closed %s, want %s", got, want)
	}
	if wat.deadline <= 59*time.Second || wat.deadline > time.Minute {
		t.Errorf("the watch folder got %v to close, want what is left of the drain time, about 1m", wat.deadline)
	}
	if srv.deadline <= 59*time.Second || srv.deadline > time.Minute {
		t.Errorf("the HTTP server got %v to shut down, want the drain time, 1m", srv.deadline)
	}
	if svc.deadline <= 59*time.Second || svc.deadline > time.Minute {
		t.Errorf("the service got %v to close, want what is left of the drain time, about 1m", svc.deadline)
	}
	if got, want := strings.Join(messages(log.String()), ","), "stopping,stopped"; got != want {
		t.Errorf("log messages = %s, want %s", got, want)
	}
}

// TestShutdownDrainTimeout checks that requests running past the drain time
// have their connections closed, and that the service is closed after them
// with the time left, none.
func TestShutdownDrainTimeout(t *testing.T) {
	srv, wat, svc, eng, db, order := newParts()
	srv.hang = true
	var log bytes.Buffer
	const drain = 50 * time.Millisecond
	if err := shutdown(srv, wat, svc, eng, db, slog.New(slog.NewTextHandler(&log, nil)), drain, time.Hour); err != nil {
		t.Fatalf("shutdown() error = %v", err)
	}
	if got, want := strings.Join(order(), ","), "http server,http close,watch folder,service,torrent client,database"; got != want {
		t.Errorf("closed %s, want %s", got, want)
	}
	if svc.deadline > 0 {
		t.Errorf("the service got %v to close, want nothing left of the drain time", svc.deadline)
	}
	if !strings.Contains(log.String(), "level=WARN msg=\"requests still running after the drain time, closing their connections\" drain=50ms") {
		t.Errorf("no warning about the requests cut:\n%s", log.String())
	}
}

func TestShutdownTimeout(t *testing.T) {
	srv, wat, svc, eng, db, order := newParts()
	// The torrent client does not return: the shutdown gives up on it.
	eng.release = make(chan struct{})
	t.Cleanup(func() { close(eng.release) })
	var log bytes.Buffer

	const limit = 100 * time.Millisecond
	start := time.Now()
	err := shutdown(srv, wat, svc, eng, db, slog.New(slog.NewTextHandler(&log, nil)), time.Minute, limit)
	if elapsed := time.Since(start); elapsed < limit || elapsed > 2*time.Second {
		t.Errorf("shutdown took %v, want a little over %v", elapsed, limit)
	}
	if want := "shutdown did not finish within 100ms, still stopping the torrent client"; err == nil || err.Error() != want {
		t.Fatalf("shutdown() error = %v, want %q", err, want)
	}
	if got, want := strings.Join(order(), ","), "http server,watch folder,service,torrent client"; got != want {
		t.Errorf("closed %s, want %s", got, want)
	}
	if got, want := strings.Join(messages(log.String()), ","), "stopping"; got != want {
		t.Errorf("log messages = %s, want %s: no stopped line", got, want)
	}
}

// TestShutdownHTTPTimeout checks that a hanging HTTP shutdown is named in the
// error.
func TestShutdownHTTPTimeout(t *testing.T) {
	srv, wat, svc, eng, db, _ := newParts()
	srv.hang = true
	err := shutdown(srv, wat, svc, eng, db, slog.New(slog.DiscardHandler), time.Hour, 50*time.Millisecond)
	if want := "shutdown did not finish within 50ms, still stopping the http server"; err == nil || err.Error() != want {
		t.Fatalf("shutdown() error = %v, want %q", err, want)
	}
}

// TestShutdownLetsRequestFinish runs a real HTTP server: on shutdown, the
// request in progress still gets its answer, and a new connection is refused.
func TestShutdownLetsRequestFinish(t *testing.T) {
	inHandler := make(chan struct{})
	finish := make(chan struct{})
	srv := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(inHandler)
			<-finish
			_, _ = io.WriteString(w, "done")
		}),
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	go func() { _ = srv.Serve(ln) }()

	type answer struct {
		body string
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		res, err := http.Get("http://" + addr + "/")
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer res.Body.Close() //nolint:errcheck // test
		b, err := io.ReadAll(res.Body)
		answered <- answer{string(b), err}
	}()
	<-inHandler

	_, wat, svc, eng, db, order := newParts()
	stopped := make(chan error, 1)
	go func() {
		stopped <- shutdown(srv, wat, svc, eng, db, slog.New(slog.DiscardHandler), 10*time.Second, time.Minute)
	}()

	// The listener closes at once; the running request holds the shutdown.
	deadline := time.Now().Add(5 * time.Second)
	for listeningAddr(addr) {
		if time.Now().After(deadline) {
			t.Fatal("the server still takes connections 5s after the shutdown began")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := order(); len(got) != 0 {
		t.Errorf("closed %v while a request runs, want nothing yet", got)
	}

	close(finish)
	if a := <-answered; a.err != nil || a.body != "done" {
		t.Errorf("the running request got %q, %v; want done", a.body, a.err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("shutdown() error = %v", err)
	}
	if got, want := strings.Join(order(), ","), "watch folder,service,torrent client,database"; got != want {
		t.Errorf("closed %s, want %s", got, want)
	}
}

// listeningAddr reports whether something accepts TCP connections on addr.
func listeningAddr(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func TestRunServesAPI(t *testing.T) {
	vars := testEnv(t, nil)
	// get sends GET path with the API key and returns the status and body.
	get := func(path string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+vars["VELA_LISTEN_ADDR"]+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-Key", testAPIKey)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			return 0, ""
		}
		defer res.Body.Close() //nolint:errcheck // test
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	var status, listStatus int
	var body, list string
	_, stderr, err := runUntilListening(t, nil, vars, func() {
		status, body = get("/api/v1/health")
		// The torrents come from the service.
		listStatus, list = get("/api/v1/torrents")
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if status != http.StatusOK || !strings.Contains(body, `"status":"ok"`) || !strings.Contains(body, `"version":"dev"`) {
		t.Errorf("GET /api/v1/health = %d %s, want 200 with ok and version dev", status, body)
	}
	if listStatus != http.StatusOK || strings.TrimSpace(list) != "[]" {
		t.Errorf("GET /api/v1/torrents = %d %s, want 200 []", listStatus, list)
	}
	if strings.Contains(stderr, "level=ERROR") {
		t.Errorf("errors in the log:\n%s", stderr)
	}
}

func TestRunListenAddrInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // test cleanup

	vars := testEnv(t, map[string]string{"VELA_LISTEN_ADDR": l.Addr().String()})
	var stdout, stderr syncBuffer
	err = run(context.Background(), nil, &stdout, &stderr, lookup(vars))
	if err == nil || !strings.Contains(err.Error(), "http server: listen tcp "+l.Addr().String()) {
		t.Fatalf("run() error = %v, want an http server listen error", err)
	}
	// Everything started before is closed.
	msgs, _ := withoutMigrations(messages(stderr.String()))
	if want := "starting,database opened,torrent client started,torrents restored,torrent client stopped,database closed"; strings.Join(msgs, ",") != want {
		t.Errorf("log messages = %s, want %s; log:\n%s", strings.Join(msgs, ","), want, stderr.String())
	}
	if listening(vars["VELA_PEER_PORT"]) {
		t.Errorf("the peer port %s is still open", vars["VELA_PEER_PORT"])
	}
}

func TestExitOnInvalidConfig(t *testing.T) {
	cmd, out := startDaemon(t, testEnv(t, map[string]string{"VELA_LOG_FORMAT": "xml"}))
	code, output := waitExit(t, cmd, out)
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if want := `vela: config: LogFormat "xml" is invalid, want one of text, json`; !strings.Contains(output, want) {
		t.Errorf("output = %q, want it to contain %q", output, want)
	}
}
