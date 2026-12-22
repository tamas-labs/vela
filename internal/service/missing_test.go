package service_test

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
)

// Lines of the log of the check of missing files.
const (
	logRedownload = `msg="downloading missing files again"`
	logRootGone   = `msg="the download root is missing or cannot be read, probably not mounted; no torrent is downloaded again"`
	logMostGone   = `msg="files are missing from most of the completed torrents, probably a volume that is not mounted; none is downloaded again"`
)

// autoDaemon returns a daemon whose services download missing files again
// if on, and log into the returned buffer.
func autoDaemon(t *testing.T, on bool) (*daemon, *syncBuffer) {
	t.Helper()
	d := newDaemon(t)
	var log syncBuffer
	d.opts.AutoRedownloadMissing = on
	d.opts.Logger = slog.New(slog.NewTextHandler(&log, nil))
	return d, &log
}

// nextMissingCheck lets an hour pass: the check of missing files runs once,
// and returns once it is done. Call it inside synctest.Test.
func nextMissingCheck() {
	time.Sleep(time.Hour)
	synctest.Wait()
}

// wantVerifies checks how many times the engine was asked to check the
// torrent, which Redownload does.
func wantVerifies(t *testing.T, eng *fake.Engine, hash engine.InfoHash, want int) {
	t.Helper()
	if n := eng.Verifies(hash); n != want {
		t.Errorf("engine Verify calls of %s = %d, want %d", hash, n, want)
	}
}

// removeFile deletes the file name under dir.
func removeFile(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

// TestAutoRedownloadAfterRestart restarts the daemon after a file of a
// completed torrent was deleted: on, the file is downloaded again at once;
// off, the torrent stays in StateError, also after an hour.
func TestAutoRedownloadAfterRestart(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("on=%v", on), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, log := autoDaemon(t, on)
				svc, eng := d.start(2)
				hash := addSeeding(t, svc, eng, d.root, "a.bin")
				removeFile(t, d.root, "a.bin")

				svc, eng = d.start(2)
				synctest.Wait()
				tr := get(t, svc, hash)
				if !on {
					if tr.State != engine.StateError || !strings.HasPrefix(tr.Error, engine.ErrFilesMissing.Error()) {
						t.Fatalf("restarted off: State, Error = %s, %q; want %s and %q", tr.State, tr.Error, engine.StateError, engine.ErrFilesMissing)
					}
					nextMissingCheck()
					if tr := get(t, svc, hash); tr.State != engine.StateError {
						t.Errorf("an hour later, off: State = %s, want %s", tr.State, engine.StateError)
					}
					wantVerifies(t, eng, hash, 0)
					if strings.Contains(log.String(), logRedownload) {
						t.Errorf("log %q, want no download again", log.String())
					}
					return
				}
				wantVerifies(t, eng, hash, 1)
				if tr.State != engine.StateDownloading || tr.Error != "" || !tr.CompletedAt.IsZero() {
					t.Errorf("restarted on: State, Error, CompletedAt = %s, %q, %v; want %s, no error, no completion time",
						tr.State, tr.Error, tr.CompletedAt, engine.StateDownloading)
				}
				if row := saved(t, d.db, hash); !row.CompletedAt.IsZero() {
					t.Errorf("saved CompletedAt = %v, want it cleared", row.CompletedAt)
				}
				if want := logRedownload + " hash=" + hash.String() + " name=a.bin missing_files=1"; !strings.Contains(log.String(), want) {
					t.Errorf("log %q, want %s", log.String(), want)
				}
			})
		})
	}
}

// TestAutoRedownloadHourly deletes a file of a seeding torrent: the next
// hourly check downloads it again, and leaves the complete torrent alone.
func TestAutoRedownloadHourly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := autoDaemon(t, true)
		svc, eng := d.start(2)
		started := time.Now()
		gone := addSeeding(t, svc, eng, d.root, "gone.bin")
		kept := addSeeding(t, svc, eng, d.root, "kept.bin")
		removeFile(t, d.root, "gone.bin")

		time.Sleep(time.Until(started.Add(time.Hour - time.Second)))
		synctest.Wait()
		wantVerifies(t, eng, gone, 0)

		time.Sleep(time.Second)
		synctest.Wait()
		wantVerifies(t, eng, gone, 1)
		wantVerifies(t, eng, kept, 0)
		wantStates(t, svc, map[engine.InfoHash]engine.State{kept: engine.StateSeeding})

		// The engine's check finds the data missing; downloading again, the
		// torrent is not checked.
		if err := eng.Update(gone, func(st *engine.Status) {
			st.BytesCompleted, st.Progress, st.State = 0, 0, engine.StateDownloading
		}); err != nil {
			t.Fatal(err)
		}
		nextMissingCheck()
		wantVerifies(t, eng, gone, 1)
	})
}

// TestAutoRedownloadTurnedOn turns the setting on: the files are checked at
// once, and only then.
func TestAutoRedownloadTurnedOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := autoDaemon(t, false)
		svc, eng := d.start(2)
		hash := addSeeding(t, svc, eng, d.root, "a.bin")
		removeFile(t, d.root, "a.bin")
		nextMissingCheck()
		wantVerifies(t, eng, hash, 0)

		on := true
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AutoRedownloadMissing: &on}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		wantVerifies(t, eng, hash, 1)

		// Another change of the settings starts no check.
		finish(t, eng, hash)
		writeData(t, d.root, "a.bin", seedSize)
		nextPoll()
		removeFile(t, d.root, "a.bin")
		limit := 3
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{MaxActiveDownloads: &limit, AutoRedownloadMissing: &on}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		wantVerifies(t, eng, hash, 1)

		off := false
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AutoRedownloadMissing: &off}); err != nil {
			t.Fatal(err)
		}
		nextMissingCheck()
		wantVerifies(t, eng, hash, 1)
	})
}

// TestAutoRedownloadRootMissing takes the download root away, as an
// unmounted volume does: no torrent is downloaded again, a warning is
// logged, and once the root is back the next check decides anew.
func TestAutoRedownloadRootMissing(t *testing.T) {
	for _, tt := range []struct {
		name          string
		gone, restore func(t *testing.T, root string)
	}{
		{
			name: "gone",
			gone: func(t *testing.T, root string) {
				if err := os.Rename(root, root+".away"); err != nil {
					t.Fatal(err)
				}
			},
			restore: func(t *testing.T, root string) {
				if err := os.Rename(root+".away", root); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unreadable",
			gone: func(t *testing.T, root string) {
				if os.Geteuid() == 0 {
					t.Skip("root reads any directory")
				}
				if err := os.Chmod(root, 0o300); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
			},
			restore: func(t *testing.T, root string) {
				if err := os.Chmod(root, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, log := autoDaemon(t, true)
				svc, eng := d.start(2)
				hash := addSeeding(t, svc, eng, d.root, "a.bin")

				tt.gone(t, d.root)
				nextMissingCheck()
				wantVerifies(t, eng, hash, 0)
				wantStates(t, svc, map[engine.InfoHash]engine.State{hash: engine.StateSeeding})
				if !strings.Contains(log.String(), logRootGone) {
					t.Errorf("log %q, want %s", log.String(), logRootGone)
				}

				tt.restore(t, d.root)
				removeFile(t, d.root, "a.bin")
				nextMissingCheck()
				wantVerifies(t, eng, hash, 1)
			})
		})
	}
}

// TestAutoRedownloadMostMissing deletes the files of several torrents:
// from more than half of at least 3, nothing is downloaded again and a
// warning is logged; otherwise every torrent with missing files is.
func TestAutoRedownloadMostMissing(t *testing.T) {
	for _, tt := range []struct {
		torrents, missing int
		redownload        bool
	}{
		{1, 1, true},
		{2, 2, true},
		{3, 1, true},
		{3, 2, false},
		{3, 3, false},
		{4, 2, true},
		{5, 3, false},
	} {
		t.Run(fmt.Sprintf("%d of %d", tt.missing, tt.torrents), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, log := autoDaemon(t, true)
				svc, eng := d.start(2)
				hashes := make([]engine.InfoHash, tt.torrents)
				for i := range hashes {
					hashes[i] = addSeeding(t, svc, eng, d.root, fmt.Sprintf("t%d.bin", i))
				}
				for i := range tt.missing {
					removeFile(t, d.root, fmt.Sprintf("t%d.bin", i))
				}
				// A downloading torrent is not counted.
				add(t, svc, "downloading")

				nextMissingCheck()
				for i, hash := range hashes {
					want := 0
					if tt.redownload && i < tt.missing {
						want = 1
					}
					wantVerifies(t, eng, hash, want)
				}
				if got := strings.Contains(log.String(), logMostGone); got == tt.redownload {
					t.Errorf("log %q: warning %v, want %v", log.String(), got, !tt.redownload)
				}
				if !tt.redownload {
					wantStates(t, svc, map[engine.InfoHash]engine.State{hashes[0]: engine.StateSeeding})
				}

				// The next check decides anew.
				for i := range tt.missing {
					writeData(t, d.root, fmt.Sprintf("t%d.bin", i), seedSize)
				}
				nextMissingCheck()
				for i, hash := range hashes {
					want := 0
					if tt.redownload && i < tt.missing {
						want = 1
					}
					wantVerifies(t, eng, hash, want)
				}
			})
		})
	}
}

// TestAutoRedownloadWhatIsMissing checks which file counts as missing: one
// deleted, shorter than its size or not a regular file; not a longer one.
func TestAutoRedownloadWhatIsMissing(t *testing.T) {
	for _, tt := range []struct {
		name    string
		change  func(t *testing.T, path string)
		missing bool
	}{
		{"intact", func(*testing.T, string) {}, false},
		{"deleted", func(t *testing.T, path string) { removeFile(t, filepath.Dir(path), filepath.Base(path)) }, true},
		{"shorter", func(t *testing.T, path string) {
			if err := os.Truncate(path, seedSize-1); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"longer", func(t *testing.T, path string) {
			if err := os.Truncate(path, seedSize+1); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a directory", func(t *testing.T, path string) {
			removeFile(t, filepath.Dir(path), filepath.Base(path))
			mkdir(t, path)
		}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _ := autoDaemon(t, true)
				svc, eng := d.start(2)
				hash := addSeeding(t, svc, eng, d.root, "a.bin")
				tt.change(t, filepath.Join(d.root, "a.bin"))
				nextMissingCheck()
				want := 0
				if tt.missing {
					want = 1
				}
				wantVerifies(t, eng, hash, want)
			})
		})
	}
}

// TestAutoRedownloadSelectedFiles checks only the selected files of a
// torrent saved in a directory: a skipped one may be missing.
func TestAutoRedownloadSelectedFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := autoDaemon(t, true)
		svc, eng := d.start(2)
		data, hash := enginetest.MultiFileTorrent("album",
			enginetest.TorrentFile{Path: "a.bin", Size: 100},
			enginetest.TorrentFile{Path: "b.bin", Size: 200},
			enginetest.TorrentFile{Path: "empty.bin", Size: 0},
		)
		if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "Music", false); err != nil {
			t.Fatal(err)
		}
		selectFiles(t, svc, hash, 0, 2)
		dir := filepath.Join(d.root, "Music", "album")
		mkdir(t, dir)
		writeData(t, dir, "a.bin", 100)
		if err := eng.Update(hash, func(st *engine.Status) {
			st.BytesCompleted, st.Progress, st.State = st.Size, 1, engine.StateSeeding
		}); err != nil {
			t.Fatal(err)
		}
		nextPoll()

		// b.bin is skipped and the empty file need not be there.
		nextMissingCheck()
		wantVerifies(t, eng, hash, 0)

		removeFile(t, dir, "a.bin")
		nextMissingCheck()
		wantVerifies(t, eng, hash, 1)
	})
}

// TestAutoRedownloadKeepsPause downloads a paused torrent again: the check
// runs, the pause stays.
func TestAutoRedownloadKeepsPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := autoDaemon(t, true)
		svc, eng := d.start(2)
		hash := addSeeding(t, svc, eng, d.root, "a.bin")
		if err := svc.Pause(t.Context(), hash); err != nil {
			t.Fatal(err)
		}
		removeFile(t, d.root, "a.bin")
		nextMissingCheck()
		wantVerifies(t, eng, hash, 1)
		if tr := get(t, svc, hash); tr.State != engine.StatePaused || !tr.Paused {
			t.Errorf("State, Paused = %s, %v; want %s, true", tr.State, tr.Paused, engine.StatePaused)
		}
	})
}

// TestAutoRedownloadSaved turns the setting on through UpdateSettings: it is
// saved, so after a restart it overrides the option and the files are
// checked at startup.
func TestAutoRedownloadSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := autoDaemon(t, false)
		svc, eng := d.start(2)
		hash := addSeeding(t, svc, eng, d.root, "a.bin")
		on := true
		got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AutoRedownloadMissing: &on})
		if err != nil || !got.AutoRedownloadMissing {
			t.Fatalf("UpdateSettings() = %+v, %v; want AutoRedownloadMissing on", got, err)
		}
		synctest.Wait()

		removeFile(t, d.root, "a.bin")
		svc, eng = d.start(2)
		synctest.Wait()
		if st, err := svc.Settings(t.Context()); err != nil || !st.AutoRedownloadMissing {
			t.Errorf("Settings() after a restart = %+v, %v; want AutoRedownloadMissing on", st, err)
		}
		wantVerifies(t, eng, hash, 1)
	})
}

// TestAutoRedownloadFilesMissingError checks a torrent the engine stopped
// with ErrFilesMissing, also one that never completed, as qBittorrent's
// missingFiles state can.
func TestAutoRedownloadFilesMissingError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := autoDaemon(t, true)
		svc, eng := d.start(2)
		hash := addTorrent(t, svc, "a.bin")
		if err := eng.Update(hash, func(st *engine.Status) {
			st.State, st.Error = engine.StateError, engine.ErrFilesMissing.Error()+": a.bin"
		}); err != nil {
			t.Fatal(err)
		}
		nextPoll()
		if tr := get(t, svc, hash); !tr.CompletedAt.IsZero() {
			t.Fatalf("CompletedAt = %v, want none", tr.CompletedAt)
		}
		nextMissingCheck()
		wantVerifies(t, eng, hash, 1)
		if tr := get(t, svc, hash); tr.State == engine.StateError {
			t.Errorf("State = %s, Error = %q; want the error cleared", tr.State, tr.Error)
		}
	})
}

// TestAutoRedownloadSkipsDownloading leaves alone a completed torrent that
// the engine downloads again on its own, after it found its data damaged:
// it gets its files anyway.
func TestAutoRedownloadSkipsDownloading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := autoDaemon(t, true)
		svc, eng := d.start(2)
		hash := addSeeding(t, svc, eng, d.root, "a.bin")
		removeFile(t, d.root, "a.bin")
		if err := eng.Update(hash, func(st *engine.Status) {
			st.BytesCompleted, st.Progress, st.State = 0, 0, engine.StateDownloading
		}); err != nil {
			t.Fatal(err)
		}
		nextMissingCheck()
		if tr := get(t, svc, hash); tr.CompletedAt.IsZero() {
			t.Fatal("CompletedAt cleared, want it kept")
		}
		wantVerifies(t, eng, hash, 0)
	})
}
