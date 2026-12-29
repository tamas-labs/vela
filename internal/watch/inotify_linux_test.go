//go:build linux

package watch

import (
	"encoding/binary"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
)

// TestInotify checks the watching with the real inotify: a folder created
// deep at once, a file written, a folder and a file moved in, and a folder
// moved out, which is no longer watched.
func TestInotify(t *testing.T) {
	outside := t.TempDir()
	e := newEnv(t, setup{watch: on(), inotify: true, before: func(e *env) {
		if err := os.MkdirAll(e.abs("Old"), 0o750); err != nil {
			t.Fatal(err)
		}
	}})
	e.scans(1)
	want := map[engine.InfoHash]string{}

	// A folder created deep at once, with a file in it. The file is moved in,
	// as the scan of the new folder could find one half written.
	y, yh := enginetest.Torrent("y.mkv", 1000)
	if err := os.WriteFile(filepath.Join(outside, "y.torrent"), y, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.abs("Filmek/Sub/Deep"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(outside, "y.torrent"), e.abs("Filmek/Sub/Deep/y.torrent")); err != nil {
		t.Fatal(err)
	}
	want[yh] = "Filmek/Sub/Deep"
	e.events(1)

	// A file written in a watched folder, whose scan is over: only the end of
	// the writing tells of it.
	x, xh := enginetest.Torrent("x.mkv", 1000)
	e.write("Filmek/x.torrent", x)
	want[xh] = "Filmek"
	e.events(2)

	// A folder with a file in it, and a file, moved in.
	a, ah := enginetest.Torrent("a.mkv", 1000)
	if err := os.MkdirAll(filepath.Join(outside, "Incoming"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "Incoming", "a.torrent"), a, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(outside, "Incoming"), e.abs("Incoming")); err != nil {
		t.Fatal(err)
	}
	want[ah] = "Incoming"
	b, bh := enginetest.Torrent("b.mkv", 1000)
	if err := os.WriteFile(filepath.Join(outside, "b.torrent"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(outside, "b.torrent"), e.abs("Filmek/b.torrent")); err != nil {
		t.Fatal(err)
	}
	want[bh] = "Filmek"
	wantResults(t, e.events(4), ResultAdded, ResultAdded, ResultAdded, ResultAdded)
	if got := e.dirs(); !maps.Equal(got, want) {
		t.Errorf("dirs = %v, want %v", got, want)
	}

	// A folder moved out: a file written in it is not seen.
	if err := os.Rename(e.abs("Old"), filepath.Join(outside, "Old")); err != nil {
		t.Fatal(err)
	}
	c, _ := enginetest.Torrent("c.mkv", 1000)
	if err := os.WriteFile(filepath.Join(outside, "Old", "c.torrent"), c, 0o600); err != nil {
		t.Fatal(err)
	}
	e.quiet(4)
}

// TestInotifyClose checks that closing the notifier ends its reading; the
// goleak check of TestMain finds a reading left running.
func TestInotifyClose(t *testing.T) {
	n, err := newInotify()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := n.add(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := n.add(filepath.Join(dir, "missing")); err == nil {
		t.Error("add() of a missing folder: error = nil")
	}
	if err := n.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}
	if _, ok := <-n.events(); ok {
		t.Error("an event after close")
	}
	if err := n.err(); err != nil {
		t.Errorf("err() after close = %v, want nil", err)
	}
	if err := n.close(); err != nil {
		t.Errorf("close() again error = %v", err)
	}
}

// rawEvent returns an inotify event as the kernel writes it, the name
// padded with NULs.
func rawEvent(wd int32, mask uint32, name string) []byte {
	padded := 0
	if name != "" {
		padded = (len(name)/16 + 1) * 16
	}
	b := make([]byte, unix.SizeofInotifyEvent+padded)
	binary.NativeEndian.PutUint32(b[0:4], uint32(wd)) //nolint:gosec // a test descriptor
	binary.NativeEndian.PutUint32(b[4:8], mask)
	binary.NativeEndian.PutUint32(b[12:16], uint32(padded)) //nolint:gosec // small
	copy(b[unix.SizeofInotifyEvent:], name)
	return b
}

func TestParseEvents(t *testing.T) {
	var buf []byte
	for _, ev := range [][]byte{
		rawEvent(1, unix.IN_CLOSE_WRITE, "x.torrent"),
		rawEvent(1, unix.IN_CREATE, "y.torrent"), // a file created: its close comes later
		rawEvent(2, unix.IN_CREATE|unix.IN_ISDIR, "Sub"),
		rawEvent(2, unix.IN_MOVED_TO|unix.IN_ISDIR, "Moved"),
		rawEvent(2, unix.IN_MOVED_TO, "z.torrent"),
		rawEvent(2, unix.IN_MOVED_FROM|unix.IN_ISDIR, "Away"),
		rawEvent(2, unix.IN_MOVED_FROM, "file"), // a file moved out: nothing to do
		rawEvent(3, unix.IN_IGNORED, ""),
		rawEvent(-1, unix.IN_Q_OVERFLOW, ""),
	} {
		buf = append(buf, ev...)
	}
	// A truncated event at the end is dropped.
	buf = append(buf, rawEvent(4, unix.IN_CLOSE_WRITE, "cut.torrent")[:20]...)
	want := []notifyEvent{
		{1, fileWritten, "x.torrent"},
		{2, dirCreated, "Sub"},
		{2, dirCreated, "Moved"},
		{2, fileWritten, "z.torrent"},
		{2, dirMovedAway, "Away"},
		{3, watchGone, ""},
		{-1, overflow, ""},
	}
	got := parseEvents(buf)
	if len(got) != len(want) {
		t.Fatalf("parseEvents() = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestWatchLimitLinux(t *testing.T) {
	got := watchLimit()
	data, err := os.ReadFile(maxWatchesFile)
	if err != nil {
		if !strings.HasPrefix(got, "unknown") {
			t.Errorf("watchLimit() = %q without %s, want unknown", got, maxWatchesFile)
		}
		return
	}
	if want := strings.TrimSpace(string(data)); got != want {
		t.Errorf("watchLimit() = %q, want %q", got, want)
	}
}
