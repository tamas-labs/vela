package anacrolix

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
)

// newTestEngine starts an engine with testOptions and closes it at the end
// of the test.
func newTestEngine(t *testing.T) *Engine {
	t.Helper()
	return startEngine(t, testOptions(t))
}

// startEngine starts an engine with opts and closes it at the end of the test.
func startEngine(t *testing.T, opts Options) *Engine {
	t.Helper()
	e, err := New(context.Background(), opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { closeEngine(t, e) })
	return e
}

// torrentFile encodes info as a .torrent file.
func torrentFile(t *testing.T, info metainfo.Info) []byte {
	t.Helper()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// rawTorrentFile builds a .torrent file from raw bencoded info, so that it
// can contain what metainfo.Info would not marshal.
func rawTorrentFile(info string) []byte {
	return []byte("d4:info" + info + "e")
}

func TestAddMagnet(t *testing.T) {
	e := newTestEngine(t)
	hash := enginetest.Hash(t.Name())
	dir := t.TempDir()

	before := time.Now()
	st, err := e.Add(t.Context(), engine.AddRequest{
		Magnet:   enginetest.Magnet(hash, "Some name"),
		SavePath: dir + "/./sub/..",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	want := engine.Status{
		InfoHash: hash,
		Name:     "Some name",
		State:    engine.StateMetadata,
		SavePath: dir,
		AddedAt:  st.AddedAt,
	}
	if st != want {
		t.Errorf("Add() =\n %+v, want\n %+v", st, want)
	}
	if st.AddedAt.Before(before) || st.AddedAt.After(time.Now()) {
		t.Errorf("AddedAt = %v, want the time of the call", st.AddedAt)
	}

	// Without a display name the name stays empty until the metadata is there.
	st, err = e.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(enginetest.Hash("no name"), ""), SavePath: dir})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if st.Name != "" {
		t.Errorf("Name = %q, want empty", st.Name)
	}
}

func TestAddTorrentFile(t *testing.T) {
	e := newTestEngine(t)
	data, hash := enginetest.Torrent("file.bin", 100_000)
	dir := t.TempDir()

	st, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: dir})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if st.InfoHash != hash || st.Name != "file.bin" || st.Size != 100_000 || st.State != engine.StateDownloading || st.SavePath != dir {
		t.Errorf("Add() = %+v, want hash %s, name file.bin, size 100000, state downloading, SavePath %s", st, hash, dir)
	}
}

func TestAddDuplicate(t *testing.T) {
	e := newTestEngine(t)
	data, hash := enginetest.Torrent("dup.bin", 1000)
	dir := t.TempDir()

	if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: dir}); err != nil {
		t.Fatalf("Add(magnet) error = %v", err)
	}
	for name, req := range map[string]engine.AddRequest{
		"same magnet":                  {Magnet: enginetest.Magnet(hash, "other name"), SavePath: dir},
		".torrent of the same torrent": {Torrent: data, SavePath: t.TempDir()},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := e.Add(t.Context(), req); !errors.Is(err, engine.ErrAlreadyExists) {
				t.Errorf("Add() error = %v, want ErrAlreadyExists", err)
			}
		})
	}
	// The first save path stays.
	if got := e.dirs.dir("", nil, metainfo.Hash(hash)); got != dir {
		t.Errorf("save path after duplicates = %q, want %q", got, dir)
	}
}

func TestAddInvalid(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	magnet := enginetest.Magnet(enginetest.Hash(t.Name()), "")
	data, _ := enginetest.Torrent("x.bin", 1000)
	pieces := strings.Repeat("x", 20)

	tests := map[string]engine.AddRequest{
		// The cases of the contract test.
		"no source":               {SavePath: dir},
		"both sources":            {Magnet: magnet, Torrent: data, SavePath: dir},
		"empty SavePath":          {Magnet: magnet},
		"relative SavePath":       {Magnet: magnet, SavePath: "downloads"},
		"not a magnet link":       {Magnet: "https://example.com/x.torrent", SavePath: dir},
		"magnet without xt":       {Magnet: "magnet:?dn=x", SavePath: dir},
		"magnet with a bad hash":  {Magnet: "magnet:?xt=urn:btih:xyz", SavePath: dir},
		"not bencoded":            {Torrent: []byte("not a torrent"), SavePath: dir},
		"torrent without info":    {Torrent: []byte("d3:foo3:bare"), SavePath: dir},
		"truncated .torrent file": {Torrent: data[:len(data)-10], SavePath: dir},
		// Cases of this engine.
		"v2-only magnet link": {
			Magnet:   "magnet:?xt=urn:btmh:1220" + strings.Repeat("ab", 32),
			SavePath: dir,
		},
		"trailing data": {Torrent: append(append([]byte{}, data...), 'x'), SavePath: dir},
		"zero piece length": {
			Torrent:  rawTorrentFile("d6:lengthi10e4:name1:x12:piece lengthi0e6:pieces20:" + pieces + "e"),
			SavePath: dir,
		},
		"pieces not a multiple of 20": {
			Torrent:  rawTorrentFile("d6:lengthi10e4:name1:x12:piece lengthi16384e6:pieces19:" + pieces[:19] + "e"),
			SavePath: dir,
		},
		"too few pieces": {
			Torrent:  rawTorrentFile("d6:lengthi40000e4:name1:x12:piece lengthi16384e6:pieces20:" + pieces + "e"),
			SavePath: dir,
		},
		"no data": {
			Torrent:  rawTorrentFile("d6:lengthi0e4:name1:x12:piece lengthi16384e6:pieces0:e"),
			SavePath: dir,
		},
		"no name": {
			Torrent:  rawTorrentFile("d6:lengthi10e4:name0:12:piece lengthi16384e6:pieces20:" + pieces + "e"),
			SavePath: dir,
		},
		"name is ..": {
			Torrent:  rawTorrentFile("d6:lengthi10e4:name2:..12:piece lengthi16384e6:pieces20:" + pieces + "e"),
			SavePath: dir,
		},
		"name is .": {
			Torrent:  rawTorrentFile("d6:lengthi10e4:name1:.12:piece lengthi16384e6:pieces20:" + pieces + "e"),
			SavePath: dir,
		},
		"file path climbs out": {
			Torrent: rawTorrentFile("d5:filesld6:lengthi10e4:pathl2:..2:..4:evileee" +
				"4:name1:d12:piece lengthi16384e6:pieces20:" + pieces + "e"),
			SavePath: dir,
		},
	}
	for name, req := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := e.Add(t.Context(), req)
			if !errors.Is(err, engine.ErrInvalidInput) {
				t.Fatalf("Add() error = %v, want ErrInvalidInput", err)
			}
		})
	}

	if n := len(e.client.Torrents()); n != 0 {
		t.Errorf("the client has %d torrents after invalid adds, want 0", n)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("SavePath has %d entries (%v), want none", len(entries), err)
	}
}

func TestAddInvalidTorrentsAreValidOtherwise(t *testing.T) {
	// The raw .torrent files above differ from this one in one field only, so
	// each case tests what its name says.
	e := newTestEngine(t)
	pieces := strings.Repeat("x", 20)
	data := rawTorrentFile("d6:lengthi10e4:name1:x12:piece lengthi16384e6:pieces20:" + pieces + "e")
	if _, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: t.TempDir()}); err != nil {
		t.Fatalf("Add(single file) error = %v", err)
	}
	data = rawTorrentFile("d5:filesld6:lengthi10e4:pathl1:a1:beee4:name1:d12:piece lengthi16384e6:pieces20:" + pieces + "e")
	if _, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: t.TempDir()}); err != nil {
		t.Fatalf("Add(multi-file) error = %v", err)
	}
}

func TestAddPausedUnsupported(t *testing.T) {
	e := newTestEngine(t)
	_, err := e.Add(t.Context(), engine.AddRequest{
		Magnet:   enginetest.Magnet(enginetest.Hash(t.Name()), ""),
		SavePath: t.TempDir(),
		Paused:   true,
	})
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Add(Paused) error = %v, want errors.ErrUnsupported", err)
	}
}

func TestAddCancelledContext(t *testing.T) {
	e := newTestEngine(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := e.Add(ctx, engine.AddRequest{Magnet: enginetest.Magnet(enginetest.Hash(t.Name()), ""), SavePath: t.TempDir()})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Add() error = %v, want context.Canceled", err)
	}
}

func TestAddAfterClose(t *testing.T) {
	e, err := New(context.Background(), testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	// Torrents waiting for metadata do not keep Close waiting.
	if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(enginetest.Hash(t.Name()), ""), SavePath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	closeEngine(t, e)
	_, err = e.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(enginetest.Hash("after"), ""), SavePath: t.TempDir()})
	if !errors.Is(err, errClosed) {
		t.Fatalf("Add() after Close error = %v, want errClosed", err)
	}
}
