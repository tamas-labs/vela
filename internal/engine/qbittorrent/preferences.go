package qbittorrent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
)

// maxConns is the global limit of peer connections. nCore advises 50 to
// 100, and each connection costs memory on the 1 GB NAS. It becomes a config
// field only if the 2b.8 measurement asks for one.
const maxConns = 100

// maxLoggedValue is how much of a preference's old value goes in a log line.
const maxLoggedValue = 100

// PreferenceSettings are the values of vela's configuration that the
// enforced preferences take.
type PreferenceSettings struct {
	// PeerPort is the TCP and UDP port of the BitTorrent protocol.
	PeerPort int
	// MaxConnsPerTorrent limits the peer connections of one torrent.
	MaxConnsPerTorrent int
	// DHT enables the distributed hash table. qBittorrent turns it, PeX and
	// LSD off for private torrents by itself.
	DHT bool
	// DownloadDir is the download root, the default save path.
	DownloadDir string
}

// preference is a qBittorrent preference that vela enforces.
type preference struct {
	// key is the key of app/preferences and app/setPreferences.
	key string
	// value is the value vela needs, as it is sent in JSON.
	value any
	// path compares the values as paths, cleaned: qBittorrent may add a
	// trailing slash.
	path bool
	// why says why vela needs it.
	why string
}

// preferences returns the preferences vela enforces, with the values of s.
// The keys are those of the WebAPI of qBittorrent 5.x. A key qBittorrent
// does not report is not sent, with a warning (see enforcePreferences): a
// wrong key name shows in the log rather than silently doing nothing.
func preferences(s PreferenceSettings) []preference {
	return []preference{
		// From the configuration.
		{key: "listen_port", value: s.PeerPort, why: "PeerPort, forwarded on the router"},
		{key: "random_port", value: false, why: "the peer port is fixed: PeerPort"},
		{key: "max_connec_per_torrent", value: s.MaxConnsPerTorrent, why: "MaxConnsPerTorrent"},
		{key: "dht", value: s.DHT, why: "DHT"},
		{key: "save_path", value: filepath.Clean(s.DownloadDir), path: true, why: "DownloadDir is the default save path"},

		// The list of the phase plan.
		{key: "queueing_enabled", value: false, why: "vela queues the downloads; with qBittorrent's queue only 3 torrents would seed (nCore)"},
		{key: "upnp", value: false, why: "the peer port is forwarded by hand"},
		{key: "pex", value: true, why: "finds peers; off for private torrents anyway"},
		{key: "lsd", value: true, why: "finds peers on the LAN; off for private torrents anyway"},
		{key: "max_connec", value: maxConns, why: "nCore advises 50 to 100; each connection costs memory"},
		{key: "max_ratio_enabled", value: false, why: "the seed limits are vela's (5.4)"},
		{key: "max_seeding_time_enabled", value: false, why: "the seed limits are vela's (5.4)"},
		{key: "max_inactive_seeding_time_enabled", value: false, why: "the seed limits are vela's (5.4)"},
		{key: "temp_path_enabled", value: false, why: "the files stay in the save path that vela saved"},
		{key: "anonymous_mode", value: false, why: "the tracker must see which client it is"},
		{key: "web_ui_address", value: "127.0.0.1", why: "only vela on this machine reaches the WebUI"},
		{key: "scan_dirs", value: map[string]any{}, why: "the watched folder is vela's (5.6)"},
		{key: "scheduler_enabled", value: false, why: "the limits by the time of day are vela's (5.3)"},

		// Beyond the plan, for the current code.
		{key: "torrent_content_layout", value: "Original", why: "engine.File.Path and Remove follow the Original layout"},
		{key: "auto_tmm_enabled", value: false, why: "Automatic Torrent Management would move the files away from the saved path"},
		{key: "incomplete_files_ext", value: false, why: "the Completed check looks for the files by their own names"},
		{key: "use_unwanted_folder", value: false, why: "the skipped files stay under their own names, in case they are selected again"},
		{key: "bypass_local_auth", value: false, why: "no local process controls qBittorrent without logging in"},
		{key: "bypass_auth_subnet_whitelist_enabled", value: false, why: "no address controls qBittorrent without logging in"},
		{key: "web_ui_upnp", value: false, why: "the WebUI port must not be opened on the router"},
		{key: "add_stopped_enabled", value: false, why: "vela sends stopped with each torrent it adds"},
	}
}

// preferencesClient is the part of the qbt client that enforcePreferences
// uses.
type preferencesClient interface {
	Preferences(ctx context.Context) (map[string]json.RawMessage, error)
	SetPreferences(ctx context.Context, prefs map[string]any) error
}

// enforcePreferences sets the preferences of qBittorrent that differ from
// what vela needs, in one setPreferences call with only those keys, and logs
// each change with its old and new value. Then it reads the preferences
// again and warns about each one that still differs. A key qBittorrent does
// not report is not sent, with a warning. The error is that of reading or
// setting the preferences.
func enforcePreferences(ctx context.Context, c preferencesClient, s PreferenceSettings, logger *slog.Logger) error {
	current, err := c.Preferences(ctx)
	if err != nil {
		return fmt.Errorf("read qbittorrent preferences: %w", err)
	}
	want := preferences(s)
	changes := map[string]any{}
	for _, p := range want {
		raw, ok := current[p.key]
		if !ok {
			logger.Warn("qbittorrent does not report a preference vela needs; not set", "key", p.key, "want", p.value, "why", p.why)
			continue
		}
		if !p.equal(raw) {
			changes[p.key] = p.value
			logger.Info("setting qbittorrent preference", "key", p.key, "old", logged(p.key, raw), "new", p.value, "why", p.why)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if err := c.SetPreferences(ctx, changes); err != nil {
		return fmt.Errorf("set qbittorrent preferences: %w", err)
	}

	after, err := c.Preferences(ctx)
	if err != nil {
		return fmt.Errorf("read qbittorrent preferences after setting them: %w", err)
	}
	for _, p := range want {
		if _, changed := changes[p.key]; !changed {
			continue
		}
		if raw, ok := after[p.key]; !ok || !p.equal(raw) {
			logger.Warn("qbittorrent did not take a preference", "key", p.key, "want", p.value, "got", logged(p.key, raw), "why", p.why)
		}
	}
	return nil
}

// equal reports whether raw, a value of app/preferences, is the value vela
// needs. Both are compared as decoded JSON, so 100 and 100.0 are equal.
func (p preference) equal(raw json.RawMessage) bool {
	var got any
	if err := json.Unmarshal(raw, &got); err != nil {
		return false
	}
	want, err := normalize(p.value)
	if err != nil {
		return false
	}
	if p.path {
		gs, gok := got.(string)
		ws, wok := want.(string)
		return gok && wok && filepath.Clean(gs) == filepath.Clean(ws)
	}
	return reflect.DeepEqual(got, want)
}

// normalize turns v into what decoding its JSON gives: float64 for numbers,
// map[string]any for objects.
func normalize(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(data, &out)
	return out, err
}

// logged is a value of app/preferences as it goes in a log line: cut short,
// and hidden for a key that holds a password.
func logged(key string, raw json.RawMessage) string {
	if strings.Contains(key, "password") {
		return "(hidden)"
	}
	s := string(raw)
	if len(s) > maxLoggedValue {
		s = s[:maxLoggedValue] + "…"
	}
	return s
}
