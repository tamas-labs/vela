package enginetest

import (
	"crypto/sha1"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/tamas-labs/vela/internal/engine"
)

// pieceLength is the piece length of the torrents built by Torrent.
const pieceLength = 16 * 1024

// Hash returns an info hash derived from seed, so tests get distinct but
// reproducible hashes.
func Hash(seed string) engine.InfoHash {
	return sha1.Sum([]byte("vela enginetest " + seed))
}

// Magnet returns a magnet link for hash with the display name name (omitted
// if empty).
func Magnet(hash engine.InfoHash, name string) string {
	m := "magnet:?xt=urn:btih:" + hash.String()
	if name != "" {
		m += "&dn=" + url.QueryEscape(name)
	}
	return m
}

// Torrent returns a single-file .torrent of the given name and size, and its
// info hash. The piece hashes are zero, so no real data matches them; that is
// enough for tests that never complete a download.
func Torrent(name string, size int64) ([]byte, engine.InfoHash) {
	pieces := (size + pieceLength - 1) / pieceLength
	var info strings.Builder
	info.WriteString("d")
	info.WriteString("6:length" + bencodeInt(size))
	info.WriteString("4:name" + bencodeString(name))
	info.WriteString("12:piece length" + bencodeInt(pieceLength))
	info.WriteString("6:pieces" + bencodeString(strings.Repeat("\x00", int(pieces)*sha1.Size)))
	info.WriteString("e")

	torrent := "d4:info" + info.String() + "e"
	return []byte(torrent), sha1.Sum([]byte(info.String()))
}

// TorrentFile is a file of a torrent built by MultiFileTorrent.
type TorrentFile struct {
	// Path is the file's path under the torrent's directory, with forward
	// slashes.
	Path string
	// Size is the file's length.
	Size int64
	// Padding marks a padding file (BEP 47), which only fills the space up
	// to the next piece.
	Padding bool
}

// MultiFileTorrent returns a multi-file .torrent with the directory name and
// the given files, and its info hash. Like those of Torrent, its piece hashes
// are zero.
func MultiFileTorrent(name string, files ...TorrentFile) ([]byte, engine.InfoHash) {
	var size int64
	for _, f := range files {
		size += f.Size
	}
	pieces := (size + pieceLength - 1) / pieceLength
	return multiFileTorrent(name, files, strings.Repeat("\x00", int(pieces)*sha1.Size))
}

// DataTorrent is MultiFileTorrent with the piece hashes of real data: the
// content of each file is FileData of its path and size, and a padding file
// is zeros. A file written with that content is complete, so an engine can
// seed the torrent without a peer.
func DataTorrent(name string, files ...TorrentFile) ([]byte, engine.InfoHash) {
	var pieces strings.Builder
	piece := make([]byte, 0, pieceLength)
	add := func(data []byte) {
		for len(data) > 0 {
			n := min(len(data), pieceLength-len(piece))
			piece = append(piece, data[:n]...)
			data = data[n:]
			if len(piece) == pieceLength {
				sum := sha1.Sum(piece)
				pieces.Write(sum[:])
				piece = piece[:0]
			}
		}
	}
	for _, f := range files {
		if f.Padding {
			add(make([]byte, f.Size))
		} else {
			add(FileData(f.Path, f.Size))
		}
	}
	if len(piece) > 0 {
		sum := sha1.Sum(piece)
		pieces.Write(sum[:])
	}
	return multiFileTorrent(name, files, pieces.String())
}

// FileData returns the content of the file at path with size bytes in a
// torrent of DataTorrent: bytes that depend on the path, so that no two
// files are alike.
func FileData(path string, size int64) []byte {
	data := make([]byte, size)
	seed := sha1.Sum([]byte(path))
	x := uint32(seed[0]) | uint32(seed[1])<<8 | uint32(seed[2])<<16 | uint32(seed[3])<<24 | 1
	for i := range data {
		// xorshift32: cheap, and not periodic within a test file.
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		data[i] = byte(x)
	}
	return data
}

// multiFileTorrent returns the .torrent of MultiFileTorrent with the given
// piece hashes, and its info hash.
func multiFileTorrent(name string, files []TorrentFile, pieces string) ([]byte, engine.InfoHash) {
	var list strings.Builder
	list.WriteString("l")
	for _, f := range files {
		list.WriteString("d")
		if f.Padding {
			list.WriteString("4:attr" + bencodeString("p"))
		}
		list.WriteString("6:length" + bencodeInt(f.Size))
		list.WriteString("4:pathl")
		for _, part := range strings.Split(f.Path, "/") {
			list.WriteString(bencodeString(part))
		}
		list.WriteString("ee")
	}
	list.WriteString("e")

	var info strings.Builder
	info.WriteString("d")
	info.WriteString("5:files" + list.String())
	info.WriteString("4:name" + bencodeString(name))
	info.WriteString("12:piece length" + bencodeInt(pieceLength))
	info.WriteString("6:pieces" + bencodeString(pieces))
	info.WriteString("e")

	torrent := "d4:info" + info.String() + "e"
	return []byte(torrent), sha1.Sum([]byte(info.String()))
}

func bencodeInt(n int64) string {
	return "i" + strconv.FormatInt(n, 10) + "e"
}

func bencodeString(s string) string {
	return fmt.Sprintf("%d:%s", len(s), s)
}
