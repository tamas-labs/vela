package torrentmeta_test

import (
	"bytes"
	"encoding/base32"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/metainfo"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/torrentmeta"
)

// anacrolixHash is the info hash of data as the anacrolix library reads it,
// a check independent of the parser.
func anacrolixHash(t *testing.T, data []byte) engine.InfoHash {
	t.Helper()
	mi, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("metainfo.Load: %v", err)
	}
	return engine.InfoHash(mi.HashInfoBytes())
}

func TestParseSingleFile(t *testing.T) {
	data, hash := enginetest.Torrent("film.mkv", 123456)
	mi, err := torrentmeta.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := torrentmeta.MetaInfo{
		InfoHash: hash,
		Name:     "film.mkv",
		Size:     123456,
		Files:    []torrentmeta.File{{Path: []string{"film.mkv"}, Length: 123456}},
	}
	if !reflect.DeepEqual(mi, want) {
		t.Errorf("Parse = %+v, want %+v", mi, want)
	}
	if got := anacrolixHash(t, data); mi.InfoHash != got {
		t.Errorf("InfoHash = %s, anacrolix reads %s", mi.InfoHash, got)
	}
}

func TestParseMultiFile(t *testing.T) {
	data, hash := enginetest.MultiFileTorrent("Series",
		enginetest.TorrentFile{Path: "S01/e01.mkv", Size: 1000},
		enginetest.TorrentFile{Path: ".pad/24", Size: 24, Padding: true},
		enginetest.TorrentFile{Path: "S01/e02.mkv", Size: 2000},
	)
	mi, err := torrentmeta.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := torrentmeta.MetaInfo{
		InfoHash: hash,
		Name:     "Series",
		Size:     3024,
		Files: []torrentmeta.File{
			{Path: []string{"Series", "S01", "e01.mkv"}, Length: 1000},
			{Path: []string{"Series", ".pad", "24"}, Length: 24, Padding: true},
			{Path: []string{"Series", "S01", "e02.mkv"}, Length: 2000},
		},
	}
	if !reflect.DeepEqual(mi, want) {
		t.Errorf("Parse = %+v, want %+v", mi, want)
	}
	if got := anacrolixHash(t, data); mi.InfoHash != got {
		t.Errorf("InfoHash = %s, anacrolix reads %s", mi.InfoHash, got)
	}
}

func TestParseInvalid(t *testing.T) {
	pieces := strings.Repeat("x", 20)
	info := func(fields string) string {
		return "d4:infod" + fields + "ee"
	}
	for _, tc := range []struct {
		name, data string
	}{
		{"empty", ""},
		{"not a dictionary", "i3e"},
		{"no info", "d3:foo3:bare"},
		{"trailing data", info("6:lengthi1e4:name1:a12:piece lengthi16e6:pieces20:"+pieces) + "x"},
		{"no name", info("6:lengthi1e12:piece lengthi16e6:pieces20:" + pieces)},
		{"no piece length", info("6:lengthi1e4:name1:a6:pieces20:" + pieces)},
		{"bad pieces", info("6:lengthi1e4:name1:a12:piece lengthi16e6:pieces3:abc")},
		{"negative length", info("6:lengthi-1e4:name1:a12:piece lengthi16e6:pieces20:" + pieces)},
		{"no files", info("4:name1:a12:piece lengthi16e6:pieces20:" + pieces)},
		{"file without length", info("5:filesld4:pathl1:beee4:name1:a12:piece lengthi16e6:pieces20:" + pieces)},
		{"path not a string", info("5:filesld6:lengthi1e4:pathli1eeee4:name1:a12:piece lengthi16e6:pieces20:" + pieces)},
		{"unterminated", "d4:infod4:name"},
		{"string too long", "d4:info99:x"},
		{"bad integer", info("6:lengthixe4:name1:a")},
		{"too deep", "d4:info" + strings.Repeat("l", 40) + strings.Repeat("e", 40) + "e"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := torrentmeta.Parse([]byte(tc.data))
			if !errors.Is(err, engine.ErrInvalidInput) {
				t.Errorf("Parse(%q) error = %v, want one matching ErrInvalidInput", tc.data, err)
			}
		})
	}
}

func TestParseMagnet(t *testing.T) {
	hash := enginetest.Hash("magnet")
	for _, tc := range []struct {
		name, uri, wantName string
	}{
		{"hex", enginetest.Magnet(hash, "Some Name"), "Some Name"},
		{"upper hex", "magnet:?xt=urn:btih:" + strings.ToUpper(hash.String()), ""},
		{"base32", "magnet:?xt=urn:btih:" + base32.StdEncoding.EncodeToString(hash[:]) + "&dn=x", "x"},
		{"other xt first", "magnet:?xt=urn:sha1:abc&xt=urn:btih:" + hash.String(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, name, err := torrentmeta.ParseMagnet(tc.uri)
			if err != nil {
				t.Fatalf("ParseMagnet(%q): %v", tc.uri, err)
			}
			if got != hash || name != tc.wantName {
				t.Errorf("ParseMagnet(%q) = %s, %q, want %s, %q", tc.uri, got, name, hash, tc.wantName)
			}
		})
	}
}

func TestParseMagnetInvalid(t *testing.T) {
	for _, uri := range []string{
		"",
		"http://example.com/?xt=urn:btih:" + enginetest.Hash("x").String(),
		"magnet:?dn=x",
		"magnet:?xt=urn:btih:abc",
		"magnet:?xt=urn:btih:" + strings.Repeat("z", 40),
		"magnet:?xt=urn:btih:" + strings.Repeat("1", 32),
		"magnet:?xt=%zz",
	} {
		if _, _, err := torrentmeta.ParseMagnet(uri); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("ParseMagnet(%q) error = %v, want one matching ErrInvalidInput", uri, err)
		}
	}
}
