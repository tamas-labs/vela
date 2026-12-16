package fake

import (
	"bytes"
	"crypto/sha1"
	"encoding/base32"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/tamas-labs/vela/internal/engine"
)

// parseMagnet returns the info hash and the display name of a magnet link.
// It accepts the urn:btih form with a hexadecimal or base32 hash.
func parseMagnet(magnet string) (engine.InfoHash, string, error) {
	invalid := func(reason string) (engine.InfoHash, string, error) {
		return engine.InfoHash{}, "", fmt.Errorf("%w: magnet link: %s", engine.ErrInvalidInput, reason)
	}

	u, err := url.Parse(magnet)
	if err != nil || u.Scheme != "magnet" {
		return invalid("not a magnet: URI")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return invalid("bad query")
	}
	for _, xt := range q["xt"] {
		encoded, ok := strings.CutPrefix(xt, "urn:btih:")
		if !ok {
			continue
		}
		hash, err := parseBTIH(encoded)
		if err != nil {
			return invalid(err.Error())
		}
		return hash, q.Get("dn"), nil
	}
	return invalid("no xt=urn:btih: parameter")
}

func parseBTIH(s string) (engine.InfoHash, error) {
	switch len(s) {
	case 40:
		h, err := engine.ParseInfoHash(s)
		if err != nil {
			return engine.InfoHash{}, fmt.Errorf("bad hexadecimal info hash %q", s)
		}
		return h, nil
	case 32:
		var h engine.InfoHash
		n, err := base32.StdEncoding.Decode(h[:], []byte(strings.ToUpper(s)))
		if err != nil || n != len(h) {
			return engine.InfoHash{}, fmt.Errorf("bad base32 info hash %q", s)
		}
		return h, nil
	default:
		return engine.InfoHash{}, fmt.Errorf("info hash %q is neither 40 hexadecimal nor 32 base32 digits", s)
	}
}

// metainfo is what the fake needs from a .torrent file.
type metainfo struct {
	hash  engine.InfoHash
	name  string
	size  int64
	files []file
}

// file is a file of a torrent: its path under the save path, starting with
// the torrent's name, and its length. A padding file (BEP 47) only fills the
// space up to the next piece; it is never shown.
type file struct {
	path    []string
	length  int64
	padding bool
}

// parseTorrent reads a .torrent file: the info hash is the SHA-1 of the raw
// info dictionary; the size is its length or the sum of its files' lengths.
func parseTorrent(data []byte) (metainfo, error) {
	invalid := func(reason string) (metainfo, error) {
		return metainfo{}, fmt.Errorf("%w: .torrent file: %s", engine.ErrInvalidInput, reason)
	}

	d := &decoder{data: data}
	if d.peek() != 'd' {
		return invalid("not a bencoded dictionary")
	}
	d.pos++
	var rawInfo []byte
	var info map[string]any
	for d.peek() != 'e' {
		key, err := d.string()
		if err != nil {
			return invalid(err.Error())
		}
		start := d.pos
		v, err := d.value(1)
		if err != nil {
			return invalid(err.Error())
		}
		if key == "info" {
			rawInfo = data[start:d.pos]
			info, _ = v.(map[string]any)
		}
	}
	d.pos++ // the 'e' of the top-level dictionary
	if d.pos != len(data) {
		return invalid("data after the top-level dictionary")
	}
	if info == nil {
		return invalid("no info dictionary")
	}

	name, _ := info["name"].(string)
	if name == "" {
		return invalid("no name")
	}
	if pl, _ := info["piece length"].(int64); pl <= 0 {
		return invalid("no valid piece length")
	}
	if pieces, _ := info["pieces"].(string); pieces == "" || len(pieces)%sha1.Size != 0 {
		return invalid("no valid piece hashes")
	}
	files, err := infoFiles(name, info)
	if err != nil {
		return invalid(err.Error())
	}
	var size int64
	for _, f := range files {
		size += f.length
	}
	return metainfo{hash: sha1.Sum(rawInfo), name: name, size: size, files: files}, nil
}

// infoFiles returns the one file of a single-file torrent or the files of a
// multi-file one.
func infoFiles(name string, info map[string]any) ([]file, error) {
	if length, ok := info["length"].(int64); ok {
		if length < 0 {
			return nil, fmt.Errorf("negative length")
		}
		return []file{{path: []string{name}, length: length}}, nil
	}
	list, ok := info["files"].([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("neither length nor files")
	}
	files := make([]file, 0, len(list))
	for _, f := range list {
		dict, _ := f.(map[string]any)
		length, ok := dict["length"].(int64)
		if !ok || length < 0 {
			return nil, fmt.Errorf("file without a valid length")
		}
		parts, _ := dict["path"].([]any)
		path := []string{name}
		for _, p := range parts {
			s, ok := p.(string)
			if !ok {
				return nil, fmt.Errorf("file path with a component that is not a string")
			}
			path = append(path, s)
		}
		attr, _ := dict["attr"].(string)
		files = append(files, file{path: path, length: length, padding: strings.ContainsRune(attr, 'p')})
	}
	return files, nil
}

// maxDepth limits the nesting of lists and dictionaries.
const maxDepth = 32

// decoder is a minimal bencode decoder. Strings decode to string, integers to
// int64, lists to []any and dictionaries to map[string]any.
type decoder struct {
	data []byte
	pos  int
}

// peek returns the next byte, or 0 at the end of the data.
func (d *decoder) peek() byte {
	if d.pos >= len(d.data) {
		return 0
	}
	return d.data[d.pos]
}

func (d *decoder) value(depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("nested deeper than %d levels", maxDepth)
	}
	switch c := d.peek(); {
	case c == 'i':
		return d.int()
	case c >= '0' && c <= '9':
		return d.string()
	case c == 'l':
		d.pos++
		list := []any{}
		for d.peek() != 'e' {
			v, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		d.pos++
		return list, nil
	case c == 'd':
		d.pos++
		dict := map[string]any{}
		for d.peek() != 'e' {
			key, err := d.string()
			if err != nil {
				return nil, err
			}
			v, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			dict[key] = v
		}
		d.pos++
		return dict, nil
	case c == 0:
		return nil, fmt.Errorf("unexpected end of data")
	default:
		return nil, fmt.Errorf("unexpected byte %q at offset %d", c, d.pos)
	}
}

func (d *decoder) int() (int64, error) {
	end := bytes.IndexByte(d.data[d.pos:], 'e')
	if end < 0 {
		return 0, fmt.Errorf("unterminated integer at offset %d", d.pos)
	}
	n, err := strconv.ParseInt(string(d.data[d.pos+1:d.pos+end]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad integer at offset %d", d.pos)
	}
	d.pos += end + 1
	return n, nil
}

func (d *decoder) string() (string, error) {
	colon := bytes.IndexByte(d.data[d.pos:], ':')
	if colon < 0 {
		return "", fmt.Errorf("bad string at offset %d", d.pos)
	}
	n, err := strconv.Atoi(string(d.data[d.pos : d.pos+colon]))
	start := d.pos + colon + 1
	if err != nil || n < 0 || n > len(d.data)-start {
		return "", fmt.Errorf("bad string length at offset %d", d.pos)
	}
	d.pos = start + n
	return string(d.data[start:d.pos]), nil
}
