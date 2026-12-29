package anacrolix

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	utp "github.com/anacrolix/go-utp"
	"go.uber.org/goleak"
)

// TestMain also fails the package if a test leaves a goroutine behind.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// TestReleaseCode makes sure the tests run the uTP code of the release build.
// With cgo (needed by -race) anacrolix would use the C libutp unless the
// purego_utp tag is set, as make test does.
func TestReleaseCode(t *testing.T) {
	if utp.Default != utp.PureGo {
		t.Fatalf("uTP implementation = %v, want purego as in the CGO_ENABLED=0 build; run the tests with make test", utp.Default)
	}
}

// testOptions returns options for a client on 127.0.0.1 with a free port and
// no DHT, so the tests do not reach the network.
func testOptions(t *testing.T) Options {
	t.Helper()
	root := t.TempDir()
	return Options{
		DataDir:            filepath.Join(root, "data"),
		DownloadDir:        filepath.Join(root, "downloads"),
		PeerPort:           0,
		ListenHost:         "127.0.0.1",
		MaxConnsPerTorrent: 25,
		DHT:                false,
	}
}

// syncBuffer is a bytes.Buffer that the client's goroutines can log into.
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

// portInUse reports whether network (tcp4 or udp4) cannot bind port on
// 127.0.0.1 because something else holds it.
func portInUse(t *testing.T, network string, port int) bool {
	t.Helper()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	var err error
	if strings.HasPrefix(network, "tcp") {
		var l net.Listener
		if l, err = net.Listen(network, addr); err == nil {
			_ = l.Close()
		}
	} else {
		var c net.PacketConn
		if c, err = net.ListenPacket(network, addr); err == nil {
			_ = c.Close()
		}
	}
	if err == nil {
		return false
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("bind %s %s: %v", network, addr, err)
	}
	return true
}

func TestStartAndClose(t *testing.T) {
	opts := testOptions(t)
	var logs syncBuffer
	opts.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))

	e, err := New(context.Background(), opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	port := e.Port()
	if port == 0 {
		t.Fatal("Port() = 0, want the port the client listens on")
	}
	if !portInUse(t, "tcp4", port) {
		t.Errorf("the client does not listen on tcp4 port %d", port)
	}
	// Only the DHT, off here, uses UDP: uTP is turned off.
	if portInUse(t, "udp4", port) {
		t.Errorf("the client listens on udp4 port %d without DHT", port)
	}
	if _, err := os.Stat(filepath.Join(opts.DataDir, ".torrent.bolt.db")); err != nil {
		t.Errorf("piece completion database is missing from DataDir: %v", err)
	}

	if err := e.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := e.Close(); err != nil {
		t.Errorf("second Close() error = %v, want nil", err)
	}

	// Nothing is left running and the port is free again. The client closes
	// its listeners in the background, so allow it a moment.
	goleak.VerifyNone(t)
	deadline := time.Now().Add(2 * time.Second)
	for portInUse(t, "tcp4", port) {
		if time.Now().After(deadline) {
			t.Fatalf("tcp4 port %d is still in use after Close", port)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The piece completion database was closed: a new client can open it.
	again, err := New(context.Background(), opts)
	if err != nil {
		t.Fatalf("New() after Close error = %v", err)
	}
	closeEngine(t, again)

	for _, want := range []string{
		"msg=\"torrent client started\" port=" + strconv.Itoa(port) + " dht=false",
		"msg=\"torrent client stopped\"",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs do not contain %q:\n%s", want, logs.String())
		}
	}
}

func TestFixedPeerPort(t *testing.T) {
	// Find a free port, then ask for it explicitly.
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	opts := testOptions(t)
	opts.PeerPort = port
	e, err := New(context.Background(), opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer closeEngine(t, e)
	if got := e.Port(); got != port {
		t.Errorf("Port() = %d, want %d", got, port)
	}
}

func TestPeerPortInUse(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // test cleanup

	opts := testOptions(t)
	opts.PeerPort = l.Addr().(*net.TCPAddr).Port
	if e, err := New(context.Background(), opts); err == nil {
		closeEngine(t, e)
		t.Fatal("New() error = nil, want an error for a port in use")
	} else if !strings.Contains(err.Error(), "start torrent client") {
		t.Errorf("New() error = %v, want a start error", err)
	}

	// The failed start closed the database: a new client can open it.
	opts.PeerPort = 0
	e, err := New(context.Background(), opts)
	if err != nil {
		t.Fatalf("New() after a failed start error = %v", err)
	}
	closeEngine(t, e)
}

func TestPieceCompletionCannotOpen(t *testing.T) {
	opts := testOptions(t)
	// A directory where the database file should be.
	if err := os.MkdirAll(filepath.Join(opts.DataDir, ".torrent.bolt.db"), 0o750); err != nil {
		t.Fatal(err)
	}
	_, err := New(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "open piece completion database in "+opts.DataDir) {
		t.Fatalf("New() error = %v, want a piece completion database error", err)
	}
}

func TestPieceCompletionLocked(t *testing.T) {
	opts := testOptions(t)
	first, err := New(context.Background(), opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer closeEngine(t, first)

	// A second daemon on the same DataDir must not start: bolt allows one
	// writer, and the anacrolix default would silently fall back to memory.
	if second, err := New(context.Background(), opts); err == nil {
		closeEngine(t, second)
		t.Fatal("second New() on the same DataDir error = nil, want an error")
	} else if !strings.Contains(err.Error(), "open piece completion database") {
		t.Errorf("second New() error = %v, want a piece completion database error", err)
	}
}

func TestInvalidOptions(t *testing.T) {
	valid := testOptions(t)
	tests := []struct {
		name    string
		modify  func(*Options)
		wantErr string
	}{
		{"no DataDir", func(o *Options) { o.DataDir = "" }, "DataDir is empty"},
		{"no DownloadDir", func(o *Options) { o.DownloadDir = "" }, "DownloadDir is empty"},
		{"negative port", func(o *Options) { o.PeerPort = -1 }, "PeerPort -1 is out of range"},
		{"port too large", func(o *Options) { o.PeerPort = 65536 }, "PeerPort 65536 is out of range"},
		{"no connections", func(o *Options) { o.MaxConnsPerTorrent = 0 }, "MaxConnsPerTorrent 0 is less than 1"},
		{"host name", func(o *Options) { o.ListenHost = "localhost" }, `ListenHost "localhost" is not an IP address`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := valid
			tt.modify(&opts)
			_, err := New(context.Background(), opts)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("New() error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
	if _, err := os.Stat(valid.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("invalid options touched DataDir: %v", err)
	}
}

func TestCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New(ctx, testOptions(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("New() error = %v, want context.Canceled", err)
	}
}

func TestClientConfig(t *testing.T) {
	opts := testOptions(t)
	opts.PeerPort = 51413
	opts.MaxConnsPerTorrent = 10
	opts.DHT = true
	cfg := clientConfig(opts, nil, slog.New(slog.DiscardHandler))

	if cfg.ListenPort != 51413 {
		t.Errorf("ListenPort = %d, want 51413", cfg.ListenPort)
	}
	if got := cfg.ListenHost("tcp4"); got != "127.0.0.1" {
		t.Errorf("ListenHost = %q, want 127.0.0.1", got)
	}
	if !cfg.DisableIPv6 {
		t.Error("DisableIPv6 = false, want true for an IPv4 ListenHost")
	}
	if !cfg.Seed {
		t.Error("Seed = false, want true")
	}
	if !cfg.NoDefaultPortForwarding {
		t.Error("NoDefaultPortForwarding = false, want true: the port is forwarded by hand")
	}
	if cfg.EstablishedConnsPerTorrent != 10 {
		t.Errorf("EstablishedConnsPerTorrent = %d, want 10", cfg.EstablishedConnsPerTorrent)
	}
	if cfg.HalfOpenConnsPerTorrent > 10 {
		t.Errorf("HalfOpenConnsPerTorrent = %d, want at most MaxConnsPerTorrent", cfg.HalfOpenConnsPerTorrent)
	}
	if cfg.NoDHT {
		t.Error("NoDHT = true, want false when DHT is on")
	}
	if cfg.LocalServiceDiscovery != nil {
		t.Error("LocalServiceDiscovery is on, want off")
	}

	opts.DHT = false
	opts.ListenHost = ""
	cfg = clientConfig(opts, nil, slog.New(slog.DiscardHandler))
	if !cfg.NoDHT {
		t.Error("NoDHT = false, want true when DHT is off")
	}
	if got := cfg.ListenHost("tcp6"); got != "" || cfg.DisableIPv6 {
		t.Errorf("ListenHost = %q, DisableIPv6 = %v; want every interface, IPv6 on", got, cfg.DisableIPv6)
	}
}

func closeEngine(t *testing.T, e *Engine) {
	t.Helper()
	if err := e.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

// TestModuleVersion checks that Info finds the version of anacrolix/torrent
// in the build information, a replaced module and a binary without it
// included.
func TestModuleVersion(t *testing.T) {
	if got := moduleVersion(debug.ReadBuildInfo()); !strings.HasPrefix(got, "v1.") {
		t.Errorf("moduleVersion of the test = %q, want that of go.mod", got)
	}
	dep := &debug.Module{Path: modulePath, Version: "v1.2.3"}
	replaced := &debug.Module{Path: modulePath, Version: "v1.2.3", Replace: &debug.Module{Path: "example.com/fork", Version: "v1.2.4"}}
	local := &debug.Module{Path: modulePath, Version: "v1.2.3", Replace: &debug.Module{Path: "../torrent"}}
	other := &debug.Module{Path: "github.com/anacrolix/dht/v2", Version: "v2.0.0"}
	for _, tt := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"required", &debug.BuildInfo{Deps: []*debug.Module{other, dep}}, "v1.2.3"},
		{"replaced", &debug.BuildInfo{Deps: []*debug.Module{replaced}}, "v1.2.4"},
		{"replaced by a directory", &debug.BuildInfo{Deps: []*debug.Module{local}}, "unknown"},
		{"not there", &debug.BuildInfo{Deps: []*debug.Module{other}}, "unknown"},
		{"no build information", nil, "unknown"},
	} {
		if got := moduleVersion(tt.info, tt.info != nil); got != tt.want {
			t.Errorf("%s: moduleVersion = %q, want %q", tt.name, got, tt.want)
		}
	}
}
