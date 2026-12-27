package qbt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"

	"github.com/tamas-labs/vela/internal/engine"
)

// MinWebAPIVersion is the oldest WebAPI the client works with: that of
// qBittorrent 5.0, which renamed pause and resume to stop and start.
const MinWebAPIVersion = "2.11.0"

// Connect logs in and checks the version of the WebAPI. It returns an error
// matching ErrUnsupportedVersion if the WebAPI is older than
// MinWebAPIVersion.
func (c *Client) Connect(ctx context.Context) (Versions, error) {
	api, err := c.WebAPIVersion(ctx)
	if err != nil {
		return Versions{}, err
	}
	if err := checkWebAPIVersion(api); err != nil {
		return Versions{}, err
	}
	app, err := c.Version(ctx)
	if err != nil {
		return Versions{}, err
	}
	return Versions{App: app, WebAPI: api}, nil
}

// checkWebAPIVersion returns an error matching ErrUnsupportedVersion if v is
// older than MinWebAPIVersion or does not parse.
func checkWebAPIVersion(v string) error {
	got, err := parseVersion(v)
	if err != nil {
		return fmt.Errorf("%w: WebAPI version %q: %w", ErrUnsupportedVersion, sanitize(v), err)
	}
	want, err := parseVersion(MinWebAPIVersion)
	if err != nil {
		return err
	}
	for i := range got {
		if got[i] != want[i] {
			if got[i] < want[i] {
				return fmt.Errorf("%w: WebAPI %s is older than %s; use qBittorrent 5.0 or later", ErrUnsupportedVersion, v, MinWebAPIVersion)
			}
			return nil
		}
	}
	return nil
}

// parseVersion parses a version of up to three numbers, such as 2.11 or
// 2.11.4; the missing ones are 0.
func parseVersion(v string) ([3]int, error) {
	var parts [3]int
	fields := strings.Split(v, ".")
	if len(fields) > len(parts) {
		return parts, errors.New("too many parts")
	}
	for i, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 {
			return parts, fmt.Errorf("part %q is not a number", sanitize(f))
		}
		parts[i] = n
	}
	return parts, nil
}

// Version returns the version of qBittorrent, e.g. v5.3.1.
func (c *Client) Version(ctx context.Context) (string, error) {
	return c.getText(ctx, request{method: "app/version"})
}

// WebAPIVersion returns the version of the WebAPI, e.g. 2.11.4.
func (c *Client) WebAPIVersion(ctx context.Context) (string, error) {
	return c.getText(ctx, request{method: "app/webapiVersion"})
}

// Preferences returns the preferences of qBittorrent, each value as the
// JSON it came in.
func (c *Client) Preferences(ctx context.Context) (map[string]json.RawMessage, error) {
	var prefs map[string]json.RawMessage
	if err := c.getJSON(ctx, request{method: "app/preferences"}, &prefs); err != nil {
		return nil, err
	}
	return prefs, nil
}

// SetPreferences changes the given preferences and leaves the others.
func (c *Client) SetPreferences(ctx context.Context, prefs map[string]any) error {
	data, err := json.Marshal(prefs)
	if err != nil {
		return fmt.Errorf("qbittorrent app/setPreferences: %w", err)
	}
	return c.post(ctx, request{method: "app/setPreferences", form: url.Values{"json": {string(data)}}})
}

// SetDownloadLimit sets the global download rate limit, in bytes per
// second; 0 is no limit (transfer/setDownloadLimit).
func (c *Client) SetDownloadLimit(ctx context.Context, limit int64) error {
	return c.setLimit(ctx, "transfer/setDownloadLimit", limit)
}

// SetUploadLimit sets the global upload rate limit, in bytes per second; 0
// is no limit (transfer/setUploadLimit).
func (c *Client) SetUploadLimit(ctx context.Context, limit int64) error {
	return c.setLimit(ctx, "transfer/setUploadLimit", limit)
}

// AltSpeedMode reports whether qBittorrent's alternative speed limits are
// on (transfer/speedLimitsMode).
func (c *Client) AltSpeedMode(ctx context.Context) (bool, error) {
	const method = "transfer/speedLimitsMode"
	text, err := c.getText(ctx, request{method: method})
	if err != nil {
		return false, err
	}
	switch text {
	case "1":
		return true, nil
	case "0":
		return false, nil
	default:
		return false, fmt.Errorf("qbittorrent %s: unexpected reply %q, want 0 or 1", method, sanitize(text))
	}
}

// ToggleAltSpeedMode turns qBittorrent's alternative speed limits on if
// they are off, and off if they are on (transfer/toggleSpeedLimitsMode).
func (c *Client) ToggleAltSpeedMode(ctx context.Context) error {
	return c.post(ctx, request{method: "transfer/toggleSpeedLimitsMode"})
}

// setLimit sends a rate limit. qBittorrent reads it as a 32-bit int, as
// libtorrent keeps it: a larger one, a rate no network of the NAS reaches,
// is sent as the largest it takes, so that it does not overflow.
func (c *Client) setLimit(ctx context.Context, method string, limit int64) error {
	if limit < 0 {
		return fmt.Errorf("qbittorrent %s: limit %d is negative", method, limit)
	}
	limit = min(limit, math.MaxInt32)
	return c.post(ctx, request{method: method, form: url.Values{"limit": {strconv.FormatInt(limit, 10)}}})
}

// AddOptions describes a torrent to add. Exactly one of Magnet and Torrent
// must be set.
type AddOptions struct {
	// Magnet is a magnet link.
	Magnet string
	// Torrent is the content of a .torrent file.
	Torrent []byte
	// SavePath is the absolute directory to save the torrent under.
	SavePath string
	// Stopped adds the torrent without starting it.
	Stopped bool
	// Tags are given to the torrent; a tag cannot hold a comma.
	Tags []string
	// ContentLayout is Original, Subfolder or NoSubfolder; empty means the
	// setting of qBittorrent.
	ContentLayout string
	// StopCondition stops the torrent once it is reached: StopNever,
	// StopAfterMetadata, or empty for the setting of qBittorrent. Starting a
	// stopped torrent removes it.
	StopCondition string
}

// The stop conditions of AddOptions.
const (
	// StopNever is no stop condition.
	StopNever = "None"
	// StopAfterMetadata stops a magnet link once its metadata is there,
	// before any data is downloaded.
	StopAfterMetadata = "MetadataReceived"
)

// validate checks what qBittorrent would not report clearly.
func (o AddOptions) validate() error {
	if (o.Magnet == "") == (len(o.Torrent) == 0) {
		return errors.New("exactly one of a magnet link and a .torrent file must be given")
	}
	if o.SavePath == "" {
		return errors.New("the save path is empty")
	}
	for _, tag := range o.Tags {
		if tag == "" || strings.Contains(tag, ",") {
			return fmt.Errorf("tag %q is invalid: it is empty or holds a comma", tag)
		}
	}
	return nil
}

// Add adds a torrent, without Automatic Torrent Management, so it stays in
// SavePath. qBittorrent adds it in the background: the torrent can appear in
// the list a moment later. If it adds nothing, because the torrent is already
// there or for another reason, the error matches ErrNotAdded; for an invalid
// .torrent file it matches ErrInvalidTorrent.
func (c *Client) Add(ctx context.Context, opts AddOptions) error {
	if err := opts.validate(); err != nil {
		return fmt.Errorf("qbittorrent torrents/add: %w", err)
	}
	fields := [][2]string{
		{"savepath", opts.SavePath},
		{"stopped", strconv.FormatBool(opts.Stopped)},
		{"autoTMM", "false"},
	}
	if len(opts.Tags) > 0 {
		fields = append(fields, [2]string{"tags", strings.Join(opts.Tags, ",")})
	}
	if opts.ContentLayout != "" {
		fields = append(fields, [2]string{"contentLayout", opts.ContentLayout})
	}
	if opts.StopCondition != "" {
		fields = append(fields, [2]string{"stopCondition", opts.StopCondition})
	}
	text, err := c.getText(ctx, request{method: "torrents/add", multipart: func(w *multipart.Writer) error {
		if opts.Magnet != "" {
			if err := w.WriteField("urls", opts.Magnet); err != nil {
				return err
			}
		} else if err := writeTorrentFile(w, opts.Torrent); err != nil {
			return err
		}
		for _, f := range fields {
			if err := w.WriteField(f[0], f[1]); err != nil {
				return err
			}
		}
		return nil
	}})
	if err != nil {
		return err
	}
	// Before qBittorrent 5.2 a torrent that was not added gives 200 too.
	if text == "Fails." {
		return fmt.Errorf("qbittorrent torrents/add: %w", ErrNotAdded)
	}
	return nil
}

// writeTorrentFile writes the .torrent file as the torrents part.
func writeTorrentFile(w *multipart.Writer, data []byte) error {
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="torrents"; filename="add.torrent"`)
	h.Set("Content-Type", "application/x-bittorrent")
	part, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	_, err = part.Write(data)
	return err
}

// InfoFilter selects torrents of the torrent list. Its zero value selects
// every torrent.
type InfoFilter struct {
	// Tag selects the torrents with this tag; empty selects any.
	Tag string
	// Hashes selects these torrents; empty selects any.
	Hashes []engine.InfoHash
}

// Torrents returns the torrent list (torrents/info).
func (c *Client) Torrents(ctx context.Context, filter InfoFilter) ([]Torrent, error) {
	form := url.Values{}
	if filter.Tag != "" {
		form.Set("tag", filter.Tag)
	}
	if len(filter.Hashes) > 0 {
		form.Set("hashes", joinHashes(filter.Hashes))
	}
	var list []Torrent
	if err := c.getJSON(ctx, request{method: "torrents/info", form: form}, &list); err != nil {
		return nil, err
	}
	return list, nil
}

// MainData returns what changed since the reply with the ID rid; 0 asks for
// everything (sync/maindata).
func (c *Client) MainData(ctx context.Context, rid int64) (MainData, error) {
	var data MainData
	form := url.Values{"rid": {strconv.FormatInt(rid, 10)}}
	if err := c.getJSON(ctx, request{method: "sync/maindata", form: form}, &data); err != nil {
		return MainData{}, err
	}
	return data, nil
}

// Stop stops the torrents (torrents/stop). An unknown hash is not an error.
func (c *Client) Stop(ctx context.Context, hashes ...engine.InfoHash) error {
	return c.hashesCall(ctx, "torrents/stop", hashes, nil)
}

// Start starts the torrents (torrents/start). An unknown hash is not an
// error.
func (c *Client) Start(ctx context.Context, hashes ...engine.InfoHash) error {
	return c.hashesCall(ctx, "torrents/start", hashes, nil)
}

// Recheck checks the data of the torrents again (torrents/recheck). An
// unknown hash is not an error.
func (c *Client) Recheck(ctx context.Context, hashes ...engine.InfoHash) error {
	return c.hashesCall(ctx, "torrents/recheck", hashes, nil)
}

// Delete removes the torrents, and with deleteFiles their data too
// (torrents/delete). An unknown hash is not an error.
func (c *Client) Delete(ctx context.Context, deleteFiles bool, hashes ...engine.InfoHash) error {
	return c.hashesCall(ctx, "torrents/delete", hashes, url.Values{"deleteFiles": {strconv.FormatBool(deleteFiles)}})
}

// hashesCall sends a method that takes hashes. It refuses an empty list,
// which qBittorrent would not take as "none".
func (c *Client) hashesCall(ctx context.Context, method string, hashes []engine.InfoHash, form url.Values) error {
	if len(hashes) == 0 {
		return fmt.Errorf("qbittorrent %s: no torrent given", method)
	}
	if form == nil {
		form = url.Values{}
	}
	form.Set("hashes", joinHashes(hashes))
	return c.post(ctx, request{method: method, form: form})
}

// Export returns the .torrent file of a torrent (torrents/export). The error
// matches ErrNotFound for an unknown hash; qBittorrent answers 409 while a
// magnet link waits for its metadata.
func (c *Client) Export(ctx context.Context, hash engine.InfoHash) ([]byte, error) {
	req := request{method: "torrents/export", form: url.Values{"hash": {hash.String()}}}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer closeBody(resp)
	data, err := io.ReadAll(&limitReader{r: resp.Body, n: c.maxTorrent})
	if err != nil {
		return nil, fmt.Errorf("qbittorrent %s: %w", req.method, err)
	}
	return data, nil
}

// Files returns the files of a torrent (torrents/files); none while a magnet
// link waits for its metadata. The error matches ErrNotFound for an unknown
// hash.
func (c *Client) Files(ctx context.Context, hash engine.InfoHash) ([]File, error) {
	var files []File
	if err := c.getJSON(ctx, request{method: "torrents/files", form: url.Values{"hash": {hash.String()}}}, &files); err != nil {
		return nil, err
	}
	return files, nil
}

// The file priorities of torrents/filePrio and File.Priority.
const (
	// FilePriorityNone: the file is not downloaded.
	FilePriorityNone = 0
	// FilePriorityNormal: the file is downloaded.
	FilePriorityNormal = 1
)

// SetFilePriority sets the priority of the files of a torrent at the given
// indexes (see File.Index) to priority, e.g. FilePriorityNone to skip them
// (torrents/filePrio). It refuses an empty list of indexes and a priority
// that is not 0, 1, 6 or 7. The error matches ErrNotFound for an unknown
// hash; qBittorrent answers 409 while a magnet link waits for its metadata,
// and for an index the torrent does not have.
func (c *Client) SetFilePriority(ctx context.Context, hash engine.InfoHash, indexes []int, priority int) error {
	const method = "torrents/filePrio"
	if len(indexes) == 0 {
		return fmt.Errorf("qbittorrent %s: no file given", method)
	}
	switch priority {
	case FilePriorityNone, FilePriorityNormal, 6, 7:
	default:
		return fmt.Errorf("qbittorrent %s: priority %d is not 0, 1, 6 or 7", method, priority)
	}
	ids := make([]string, len(indexes))
	for i, index := range indexes {
		if index < 0 {
			return fmt.Errorf("qbittorrent %s: file index %d is negative", method, index)
		}
		ids[i] = strconv.Itoa(index)
	}
	form := url.Values{
		"hash":     {hash.String()},
		"id":       {strings.Join(ids, "|")},
		"priority": {strconv.Itoa(priority)},
	}
	return c.post(ctx, request{method: method, form: form})
}

// Trackers returns the trackers of a torrent (torrents/trackers), the DHT,
// PeX and LSD entries included. The error matches ErrNotFound for an unknown
// hash.
func (c *Client) Trackers(ctx context.Context, hash engine.InfoHash) ([]Tracker, error) {
	var trackers []Tracker
	if err := c.getJSON(ctx, request{method: "torrents/trackers", form: url.Values{"hash": {hash.String()}}}, &trackers); err != nil {
		return nil, err
	}
	return trackers, nil
}

// joinHashes joins hashes as the API takes them: lowercase hexadecimal,
// separated by |.
func joinHashes(hashes []engine.InfoHash) string {
	parts := make([]string, len(hashes))
	for i, h := range hashes {
		parts[i] = h.String()
	}
	return strings.Join(parts, "|")
}

// decodeJSON decodes one JSON value from r into v.
func decodeJSON(r io.Reader, v any) error {
	if err := json.NewDecoder(r).Decode(v); err != nil {
		return fmt.Errorf("decode reply: %w", err)
	}
	return nil
}
