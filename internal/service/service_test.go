package service_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// newService returns a service on the fake engine with a fresh download root
// and room for 20 active downloads, the most there may be, so the queue
// stays out of the way.
func newService(t *testing.T) (*service.Service, *fake.Engine, string) {
	t.Helper()
	return newServiceOpts(t, service.Options{MaxActiveDownloads: 20})
}

// newServiceOpts is newService with the given options; DownloadDir is set to
// a fresh directory.
func newServiceOpts(t testing.TB, opts service.Options) (*service.Service, *fake.Engine, string) {
	t.Helper()
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	svc, root := newServiceWith(t, eng, newStore(t), opts)
	return svc, eng, root
}

// newStore returns a fresh SQLite store in a temporary file, closed when the
// test ends.
func newStore(t testing.TB) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), sqlite.FileName), nil)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// newServiceWith returns a service on eng and st with the given options,
// closed when the test ends; DownloadDir is set to a fresh directory, which
// it returns too.
func newServiceWith(t testing.TB, eng engine.Engine, st store.Store, opts service.Options) (*service.Service, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "downloads")
	mkdir(t, root)
	opts.DownloadDir = root
	svc, err := service.New(t.Context(), eng, st, opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := svc.Close(context.Background()); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return svc, root
}

func mkdir(t testing.TB, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o750); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func magnet(seed string) service.Source {
	return service.Source{Magnet: enginetest.Magnet(enginetest.Hash(seed), seed)}
}

// checkWritable fails the test unless the daemon's user can create a file in
// dir.
func checkWritable(t *testing.T, dir string) {
	t.Helper()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("save directory: %v", err)
	}
	if !fi.IsDir() {
		t.Fatalf("save directory %s is not a directory", dir)
	}
	f, err := os.CreateTemp(dir, "write-check-*")
	if err != nil {
		t.Fatalf("save directory %s is not writable: %v", dir, err)
	}
	_ = f.Close()
	_ = os.Remove(f.Name())
}

func TestAddSaveDir(t *testing.T) {
	svc, eng, root := newService(t)

	// Next to the root, as a volume's other shared folder would be.
	outside := filepath.Join(filepath.Dir(root), "outside")
	mkdir(t, outside)
	mkdir(t, filepath.Join(root, "Media", "Filmek"))
	symlink(t, outside, filepath.Join(root, "out"))
	symlink(t, "../outside", filepath.Join(root, "rel-out"))
	symlink(t, "Media/Filmek", filepath.Join(root, "inside-link"))
	writeFile(t, filepath.Join(root, "file"))

	accepted := []struct {
		dir  string
		want string // the stored relative directory
	}{
		{"", ""},
		{".", ""},
		{"Filmek", "Filmek"},
		{"Sorozatok/X/S01", "Sorozatok/X/S01"},
		{"Filmek/", "Filmek"},
		{"./Zene//Album", "Zene/Album"},
		{"Filmek/../Sorozatok", "Sorozatok"},
		{"Media/Filmek", "Media/Filmek"},
		{"Nevek ékezettel/Á", "Nevek ékezettel/Á"},
	}
	for _, tt := range accepted {
		t.Run("accept "+tt.dir, func(t *testing.T) {
			got, err := svc.Add(t.Context(), magnet("accept "+tt.dir), tt.dir, false)
			if err != nil {
				t.Fatalf("Add(%q) error = %v", tt.dir, err)
			}
			if got.Dir != tt.want {
				t.Errorf("Add(%q) Dir = %q, want %q", tt.dir, got.Dir, tt.want)
			}
			wantPath := filepath.Join(root, filepath.FromSlash(tt.want))
			if got.SavePath != wantPath {
				t.Errorf("Add(%q) SavePath = %q, want %q", tt.dir, got.SavePath, wantPath)
			}
			checkWritable(t, wantPath)
		})
	}

	rejected := []struct {
		dir  string
		want string // in the error message
	}{
		{"../etc", "leads outside"},
		{"/etc", "is absolute"},
		{"Filmek/../../x", "leads outside"},
		{"..", "leads outside"},
		{"../downloads/Filmek", "leads outside"}, // back in, but through the parent
		{"out", "out is a symbolic link"},        // to outside the root
		{"out/sub", "out is a symbolic link"},
		{"rel-out/sub", "rel-out is a symbolic link"},
		{"inside-link", "inside-link is a symbolic link"}, // refused even inside the root
		{"inside-link/new", "inside-link is a symbolic link"},
		{"file", "file is not a directory"},
		{"file/sub", "file is not a directory"},
		{"a\x00b", "NUL byte"},
	}
	torrents, err := eng.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	before := len(torrents)
	for _, tt := range rejected {
		t.Run("reject "+tt.dir, func(t *testing.T) {
			_, err := svc.Add(t.Context(), magnet("reject "+tt.dir), tt.dir, false)
			if !errors.Is(err, service.ErrInvalidPath) {
				t.Fatalf("Add(%q) error = %v, want ErrInvalidPath", tt.dir, err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Add(%q) error = %q, want it to contain %q", tt.dir, err, tt.want)
			}
		})
	}

	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("directory outside the root: entries %v, error %v; want it untouched", entries, err)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(root), "x")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Filmek/../../x was created next to the root (Lstat error = %v)", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "Media", "Filmek", "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a directory was created through a symbolic link (Lstat error = %v)", err)
	}
	torrents, err = eng.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(torrents) != before {
		t.Errorf("the engine has %d torrents, want %d: a rejected one was added", len(torrents), before)
	}
}

func TestAddCreatesMissingDirs(t *testing.T) {
	svc, _, root := newService(t)

	if _, err := svc.Add(t.Context(), magnet("deep"), "Sorozatok/Valami/S01", false); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	for _, dir := range []string{"Sorozatok", "Sorozatok/Valami", "Sorozatok/Valami/S01"} {
		path := filepath.Join(root, filepath.FromSlash(dir))
		checkWritable(t, path)
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm&0o700 != 0o700 {
			t.Errorf("%s has mode %v, want the owner to have rwx", dir, perm)
		}
	}

	// An existing directory is used as it is.
	if _, err := svc.Add(t.Context(), magnet("second"), "Sorozatok/Valami/S01", false); err != nil {
		t.Fatalf("Add() to an existing directory error = %v", err)
	}
}

func TestAddKeepsRelativeDir(t *testing.T) {
	svc, _, root := newService(t)
	ctx := t.Context()

	first, err := svc.Add(ctx, magnet("one"), "Filmek", false)
	if err != nil {
		t.Fatal(err)
	}
	src := service.Source{}
	src.Torrent, _ = enginetest.Torrent("two.iso", 1<<20)
	second, err := svc.Add(ctx, src, "", false)
	if err != nil {
		t.Fatal(err)
	}

	got, err := svc.Get(ctx, first.InfoHash)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.Dir != "Filmek" || got.SavePath != filepath.Join(root, "Filmek") {
		t.Errorf("Get() Dir, SavePath = %q, %q; want %q, %q", got.Dir, got.SavePath, "Filmek", filepath.Join(root, "Filmek"))
	}

	list, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	var dirs []string
	for _, tr := range list {
		dirs = append(dirs, tr.InfoHash.String()+"="+tr.Dir)
	}
	want := []string{first.InfoHash.String() + "=Filmek", second.InfoHash.String() + "="}
	if !slices.Equal(dirs, want) {
		t.Errorf("List() dirs = %q, want %q", dirs, want)
	}

	// Adding the same torrent again fails and keeps its directory.
	if _, err := svc.Add(ctx, magnet("one"), "Máshova", false); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Fatalf("Add() of a duplicate error = %v, want ErrAlreadyExists", err)
	}
	if got, err := svc.Get(ctx, first.InfoHash); err != nil || got.Dir != "Filmek" {
		t.Errorf("Get() after a duplicate Add = %q, %v; want Dir %q", got.Dir, err, "Filmek")
	}
}

func TestEngineErrors(t *testing.T) {
	svc, _, _ := newService(t)
	ctx := t.Context()

	if _, err := svc.Add(ctx, service.Source{Magnet: "magnet:?xt=urn:btih:nope"}, "Filmek", false); !errors.Is(err, engine.ErrInvalidInput) {
		t.Errorf("Add() of a bad magnet error = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.Add(ctx, service.Source{}, "Filmek", false); !errors.Is(err, engine.ErrInvalidInput) {
		t.Errorf("Add() with no source error = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.Get(ctx, enginetest.Hash("missing")); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Get() of a missing torrent error = %v, want ErrNotFound", err)
	}
}

func TestListFolders(t *testing.T) {
	svc, _, root := newService(t)
	ctx := t.Context()

	for _, dir := range []string{
		"Filmek", "Sorozatok/X/S01", "Sorozatok/Y/.hidden", "Sorozatok/Y/@eaDir", "Sorozatok/Y/#recycle",
		"Zene", ".hidden", "@eaDir", "#recycle", "Sorozatok/@eaDir",
	} {
		mkdir(t, filepath.Join(root, filepath.FromSlash(dir)))
	}
	writeFile(t, filepath.Join(root, "notes.txt"))
	writeFile(t, filepath.Join(root, "Zene", "notes.txt"))
	symlink(t, "Filmek", filepath.Join(root, "link"))
	symlink(t, filepath.Dir(root), filepath.Join(root, "out"))
	symlink(t, "../Filmek", filepath.Join(root, "Zene", "link"))

	tests := []struct {
		dir  string
		want []service.Folder
	}{
		{"", []service.Folder{{"Filmek", "Filmek", false}, {"Sorozatok", "Sorozatok", true}, {"Zene", "Zene", false}}},
		{".", []service.Folder{{"Filmek", "Filmek", false}, {"Sorozatok", "Sorozatok", true}, {"Zene", "Zene", false}}},
		{"Sorozatok", []service.Folder{{"X", "Sorozatok/X", true}, {"Y", "Sorozatok/Y", false}}},
		{"Sorozatok/X/", []service.Folder{{"S01", "Sorozatok/X/S01", false}}},
		{"Sorozatok/X/S01", []service.Folder{}},
	}
	for _, tt := range tests {
		got, err := svc.ListFolders(ctx, tt.dir)
		if err != nil {
			t.Errorf("ListFolders(%q) error = %v", tt.dir, err)
			continue
		}
		if got == nil || !slices.Equal(got, tt.want) {
			t.Errorf("ListFolders(%q) = %#v, want %#v", tt.dir, got, tt.want)
		}
	}

	for _, dir := range []string{"..", "/", "../downloads", "Filmek/../..", "link", "out", "notes.txt", "Zene/link"} {
		if _, err := svc.ListFolders(ctx, dir); !errors.Is(err, service.ErrInvalidPath) {
			t.Errorf("ListFolders(%q) error = %v, want ErrInvalidPath", dir, err)
		}
	}
	if _, err := svc.ListFolders(ctx, "Hiányzik"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ListFolders() of a missing directory error = %v, want ErrNotExist", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.ListFolders(cancelled, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ListFolders() with a cancelled context error = %v, want context.Canceled", err)
	}
}

// TestListFoldersUnreadable lists a folder that cannot be read: it is
// reported, with no children.
func TestListFoldersUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	svc, _, root := newService(t)
	mkdir(t, filepath.Join(root, "Zárt", "Belül"))
	locked := filepath.Join(root, "Zárt")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) }) //nolint:gosec // the test's own folder

	got, err := svc.ListFolders(t.Context(), "")
	if err != nil {
		t.Fatalf("ListFolders() error = %v", err)
	}
	if want := []service.Folder{{"Zárt", "Zárt", false}}; !slices.Equal(got, want) {
		t.Errorf("ListFolders() = %#v, want %#v", got, want)
	}
}

// TestListFoldersMany lists a directory whose entries take several reads,
// and looks for children past the first read.
func TestListFoldersMany(t *testing.T) {
	svc, _, root := newService(t)
	var want []string
	for i := range 600 {
		name := fmt.Sprintf("d%03d", i)
		if i%2 == 0 {
			mkdir(t, filepath.Join(root, name))
			want = append(want, name)
		} else {
			writeFile(t, filepath.Join(root, name))
		}
	}
	// The only subfolder of d000 comes after more files than one read takes.
	for i := range 2 * 256 {
		writeFile(t, filepath.Join(root, "d000", fmt.Sprintf("f%03d", i)))
	}
	mkdir(t, filepath.Join(root, "d000", "zzz"))

	got, err := svc.ListFolders(t.Context(), "")
	if err != nil {
		t.Fatalf("ListFolders() error = %v", err)
	}
	names := make([]string, len(got))
	for i, f := range got {
		names[i] = f.Name
		if f.HasChildren != (f.Name == "d000") {
			t.Errorf("ListFolders() reports %s with HasChildren %v", f.Name, f.HasChildren)
		}
	}
	if !slices.Equal(names, want) {
		t.Errorf("ListFolders() = %d names, want the %d folders in order", len(names), len(want))
	}
}

func TestNewMissingRoot(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := service.New(t.Context(), fake.New(), newStore(t), service.Options{DownloadDir: missing, MaxActiveDownloads: 1}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("New() of a missing root error = %v, want ErrNotExist", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("New() created the missing root (Stat error = %v)", err)
	}
}

func TestRelativeRoot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	mkdir(t, "downloads")
	svc, err := service.New(t.Context(), fake.New(), newStore(t), service.Options{DownloadDir: "downloads", MaxActiveDownloads: 1})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = svc.Close(context.Background()) }()

	got, err := svc.Add(t.Context(), magnet("relative"), "Filmek", false)
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if want := filepath.Join(dir, "downloads", "Filmek"); got.SavePath != want {
		t.Errorf("SavePath = %q, want the absolute %q", got.SavePath, want)
	}
}

// TestRemoveRechecksSaveDir replaces a directory of the save path, after the
// torrent was added, with a symbolic link to a directory outside the root:
// Remove with deleteFiles refuses it, the torrent stays, and nothing changes
// where the link points.
func TestRemoveRechecksSaveDir(t *testing.T) {
	for _, dir := range []string{"Filmek", "Sorozatok/X/S01"} {
		t.Run(dir, func(t *testing.T) {
			svc, eng, root := newService(t)
			ctx := t.Context()
			tr, err := svc.Add(ctx, magnet("a"), dir, false)
			if err != nil {
				t.Fatalf("Add() error = %v", err)
			}
			first, _, _ := strings.Cut(dir, "/")
			outside := t.TempDir()
			mkdir(t, filepath.Join(outside, filepath.FromSlash(strings.TrimPrefix(dir, first))))
			kept := filepath.Join(outside, "keep.txt")
			writeFile(t, kept)
			if err := os.RemoveAll(filepath.Join(root, first)); err != nil {
				t.Fatal(err)
			}
			symlink(t, outside, filepath.Join(root, first))

			err = svc.Remove(ctx, tr.InfoHash, true)
			if !errors.Is(err, service.ErrInvalidPath) || !strings.Contains(err.Error(), first+" is a symbolic link") {
				t.Fatalf("Remove(deleteFiles) error = %v, want ErrInvalidPath for %s", err, first)
			}
			if _, err := svc.Get(ctx, tr.InfoHash); err != nil {
				t.Errorf("service Get after the refused Remove: %v, want the torrent", err)
			}
			if _, err := eng.Get(ctx, tr.InfoHash); err != nil {
				t.Errorf("engine Get after the refused Remove: %v, want the torrent", err)
			}
			if got, err := os.ReadFile(kept); err != nil || string(got) != "foreign" {
				t.Errorf("the file outside the root = %q, %v; want it untouched", got, err)
			}

			// Without deleteFiles no file is touched: the torrent can go.
			if err := svc.Remove(ctx, tr.InfoHash, false); err != nil {
				t.Fatalf("Remove() without deleteFiles error = %v", err)
			}
			if _, err := svc.Get(ctx, tr.InfoHash); !errors.Is(err, engine.ErrNotFound) {
				t.Errorf("service Get after Remove: %v, want ErrNotFound", err)
			}
		})
	}
}

// TestRemoveMissingSaveDir deletes the save directory after the torrent was
// added: with nothing left to delete, Remove with deleteFiles succeeds.
func TestRemoveMissingSaveDir(t *testing.T) {
	svc, eng, root := newService(t)
	ctx := t.Context()
	tr, err := svc.Add(ctx, magnet("a"), "Filmek/Teszt", false)
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if err := os.RemoveAll(filepath.Join(root, "Filmek")); err != nil {
		t.Fatal(err)
	}
	if err := svc.Remove(ctx, tr.InfoHash, true); err != nil {
		t.Fatalf("Remove(deleteFiles) error = %v", err)
	}
	if _, err := eng.Get(ctx, tr.InfoHash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("engine Get after Remove: %v, want ErrNotFound", err)
	}
}
