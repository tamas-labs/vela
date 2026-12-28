package qbt

import (
	"encoding/json"
	"strings"
)

// Versions are the versions of a qBittorrent.
type Versions struct {
	// App is the version of qBittorrent, as app/version gives it, e.g.
	// v5.3.1.
	App string
	// WebAPI is the version of its WebAPI, e.g. 2.11.4.
	WebAPI string
}

// Torrent is a torrent of the torrent list (torrents/info), with the fields
// the engine uses. The URL of its tracker is not among them: that of a private
// tracker holds the user's passkey.
type Torrent struct {
	// Hash identifies the torrent in the API: the v1 info hash, or for a
	// torrent with a v2 one, a hybrid torrent too, that hash cut to 40
	// digits.
	Hash string `json:"hash"`
	// InfohashV1 is the v1 info hash; empty if the torrent has none.
	InfohashV1 string `json:"infohash_v1"`
	// Name is the name shown: for a magnet link that of the link, if it has
	// one, also once the metadata is there.
	Name string `json:"name"`
	// State is the torrent's state, e.g. downloading, stalledUP, stoppedDL.
	State string `json:"state"`
	// SavePath is the directory the torrent is saved under.
	SavePath string `json:"save_path"`
	// ContentPath is the path of the torrent's directory, or of its file if
	// it has only one.
	ContentPath string `json:"content_path"`
	// Size is the size of the files selected for download, TotalSize that of
	// every file, in bytes.
	Size      int64 `json:"size"`
	TotalSize int64 `json:"total_size"`
	// Completed is the number of bytes of the selected files downloaded.
	Completed int64 `json:"completed"`
	// DLSpeed and UPSpeed are in bytes per second.
	DLSpeed int64 `json:"dlspeed"`
	UPSpeed int64 `json:"upspeed"`
	// Uploaded is the number of bytes uploaded, over every session: it
	// stays when qBittorrent restarts.
	Uploaded int64 `json:"uploaded"`
	// NumSeeds and NumLeechs are the connected seeds and leechers.
	NumSeeds  int `json:"num_seeds"`
	NumLeechs int `json:"num_leechs"`
	// AddedOn is a Unix time.
	AddedOn int64 `json:"added_on"`
	// Tags is the list of tags, joined by commas.
	Tags string `json:"tags"`
	// HasTrackerError tells that a tracker answered with an error, e.g.
	// refused the torrent, and HasOtherAnnounceError that an announce failed
	// in another way, e.g. no answer came. Another tracker may work. An
	// older qBittorrent does not report them.
	HasTrackerError       bool `json:"has_tracker_error"`
	HasOtherAnnounceError bool `json:"has_other_announce_error"`
}

// HasTag reports whether the torrent has tag.
func (t Torrent) HasTag(tag string) bool {
	for each := range strings.SplitSeq(t.Tags, ",") {
		if strings.TrimSpace(each) == tag {
			return true
		}
	}
	return false
}

// MainData is a reply of sync/maindata: what changed since the reply of the
// rid it was asked with.
type MainData struct {
	// RID is the ID of this reply, for the next request.
	RID int64 `json:"rid"`
	// FullUpdate tells that the reply holds every torrent, not only the
	// changes: the torrents not in it are gone.
	FullUpdate bool `json:"full_update"`
	// Torrents are the torrents that changed, by hash.
	Torrents map[string]TorrentUpdate `json:"torrents"`
	// TorrentsRemoved are the hashes of the torrents removed.
	TorrentsRemoved []string `json:"torrents_removed"`
}

// TorrentUpdate is what changed of a torrent in a MainData: only the fields
// that changed, or every field in a full update. The hash is not among them:
// it is the key in MainData.Torrents.
type TorrentUpdate struct {
	raw json.RawMessage
}

// UnmarshalJSON keeps the fields for ApplyTo.
func (u *TorrentUpdate) UnmarshalJSON(data []byte) error {
	u.raw = append(u.raw[:0], data...)
	return nil
}

// ApplyTo sets the fields of t that the update has, and leaves the others.
func (u TorrentUpdate) ApplyTo(t *Torrent) error {
	if len(u.raw) == 0 {
		return nil
	}
	return json.Unmarshal(u.raw, t)
}

// File is a file of a torrent (torrents/files).
type File struct {
	// Index identifies the file in torrents/filePrio.
	Index int `json:"index"`
	// Name is the file's path in the torrent, with forward slashes: with
	// the Original content layout, the torrent's directory first for a
	// multi-file torrent.
	Name string `json:"name"`
	// Size is in bytes.
	Size int64 `json:"size"`
	// Progress is from 0 to 1.
	Progress float64 `json:"progress"`
	// Priority is 0 (not downloaded, FilePriorityNone), 1 (normal,
	// FilePriorityNormal), 6 (high) or 7 (maximal).
	Priority int `json:"priority"`
}

// TrackerStatus is the status of a tracker of a torrent.
type TrackerStatus int

// The tracker statuses.
const (
	// TrackerDisabled is used for the DHT, PeX and LSD entries.
	TrackerDisabled TrackerStatus = 0
	// TrackerNotContacted: not contacted yet.
	TrackerNotContacted TrackerStatus = 1
	// TrackerWorking: contacted and working.
	TrackerWorking TrackerStatus = 2
	// TrackerUpdating: being contacted.
	TrackerUpdating TrackerStatus = 3
	// TrackerNotWorking: contacted, but it does not work or refuses the
	// torrent; Msg says why.
	TrackerNotWorking TrackerStatus = 4
	// TrackerError: the tracker answered with an error; since qBittorrent
	// 5.1.
	TrackerError TrackerStatus = 5
	// TrackerUnreachable: no connection to the tracker; since qBittorrent
	// 5.1.
	TrackerUnreachable TrackerStatus = 6
)

// Tracker is a tracker of a torrent (torrents/trackers).
type Tracker struct {
	// URL is the tracker's URL, or for the DHT, PeX and LSD entries their
	// name in ** (e.g. ** [DHT] **).
	URL    string        `json:"url"`
	Status TrackerStatus `json:"status"`
	// NumPeers is the number of peers the tracker reported; -1 if it did
	// not report it.
	NumPeers int `json:"num_peers"`
	// Msg is the tracker's message, e.g. why it refused the torrent.
	Msg string `json:"msg"`
}
