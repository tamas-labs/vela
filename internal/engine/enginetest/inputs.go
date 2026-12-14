// Package enginetest is the contract test of engine.Engine. Every
// implementation runs it with Run, so the service and the API can rely on the
// same behaviour from the fake and the real engine.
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

func bencodeInt(n int64) string {
	return "i" + strconv.FormatInt(n, 10) + "e"
}

func bencodeString(s string) string {
	return fmt.Sprintf("%d:%s", len(s), s)
}
