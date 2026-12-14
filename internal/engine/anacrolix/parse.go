package anacrolix

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/tamas-labs/vela/internal/engine"
)

// parseRequest turns the source of a validated request into a torrent spec,
// with the info dictionary of a .torrent file (nil for a magnet link). Every
// error matches engine.ErrInvalidInput.
func parseRequest(req engine.AddRequest) (*torrent.TorrentSpec, *metainfo.Info, error) {
	if req.Magnet != "" {
		spec, err := parseMagnet(req.Magnet)
		return spec, nil, err
	}
	return parseTorrentFile(req.Torrent)
}

func parseMagnet(uri string) (*torrent.TorrentSpec, error) {
	spec, err := torrent.TorrentSpecFromMagnetUri(uri)
	if err != nil {
		return nil, fmt.Errorf("%w: magnet link: %w", engine.ErrInvalidInput, err)
	}
	if spec.InfoHash.IsZero() {
		return nil, fmt.Errorf("%w: magnet link has no BitTorrent v1 (btih) info hash", engine.ErrInvalidInput)
	}
	// The xs and as parameters would make the client download a .torrent
	// file from any URL in the link, including hosts on the local network.
	spec.Sources = nil
	return spec, nil
}

func parseTorrentFile(data []byte) (*torrent.TorrentSpec, *metainfo.Info, error) {
	mi, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: .torrent file: %w", engine.ErrInvalidInput, err)
	}
	if len(mi.InfoBytes) == 0 {
		return nil, nil, fmt.Errorf("%w: .torrent file has no info dictionary", engine.ErrInvalidInput)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: .torrent file: info dictionary: %w", engine.ErrInvalidInput, err)
	}
	if err := validateInfo(&info); err != nil {
		return nil, nil, fmt.Errorf("%w: .torrent file: %w", engine.ErrInvalidInput, err)
	}
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: .torrent file: %w", engine.ErrInvalidInput, err)
	}
	return spec, &info, nil
}

// validateInfo rejects what the client cannot download, or would refuse
// itself with an error that does not tell an invalid file from a failure.
func validateInfo(info *metainfo.Info) error {
	if !info.HasV1() || len(info.Pieces) == 0 {
		return errors.New("only BitTorrent v1 and hybrid torrents are supported")
	}
	if info.PieceLength <= 0 {
		return fmt.Errorf("piece length %d is not positive", info.PieceLength)
	}
	if len(info.Pieces)%20 != 0 {
		return fmt.Errorf("pieces field of %d bytes is not a multiple of 20", len(info.Pieces))
	}
	var total int64
	for _, f := range info.UpvertedFiles() {
		if f.Length < 0 {
			return fmt.Errorf("negative file length %d", f.Length)
		}
		total += f.Length
		if total < 0 {
			return errors.New("total length overflows")
		}
	}
	if total == 0 {
		return errors.New("the torrent has no data")
	}
	if want := (total + info.PieceLength - 1) / info.PieceLength; int64(info.NumPieces()) != want {
		return fmt.Errorf("%d piece hashes for %d bytes, want %d", info.NumPieces(), total, want)
	}
	return validatePaths(info)
}

// validatePaths makes sure every file stays inside the save path, the way
// the file storage builds the paths: the torrent's name, then the file path.
func validatePaths(info *metainfo.Info) error {
	name := info.BestName()
	if name == "" || name == metainfo.NoName {
		return errors.New("the torrent has no name")
	}
	for _, f := range info.UpvertedFiles() {
		comps := append([]string{name}, f.BestPath()...)
		p, err := storage.ToSafeFilePath(comps...)
		if err != nil {
			return fmt.Errorf("unsafe file path: %w", err)
		}
		if p == "." {
			return fmt.Errorf("file path %q is the save path itself", comps)
		}
	}
	return nil
}
