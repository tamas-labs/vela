package logfile

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// line returns the nth line of a test log, 10 bytes long.
func line(n int) string { return fmt.Sprintf("line %04d\n", n) }

func write(t *testing.T, l *File, p string) {
	t.Helper()
	if n, err := l.Write([]byte(p)); err != nil || n != len(p) {
		t.Fatalf("Write(%q) = %d, %v", p, n, err)
	}
}

// read returns the content of a file, decompressed if it ends with .gz.
func read(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // read only
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		if r, err = gzip.NewReader(f); err != nil {
			t.Fatal(err)
		}
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// names returns the names of the files in dir, sorted.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// openTest opens a log of 50 bytes, five lines, with three backups.
func openTest(t *testing.T, path string) (*File, *bytes.Buffer) {
	t.Helper()
	var fallback bytes.Buffer
	l, err := open(path, &fallback, 50, 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, &fallback
}

// wait waits for the compression running, if any.
func wait(l *File) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.compressor.Wait()
}

func TestRotate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vela.log")
	l, fallback := openTest(t, path)
	for n := range 33 { // 6 full files and 3 lines
		write(t, l, line(n))
	}
	wait(l)

	want := []string{"vela.log", "vela.log.1.gz", "vela.log.2.gz", "vela.log.3.gz"}
	if got := names(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	// Together, from the oldest, they hold the last lines without a gap.
	var got, lines string
	for _, name := range []string{"vela.log.3.gz", "vela.log.2.gz", "vela.log.1.gz", "vela.log"} {
		got += read(t, filepath.Join(dir, name))
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != fileMode {
			t.Errorf("mode of %s = %v, want %v", name, fi.Mode(), fileMode)
		}
	}
	for n := 15; n < 33; n++ {
		lines += line(n)
	}
	if got != lines {
		t.Errorf("the files hold\n%s\nwant\n%s", got, lines)
	}
	if fallback.Len() != 0 {
		t.Errorf("fallback = %q, want nothing", fallback)
	}
}

func TestReopenAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vela.log")
	l, _ := openTest(t, path)
	write(t, l, line(0))
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l, _ = openTest(t, path)
	for n := 1; n < 6; n++ { // the size found at Open counts: line 5 rotates
		write(t, l, line(n))
	}
	wait(l)
	if got, want := read(t, path), line(5); got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
	if got := read(t, path+".1.gz"); !strings.HasPrefix(got, line(0)+line(1)) {
		t.Errorf("older file = %q, want it to start with the line before the reopening", got)
	}
}

// A line longer than the limit gets a file of its own, whole.
func TestLongLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vela.log")
	l, _ := openTest(t, path)
	long := strings.Repeat("x", 80) + "\n"
	write(t, l, long)
	write(t, l, line(1))
	wait(l)
	if got := read(t, path+".1.gz"); got != long {
		t.Errorf("older file = %q, want the long line", got)
	}
}

// A compression interrupted by a crash leaves <path>.1 and perhaps a part of
// the compressed file: the next Open does it again.
func TestOpenFinishesCompression(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vela.log")
	for name, content := range map[string]string{"vela.log.1": line(1), "vela.log.1.gz.tmp": "half"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, _ := openTest(t, path)
	wait(l)
	if got, want := names(t, dir), []string{"vela.log", "vela.log.1.gz"}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	if got := read(t, path+".1.gz"); got != line(1) {
		t.Errorf("older file = %q, want %q", got, line(1))
	}
}

func TestCompressStopped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vela.log.1")
	if err := os.WriteFile(path, []byte(line(1)), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	close(stop)
	if err := compress(path, stop); !errors.Is(err, errStopped) {
		t.Fatalf("compress() = %v, want errStopped", err)
	}
	if got, want := names(t, dir), []string{"vela.log.1"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v: the original stays, the part goes", got, want)
	}
}

// If the rotation fails, the log goes on in the same file, and the error is
// on the fallback once, not at every line.
func TestRotationFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vela.log")
	l, fallback := openTest(t, path)
	// A directory that is not empty in the place of the oldest file.
	if err := os.MkdirAll(filepath.Join(dir, "vela.log.3", "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	for n := range 6 {
		write(t, l, line(n))
	}
	if got := read(t, path); strings.Count(got, "\n") != 6 {
		t.Errorf("log = %q, want all 6 lines", got)
	}
	if got := fallback.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "log file: rotate:") {
		t.Errorf("fallback = %q, want one rotation error", got)
	}

	// It is tried again later, and works once the cause is gone.
	if err := os.RemoveAll(filepath.Join(dir, "vela.log.3")); err != nil {
		t.Fatal(err)
	}
	write(t, l, line(6))
	write(t, l, line(7))
	wait(l)
	if got := names(t, dir); !slices.Contains(got, "vela.log.1.gz") {
		t.Errorf("files = %v, want a rotated file after the second try", got)
	}
}

// A log deleted by hand is started again at the next rotation.
func TestDeletedLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vela.log")
	l, fallback := openTest(t, path)
	write(t, l, line(0))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for n := 1; n < 6; n++ {
		write(t, l, line(n))
	}
	wait(l)
	if got := read(t, path); got != line(5) || fallback.Len() != 0 {
		t.Errorf("log = %q, fallback = %q; want the last line and nothing", got, fallback)
	}
}

// What cannot be written to the file goes to the fallback.
func TestWriteFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vela.log")
	l, fallback := openTest(t, path)
	write(t, l, line(0))
	// A file open for reading only fails every write, like a full disk.
	readOnly, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	writable := l.f
	l.f = readOnly
	write(t, l, line(1))
	l.f = writable
	if err := readOnly.Close(); err != nil {
		t.Fatal(err)
	}
	write(t, l, line(2))
	if got, want := read(t, path), line(0)+line(2); got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
	if got := fallback.String(); got != line(1) {
		t.Errorf("fallback = %q, want %q", got, line(1))
	}
}

func TestWriteAfterClose(t *testing.T) {
	l, fallback := openTest(t, filepath.Join(t.TempDir(), "vela.log"))
	for range 2 {
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	}
	write(t, l, line(1))
	if got := fallback.String(); got != line(1) {
		t.Errorf("fallback = %q, want %q", got, line(1))
	}
}

func TestOpenErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(filepath.Join(dir, "missing", "vela.log"), io.Discard); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open in a missing directory = %v, want ErrNotExist", err)
	}
	if _, err := Open(dir, io.Discard); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("Open of a directory = %v, want an error", err)
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	if _, err := Open(pipe, io.Discard); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("Open of a named pipe = %v, want an error", err)
	}
}

// Lines written at the same time stay whole, also over rotations.
func TestConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	var fallback bytes.Buffer
	l, err := open(filepath.Join(dir, "vela.log"), &fallback, 1000, 50)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for n := range 100 {
				_, _ = l.Write([]byte(line(w*100 + n)))
			}
		})
	}
	wg.Wait()
	wait(l)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, name := range names(t, dir) {
		for s := range strings.Lines(read(t, filepath.Join(dir, name))) {
			seen[s] = true
		}
	}
	for n := range 800 {
		if !seen[line(n)] {
			t.Fatalf("%q is missing", line(n))
		}
	}
	if len(seen) != 800 || fallback.Len() != 0 {
		t.Errorf("%d different lines, fallback %q; want 800 and nothing", len(seen), &fallback)
	}
}
