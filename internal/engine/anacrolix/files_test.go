package anacrolix

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/metainfo"

	"github.com/tamas-labs/vela/internal/engine"
)

func TestMissingFiles(t *testing.T) {
	info := &metainfo.Info{
		Name:        "Album",
		PieceLength: 16 << 10,
		Files: []metainfo.FileInfo{
			{Path: []string{"a.bin"}, Length: 300},
			// The storage does not write a padding file.
			{Path: []string{".pad", "100"}, Length: 100, Attr: "p"},
			{Path: []string{"sub", "b.bin"}, Length: 700},
			{Path: []string{"empty"}, Length: 0},
		},
	}
	for _, tt := range []struct {
		name    string
		files   map[string]int // path under the save path: size; -1 is a directory
		skip    []bool         // the skipped files, by their index in Files
		missing string         // what the error names; "" for no error
	}{
		{name: "all there", files: map[string]int{"Album/a.bin": 300, "Album/sub/b.bin": 700}},
		{name: "larger", files: map[string]int{"Album/a.bin": 301, "Album/sub/b.bin": 700}},
		{name: "part file", files: map[string]int{"Album/a.bin.part": 300, "Album/sub/b.bin": 700}},
		{name: "gone", files: map[string]int{"Album/a.bin": 300}, missing: "Album/sub/b.bin"},
		{name: "short", files: map[string]int{"Album/a.bin": 300, "Album/sub/b.bin": 699}, missing: "Album/sub/b.bin has 699 of its 700 bytes"},
		{name: "short part file", files: map[string]int{"Album/a.bin.part": 1, "Album/sub/b.bin": 700}, missing: "Album/a.bin has 1 of its 300 bytes"},
		{name: "directory", files: map[string]int{"Album/a.bin": -1, "Album/sub/b.bin": 700}, missing: "Album/a.bin is not a regular file"},
		{name: "nothing", missing: "Album/a.bin"},
		{name: "skipped gone", files: map[string]int{"Album/a.bin": 300}, skip: []bool{false, true, false}},
		{name: "skipped short", files: map[string]int{"Album/a.bin": 300, "Album/sub/b.bin": 1}, skip: []bool{false, true, false}},
		{name: "selected gone", files: map[string]int{"Album/sub/b.bin": 700}, skip: []bool{false, true, false}, missing: "Album/a.bin"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for rel, size := range tt.files {
				path := filepath.Join(dir, filepath.FromSlash(rel))
				if size < 0 {
					if err := os.MkdirAll(path, 0o750); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := missingFiles(dir, info, tt.skip)
			if tt.missing == "" {
				if err != nil {
					t.Errorf("missingFiles() = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, engine.ErrFilesMissing) || !strings.Contains(err.Error(), tt.missing) {
				t.Errorf("missingFiles() = %v, want ErrFilesMissing naming %q", err, tt.missing)
			}
		})
	}

	t.Run("save path gone", func(t *testing.T) {
		err := missingFiles(filepath.Join(t.TempDir(), "gone"), info, nil)
		if !errors.Is(err, engine.ErrFilesMissing) {
			t.Errorf("missingFiles() = %v, want ErrFilesMissing", err)
		}
	})
}
