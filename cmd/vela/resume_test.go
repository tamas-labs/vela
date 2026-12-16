package main

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// The torrent of the resume test: 16 MiB in 64 pieces.
const (
	resumeSize     = 16 << 20
	resumePieceLen = 256 << 10
	resumeName     = "data.bin"
)

// webseed serves the torrent's data over HTTP (BEP 19), the only source of
// the daemon in the test, so no peer and no tracker is needed. It counts the
// bytes it sends; while throttled it sends about 3 MiB/s, so a signal finds
// the download half done.
type webseed struct {
	data     []byte
	served   atomic.Int64
	throttle atomic.Bool
}

func (w *webseed) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/"+resumeName {
		http.NotFound(rw, r)
		return
	}
	http.ServeContent(&countingWriter{ResponseWriter: rw, seed: w}, r, resumeName, time.Time{}, bytes.NewReader(w.data))
}

// countingWriter counts what goes out and slows it down while throttled.
type countingWriter struct {
	http.ResponseWriter
	seed *webseed
}

func (c *countingWriter) Write(p []byte) (int, error) {
	const chunk = 16 << 10
	written := 0
	for len(p) > 0 {
		n := min(len(p), chunk)
		m, err := c.ResponseWriter.Write(p[:n])
		written += m
		c.seed.served.Add(int64(m))
		if err != nil {
			return written, err
		}
		p = p[n:]
		if c.seed.throttle.Load() {
			time.Sleep(5 * time.Millisecond)
		}
	}
	return written, nil
}

// resumeTorrent returns the data and the .torrent file of the test torrent,
// with the webseed at url.
func resumeTorrent(t *testing.T, url string) (data, torrentFile []byte, info *metainfo.Info) {
	t.Helper()
	data = make([]byte, resumeSize)
	_, _ = rand.NewChaCha8([32]byte{'v', 'e', 'l', 'a'}).Read(data)
	info = &metainfo.Info{Name: resumeName, PieceLength: resumePieceLen, Length: resumeSize}
	err := info.GeneratePieces(func(metainfo.FileInfo) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes, UrlList: []string{url + "/"}}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return data, buf.Bytes(), info
}

// saveTorrent puts the torrent in the daemon's database, as if it had been
// added before, so the daemon restores it at start.
func saveTorrent(t *testing.T, dataDir string, torrentFile []byte) engine.InfoHash {
	t.Helper()
	mi, err := metainfo.Load(bytes.NewReader(torrentFile))
	if err != nil {
		t.Fatal(err)
	}
	hash := engine.InfoHash(mi.HashInfoBytes())
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(t.Context(), filepath.Join(dataDir, sqlite.FileName), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck // nothing was written after the insert
	if _, err := db.CreateTorrent(t.Context(), store.Torrent{
		InfoHash: hash,
		Name:     resumeName,
		MetaInfo: torrentFile,
		AddedAt:  time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return hash
}

// savedTorrent reads the torrent back from the database of a stopped daemon.
func savedTorrent(t *testing.T, dataDir string, hash engine.InfoHash) store.Torrent {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(dataDir, sqlite.FileName), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck // read only
	saved, err := db.GetTorrent(t.Context(), hash)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// completedPieces counts the pieces the piece completion database of a
// stopped daemon records as complete.
func completedPieces(t *testing.T, dataDir string, hash engine.InfoHash, info *metainfo.Info) int {
	t.Helper()
	pc, err := storage.NewBoltPieceCompletion(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close() //nolint:errcheck // read only
	n := 0
	for i := range info.NumPieces() {
		c, err := pc.Get(metainfo.PieceKey{InfoHash: metainfo.Hash(hash), Index: i})
		if err != nil {
			t.Fatal(err)
		}
		if c.Ok && c.Complete {
			n++
		}
	}
	return n
}

// daemonLog collects the output of a child daemon, so the pipe never fills
// up, and reports when the output has ended.
type daemonLog struct {
	buf  syncBuffer
	done chan struct{}
}

func collectLog(out io.Reader) *daemonLog {
	l := &daemonLog{done: make(chan struct{})}
	go func() {
		defer close(l.done)
		_, _ = io.Copy(&l.buf, out)
	}()
	return l
}

// waitFor polls cond until it holds or the timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, log *daemonLog, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v; daemon log:\n%s", what, timeout, log.buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitDaemonExit waits for the child to exit and returns its exit code.
func waitDaemonExit(t *testing.T, cmd *exec.Cmd, log *daemonLog) int {
	t.Helper()
	select {
	case <-log.done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the daemon did not exit within 30s; log:\n%s", log.buf.String())
	}
	var exitErr *exec.ExitError
	if err := cmd.Wait(); err != nil && !errors.As(err, &exitErr) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode()
}

// TestResumeAfterStop stops the daemon in the middle of a download, with a
// SIGTERM and with a SIGKILL (a crash), starts it again and checks that the
// download goes on from where it was and completes with the right data.
func TestResumeAfterStop(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			// The server starts after seed.data is set: its goroutines read it.
			seed := &webseed{}
			srv := httptest.NewUnstartedServer(seed)
			t.Cleanup(srv.Close)
			data, torrentFile, info := resumeTorrent(t, "http://"+srv.Listener.Addr().String())
			seed.data = data
			srv.Start()

			vars := testEnv(t, nil)
			dataDir, downloadDir := vars["VELA_DATA_DIR"], vars["VELA_DOWNLOAD_DIR"]
			hash := saveTorrent(t, dataDir, torrentFile)
			final := filepath.Join(downloadDir, resumeName)

			// First run: stopped at half of the data.
			seed.throttle.Store(true)
			cmd, out := startDaemon(t, vars)
			log := collectLog(out)
			waitFor(t, 60*time.Second, "half of the data sent", log, func() bool {
				return seed.served.Load() >= resumeSize/2
			})
			sent := time.Now()
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			code := waitDaemonExit(t, cmd, log)
			elapsed := time.Since(sent)
			served1 := seed.served.Load()

			if sig == syscall.SIGTERM {
				if code != 0 {
					t.Fatalf("exit code after SIGTERM = %d, want 0; log:\n%s", code, log.buf.String())
				}
				if elapsed > 15*time.Second {
					t.Errorf("the shutdown took %v, want at most 15s", elapsed)
				}
				if !strings.Contains(log.buf.String(), "msg=stopped duration=") {
					t.Errorf("no stopped line with the duration; log:\n%s", log.buf.String())
				}
				t.Logf("stopped %v after SIGTERM", elapsed)
			}
			if _, err := os.Stat(final); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s after the first run: Stat error = %v; want only the part file, the download unfinished", final, err)
			}
			done := completedPieces(t, dataDir, hash, info)
			t.Logf("first run: %d of %d bytes sent, %d of %d pieces recorded complete", served1, resumeSize, done, info.NumPieces())
			if done == info.NumPieces() {
				t.Fatal("the download completed in the first run; the test needs it unfinished")
			}
			if sig == syscall.SIGTERM && done == 0 {
				t.Error("no piece recorded complete after a clean stop at half of the data")
			}

			// Second run: the rest, at full speed.
			seed.throttle.Store(false)
			seed.served.Store(0)
			cmd, out = startDaemon(t, vars)
			log = collectLog(out)
			waitFor(t, 60*time.Second, "download completed", log, func() bool {
				return strings.Contains(log.buf.String(), `msg="download completed"`)
			})
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if code := waitDaemonExit(t, cmd, log); code != 0 {
				t.Fatalf("exit code of the second run = %d, want 0; log:\n%s", code, log.buf.String())
			}

			served2 := seed.served.Load()
			missing := int64(info.NumPieces()-done) * resumePieceLen
			t.Logf("second run: %d bytes sent for %d missing", served2, missing)
			// Only the missing pieces are fetched again, give or take the
			// requests in flight.
			if slack := int64(2 * resumePieceLen); served2 > missing+slack {
				t.Errorf("second run sent %d bytes, want at most the %d missing plus %d", served2, missing, slack)
			}
			got, err := os.ReadFile(final)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, data) {
				t.Error("the downloaded file differs from the data")
			}
			if saved := savedTorrent(t, dataDir, hash); saved.CompletedAt.IsZero() {
				t.Error("the completion time is not saved")
			}
		})
	}
}
