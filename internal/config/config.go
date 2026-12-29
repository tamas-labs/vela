package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the zone of TimeZone, where the system has no zone files (DSM)

	"go.yaml.in/yaml/v4"

	"github.com/tamas-labs/vela/internal/schedule"
)

// Config is the daemon configuration. The YAML keys are the field names;
// config.schema.json in the repository root describes the same fields and
// must change together with this struct.
type Config struct {
	// ListenAddr is the host:port the REST API listens on.
	ListenAddr string `yaml:"ListenAddr"`
	// APIKey is the key that every API request but /health must send in the
	// X-API-Key header. Empty means the key generated at the first start and
	// kept in the database; see vela apikey show.
	APIKey string `yaml:"APIKey"`
	// DataDir holds the daemon's own state (database, piece completion).
	DataDir string `yaml:"DataDir"`
	// DownloadDir is the root that every download is saved under.
	DownloadDir string `yaml:"DownloadDir"`
	// LogLevel is one of debug, info, warn, error.
	LogLevel string `yaml:"LogLevel"`
	// LogFormat is text or json.
	LogFormat string `yaml:"LogFormat"`
	// LogFile is the file the daemon logs to, rotated by size; its directory
	// must exist. Empty means stderr.
	LogFile string `yaml:"LogFile"`
	// Engine is the torrent engine: qbittorrent or anacrolix.
	Engine string `yaml:"Engine"`
	// QBittorrent is how the qbittorrent engine reaches qBittorrent.
	QBittorrent QBittorrent `yaml:"QBittorrent"`
	// PeerPort is the TCP and UDP port of the BitTorrent protocol; forward
	// it on the router.
	PeerPort int `yaml:"PeerPort"`
	// MaxConnsPerTorrent limits the established peer connections of one
	// torrent. Each connection costs memory.
	MaxConnsPerTorrent int `yaml:"MaxConnsPerTorrent"`
	// DHT enables the distributed hash table for finding peers without a
	// tracker.
	DHT bool `yaml:"DHT"`
	// MaxActiveDownloads is how many torrents download at once, 1 to 20;
	// the rest wait in a queue. Seeding torrents do not count.
	MaxActiveDownloads int `yaml:"MaxActiveDownloads"`
	// DownloadRateLimit and UploadRateLimit limit the rates of all the
	// torrents together, in bytes per second; 0 is no limit.
	DownloadRateLimit int64 `yaml:"DownloadRateLimit"`
	UploadRateLimit   int64 `yaml:"UploadRateLimit"`
	// AltSpeed are the rate limits for given days and hours, in place of
	// DownloadRateLimit and UploadRateLimit.
	AltSpeed AltSpeed `yaml:"AltSpeed"`
	// TimeZone is the zone of the clock of AltSpeed, a name of the IANA
	// time zone database, e.g. Europe/Budapest.
	TimeZone string `yaml:"TimeZone"`
	// SeedRatioLimit pauses a seeding torrent once it has uploaded this
	// many times its size; 0 is no limit, otherwise at least 0.1.
	SeedRatioLimit float64 `yaml:"SeedRatioLimit"`
	// SeedTimeLimitMinutes pauses a seeding torrent this many minutes after
	// its download completed; 0 is no limit.
	SeedTimeLimitMinutes int `yaml:"SeedTimeLimitMinutes"`
	// WatchFolder adds the .torrent files copied anywhere under DownloadDir,
	// saving each torrent next to its file.
	WatchFolder WatchFolder `yaml:"WatchFolder"`
	// AutoRedownloadMissing downloads the missing files of a completed
	// torrent again on its own, checking the files at startup and every
	// hour.
	AutoRedownloadMissing bool `yaml:"AutoRedownloadMissing"`
	// MinFreeSpaceBytes pauses the downloads while the volume of
	// DownloadDir has less free space than this, in bytes; 0 is off.
	MinFreeSpaceBytes int64 `yaml:"MinFreeSpaceBytes"`
}

// The values of Engine.
const (
	// EngineQBittorrent drives a qBittorrent that runs on this machine as a
	// process of its own, over its WebAPI; see QBittorrent.
	EngineQBittorrent = "qbittorrent"
	// EngineAnacrolix is the anacrolix/torrent client, in the daemon itself.
	EngineAnacrolix = "anacrolix"
)

// QBittorrent is the address and the login of the WebUI of qBittorrent, for
// Engine qbittorrent. A section of Config: its YAML keys are under
// QBittorrent, and its VELA_ variables start with VELA_QBITTORRENT_.
type QBittorrent struct {
	// URL is the address of the WebUI: http and a loopback host, as the
	// password goes over it unencrypted.
	URL string `yaml:"URL"`
	// Username and Password are the login of the WebUI. Engine qbittorrent
	// needs both; see CheckEngine.
	Username string `yaml:"Username"`
	Password string `yaml:"Password"`
}

// DefaultMinFreeSpaceBytes is the default MinFreeSpaceBytes: 5 GiB.
const DefaultMinFreeSpaceBytes int64 = 5 << 30

// MinSeedRatioLimit is the lowest SeedRatioLimit but 0.
const MinSeedRatioLimit = 0.1

// AltSpeed are the alternative rate limits: on the days Days, from From
// up to To, they apply in place of the global ones. A section of Config: its
// YAML keys are under AltSpeed, and its VELA_ variables start with
// VELA_ALT_SPEED_.
type AltSpeed struct {
	// Enabled turns the alternative rate limits on.
	Enabled bool `yaml:"Enabled"`
	// DownloadRateLimit and UploadRateLimit limit the rates of all the
	// torrents together while they apply, in bytes per second; 0 is no limit.
	DownloadRateLimit int64 `yaml:"DownloadRateLimit"`
	UploadRateLimit   int64 `yaml:"UploadRateLimit"`
	// Days are the days of the week they apply on: mon, tue, wed, thu, fri,
	// sat, sun; at least one. In a VELA_ variable they are separated by
	// commas.
	Days []string `yaml:"Days"`
	// From and To are the times of day, as hh:mm on a 24-hour clock, that
	// they apply from and up to. A window past midnight (From after To)
	// belongs to the day it starts on; From equal to To is the whole day.
	From string `yaml:"From"`
	To   string `yaml:"To"`
}

// The values of WatchFolder.ProcessedAction.
const (
	// ProcessedKeep leaves a processed .torrent file as it is.
	ProcessedKeep = "keep"
	// ProcessedRename renames a processed .torrent file to .torrent.added,
	// or to .torrent.failed if it is not valid.
	ProcessedRename = "rename"
)

// MaxRescanIntervalHours is the largest WatchFolder.RescanIntervalHours: a
// week.
const MaxRescanIntervalHours = 168

// WatchFolder is the watch folder: the .torrent files copied anywhere under
// DownloadDir are added, each torrent saved in the folder of its file. A
// section of Config: its YAML keys are under WatchFolder, and its VELA_
// variables start with VELA_WATCH_FOLDER_.
type WatchFolder struct {
	// Enabled turns the watch folder on.
	Enabled bool `yaml:"Enabled"`
	// RescanIntervalHours is how often, in hours, the whole download root
	// is looked through for the files the watching missed, 0 to 168; 0 is
	// never. It is always looked through at startup.
	RescanIntervalHours int `yaml:"RescanIntervalHours"`
	// ProcessedAction is what happens to a processed file: keep or rename.
	ProcessedAction string `yaml:"ProcessedAction"`
}

// Defaults returns the configuration used when neither the file nor the
// environment sets a field. The paths are the NAS layout.
func Defaults() Config {
	return Config{
		ListenAddr:  ":8090",
		DataDir:     "/volume1/apps/vela/data",
		DownloadDir: "/volume1/downloads",
		LogLevel:    "info",
		LogFormat:   "text",

		Engine:      EngineQBittorrent,
		QBittorrent: QBittorrent{URL: "http://127.0.0.1:8081"},

		PeerPort:           51413,
		MaxConnsPerTorrent: 25,
		DHT:                true,
		MaxActiveDownloads: 3,

		AltSpeed: AltSpeed{
			Days: []string{"mon", "tue", "wed", "thu", "fri"},
			From: "08:00",
			To:   "23:00",
		},
		TimeZone: "Europe/Budapest",

		WatchFolder: WatchFolder{ProcessedAction: ProcessedKeep},

		MinFreeSpaceBytes: DefaultMinFreeSpaceBytes,
	}
}

// LookupEnvFunc looks up an environment variable, like os.LookupEnv.
type LookupEnvFunc func(key string) (string, bool)

// envVar ties an environment variable to the field it overrides. field is a
// *string, *int, *int64, *float64, *bool or *[]string; the last one is read
// as a list separated by commas.
type envVar struct {
	name  string
	field any
}

// envVars lists the environment variables that override the fields of c.
func envVars(c *Config) []envVar {
	return []envVar{
		{"VELA_LISTEN_ADDR", &c.ListenAddr},
		{"VELA_API_KEY", &c.APIKey},
		{"VELA_DATA_DIR", &c.DataDir},
		{"VELA_DOWNLOAD_DIR", &c.DownloadDir},
		{"VELA_LOG_LEVEL", &c.LogLevel},
		{"VELA_LOG_FORMAT", &c.LogFormat},
		{"VELA_LOG_FILE", &c.LogFile},
		{"VELA_ENGINE", &c.Engine},
		{"VELA_QBITTORRENT_URL", &c.QBittorrent.URL},
		{"VELA_QBITTORRENT_USERNAME", &c.QBittorrent.Username},
		{"VELA_QBITTORRENT_PASSWORD", &c.QBittorrent.Password},
		{"VELA_PEER_PORT", &c.PeerPort},
		{"VELA_MAX_CONNS_PER_TORRENT", &c.MaxConnsPerTorrent},
		{"VELA_DHT", &c.DHT},
		{"VELA_MAX_ACTIVE_DOWNLOADS", &c.MaxActiveDownloads},
		{"VELA_DOWNLOAD_RATE_LIMIT", &c.DownloadRateLimit},
		{"VELA_UPLOAD_RATE_LIMIT", &c.UploadRateLimit},
		{"VELA_ALT_SPEED_ENABLED", &c.AltSpeed.Enabled},
		{"VELA_ALT_SPEED_DOWNLOAD_RATE_LIMIT", &c.AltSpeed.DownloadRateLimit},
		{"VELA_ALT_SPEED_UPLOAD_RATE_LIMIT", &c.AltSpeed.UploadRateLimit},
		{"VELA_ALT_SPEED_DAYS", &c.AltSpeed.Days},
		{"VELA_ALT_SPEED_FROM", &c.AltSpeed.From},
		{"VELA_ALT_SPEED_TO", &c.AltSpeed.To},
		{"VELA_TIME_ZONE", &c.TimeZone},
		{"VELA_SEED_RATIO_LIMIT", &c.SeedRatioLimit},
		{"VELA_SEED_TIME_LIMIT_MINUTES", &c.SeedTimeLimitMinutes},
		{"VELA_WATCH_FOLDER_ENABLED", &c.WatchFolder.Enabled},
		{"VELA_WATCH_FOLDER_RESCAN_INTERVAL_HOURS", &c.WatchFolder.RescanIntervalHours},
		{"VELA_WATCH_FOLDER_PROCESSED_ACTION", &c.WatchFolder.ProcessedAction},
		{"VELA_AUTO_REDOWNLOAD_MISSING", &c.AutoRedownloadMissing},
		{"VELA_MIN_FREE_SPACE_BYTES", &c.MinFreeSpaceBytes},
	}
}

// set parses val into the field of v.
func (v envVar) set(val string) error {
	switch field := v.field.(type) {
	case *string:
		*field = val
	case *int:
		n, err := strconv.Atoi(val)
		if err != nil {
			return fmt.Errorf("%s %q is not an integer", v.name, val)
		}
		*field = n
	case *int64:
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return fmt.Errorf("%s %q is not an integer", v.name, val)
		}
		*field = n
	case *float64:
		f, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return fmt.Errorf("%s %q is not a number", v.name, val)
		}
		*field = f
	case *bool:
		b, err := strconv.ParseBool(val)
		if err != nil {
			return fmt.Errorf("%s %q is not a boolean, want true or false", v.name, val)
		}
		*field = b
	case *[]string:
		list := strings.Split(val, ",")
		for i := range list {
			list[i] = strings.TrimSpace(list[i])
		}
		*field = list
	default:
		return fmt.Errorf("%s: unsupported field type %T", v.name, v.field)
	}
	return nil
}

// Load builds the configuration: defaults, then the YAML file at path (if
// path is not empty), then the VELA_ environment variables. An environment
// variable that is set but empty is ignored. The result is validated, and the
// error lists every invalid value at once, from the environment and from the
// result; the directories are not touched, see EnsureDirs, and the login of the
// torrent engine may be missing, see CheckEngine.
func Load(path string, lookupEnv LookupEnvFunc) (Config, error) {
	cfg := Defaults()

	if path != "" {
		if err := loadFile(path, &cfg); err != nil {
			return Config{}, err
		}
	}

	// A variable that does not parse leaves its field as it was, so Validate
	// still checks the others.
	var errs []error
	for _, v := range envVars(&cfg) {
		if val, ok := lookupEnv(v.name); ok && val != "" {
			if err := v.set(val); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := errors.Join(append(errs, cfg.Validate())...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// loadFile reads one YAML document from path into cfg. Keys that are not
// fields of Config are an error, so typos do not pass silently.
func loadFile(path string, cfg *Config) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open config file: %w", err)
	}
	defer f.Close() //nolint:errcheck // read only: a close error loses nothing

	loader, err := yaml.NewLoader(f, yaml.WithKnownFields(), yaml.WithSingleDocument())
	if err != nil {
		return fmt.Errorf("read config file %s: %w", path, err)
	}
	if err := loader.Load(cfg); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("parse config file %s: %w", path, err)
	}
	return nil
}

// logLevels and logFormats list the accepted values, in the order the
// error messages show them.
func logLevels() []string  { return []string{"debug", "info", "warn", "error"} }
func logFormats() []string { return []string{"text", "json"} }

// Validate checks the values without touching the file system. It reports
// every invalid field at once.
func (c Config) Validate() error {
	var errs []error
	if err := validateListenAddr(c.ListenAddr); err != nil {
		errs = append(errs, err)
	}
	if err := validateAPIKey(c.APIKey); err != nil {
		errs = append(errs, err)
	}
	if c.DataDir == "" {
		errs = append(errs, errors.New("DataDir is empty"))
	}
	if c.DownloadDir == "" {
		errs = append(errs, errors.New("DownloadDir is empty"))
	}
	if !slices.Contains(logLevels(), c.LogLevel) {
		errs = append(errs, fmt.Errorf("LogLevel %q is invalid, want one of %s", c.LogLevel, strings.Join(logLevels(), ", ")))
	}
	if !slices.Contains(logFormats(), c.LogFormat) {
		errs = append(errs, fmt.Errorf("LogFormat %q is invalid, want one of %s", c.LogFormat, strings.Join(logFormats(), ", ")))
	}
	if c.Engine != EngineQBittorrent && c.Engine != EngineAnacrolix {
		errs = append(errs, fmt.Errorf("invalid Engine %q, want %s or %s", c.Engine, EngineQBittorrent, EngineAnacrolix))
	}
	if err := validateQBittorrentURL(c.QBittorrent.URL); err != nil {
		errs = append(errs, err)
	}
	if c.PeerPort < 1 || c.PeerPort > 65535 {
		errs = append(errs, fmt.Errorf("PeerPort %d is invalid, want 1-65535", c.PeerPort))
	}
	if c.MaxConnsPerTorrent < 1 {
		errs = append(errs, fmt.Errorf("MaxConnsPerTorrent %d is invalid, want at least 1", c.MaxConnsPerTorrent))
	}
	if c.MaxActiveDownloads < 1 || c.MaxActiveDownloads > 20 {
		errs = append(errs, fmt.Errorf("MaxActiveDownloads %d is invalid, want 1-20", c.MaxActiveDownloads))
	}
	if c.DownloadRateLimit < 0 {
		errs = append(errs, fmt.Errorf("DownloadRateLimit %d is invalid, want 0 (no limit) or more", c.DownloadRateLimit))
	}
	if c.UploadRateLimit < 0 {
		errs = append(errs, fmt.Errorf("UploadRateLimit %d is invalid, want 0 (no limit) or more", c.UploadRateLimit))
	}
	errs = append(errs, c.AltSpeed.validate())
	if c.TimeZone == "" {
		errs = append(errs, errors.New("TimeZone is empty, want a zone such as Europe/Budapest"))
	} else if _, err := time.LoadLocation(c.TimeZone); err != nil {
		errs = append(errs, fmt.Errorf("TimeZone %q is invalid, want a zone such as Europe/Budapest: %w", c.TimeZone, err))
	}
	if r := c.SeedRatioLimit; r != 0 && (!(r >= MinSeedRatioLimit) || math.IsInf(r, 1)) {
		errs = append(errs, fmt.Errorf("SeedRatioLimit %v is invalid, want 0 (no limit) or at least %v", r, MinSeedRatioLimit))
	}
	if c.SeedTimeLimitMinutes < 0 {
		errs = append(errs, fmt.Errorf("SeedTimeLimitMinutes %d is invalid, want 0 (no limit) or more", c.SeedTimeLimitMinutes))
	}
	errs = append(errs, c.WatchFolder.validate())
	if c.MinFreeSpaceBytes < 0 {
		errs = append(errs, fmt.Errorf("MinFreeSpaceBytes %d is invalid, want 0 (off) or more", c.MinFreeSpaceBytes))
	}
	return errors.Join(errs...)
}

// validate checks the section, with the field names under WatchFolder.
func (w WatchFolder) validate() error {
	var errs []error
	if w.RescanIntervalHours < 0 || w.RescanIntervalHours > MaxRescanIntervalHours {
		errs = append(errs, fmt.Errorf("WatchFolder.RescanIntervalHours %d is invalid, want 0 (never) to %d",
			w.RescanIntervalHours, MaxRescanIntervalHours))
	}
	if w.ProcessedAction != ProcessedKeep && w.ProcessedAction != ProcessedRename {
		errs = append(errs, fmt.Errorf("WatchFolder.ProcessedAction %q is invalid, want %s or %s",
			w.ProcessedAction, ProcessedKeep, ProcessedRename))
	}
	return errors.Join(errs...)
}

// validate checks the section, with the field names under AltSpeed.
func (a AltSpeed) validate() error {
	var errs []error
	if a.DownloadRateLimit < 0 {
		errs = append(errs, fmt.Errorf("AltSpeed.DownloadRateLimit %d is invalid, want 0 (no limit) or more", a.DownloadRateLimit))
	}
	if a.UploadRateLimit < 0 {
		errs = append(errs, fmt.Errorf("AltSpeed.UploadRateLimit %d is invalid, want 0 (no limit) or more", a.UploadRateLimit))
	}
	if _, err := schedule.ParseDays(a.Days); err != nil {
		errs = append(errs, fmt.Errorf("AltSpeed.Days is invalid: %w", err))
	}
	if _, err := schedule.ParseTimeOfDay(a.From); err != nil {
		errs = append(errs, fmt.Errorf("AltSpeed.From is invalid: %w", err))
	}
	if _, err := schedule.ParseTimeOfDay(a.To); err != nil {
		errs = append(errs, fmt.Errorf("AltSpeed.To is invalid: %w", err))
	}
	return errors.Join(errs...)
}

// Window returns the days and the times of day of the section. It expects
// a validated Config.
func (a AltSpeed) Window() (schedule.Window, error) {
	days, err := schedule.ParseDays(a.Days)
	if err != nil {
		return schedule.Window{}, fmt.Errorf("AltSpeed.Days: %w", err)
	}
	from, err := schedule.ParseTimeOfDay(a.From)
	if err != nil {
		return schedule.Window{}, fmt.Errorf("AltSpeed.From: %w", err)
	}
	to, err := schedule.ParseTimeOfDay(a.To)
	if err != nil {
		return schedule.Window{}, fmt.Errorf("AltSpeed.To: %w", err)
	}
	return schedule.Window{Days: days, From: from, To: to}, nil
}

// Location returns the zone of TimeZone. It expects a validated Config.
func (c Config) Location() (*time.Location, error) {
	loc, err := time.LoadLocation(c.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("TimeZone %q: %w", c.TimeZone, err)
	}
	return loc, nil
}

func validateListenAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("ListenAddr %q is invalid, want host:port: %w", addr, err)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("ListenAddr %q has an invalid port %q", addr, port)
	}
	return nil
}

// minAPIKeyLen is the shortest API key accepted from the configuration.
const minAPIKeyLen = 16

// validateAPIKey accepts an empty key (one is generated) or one of at least
// minAPIKeyLen visible ASCII characters, which an HTTP header carries as it
// is. The error does not show the key: it would end up in a log.
func validateAPIKey(key string) error {
	if key == "" {
		return nil
	}
	if len(key) < minAPIKeyLen {
		return fmt.Errorf("APIKey is too short, want at least %d characters", minAPIKeyLen)
	}
	for _, c := range []byte(key) {
		if c < '!' || c > '~' {
			return errors.New("APIKey has a character other than visible ASCII (no spaces)")
		}
	}
	return nil
}

// validateQBittorrentURL accepts http://host:port, with a loopback host. The
// error shows the address only if it cannot hold a password.
func validateQBittorrentURL(address string) error {
	const want = "want http://127.0.0.1:port: http, a loopback host, and nothing after the port"
	if strings.Contains(address, "@") {
		return fmt.Errorf("QBittorrent.URL is invalid: it has a user name or a password, which go in QBittorrent.Username and QBittorrent.Password; %s", want)
	}
	invalid := fmt.Errorf("QBittorrent.URL %q is invalid, %s", address, want)
	host, ok := strings.CutPrefix(address, "http://")
	if !ok {
		return invalid
	}
	host = strings.TrimSuffix(host, "/")
	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.HasSuffix(host, "]") {
		if n, err := strconv.ParseUint(host[i+1:], 10, 16); err != nil || n == 0 {
			return invalid
		}
		host = host[:i]
	}
	if host == "localhost" || host == "[::1]" {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err != nil || !ip.Is4() || !ip.IsLoopback() {
		return invalid
	}
	return nil
}

// CheckEngine checks that what the torrent engine needs is set: Engine
// qbittorrent needs the login of qBittorrent. It is not part of Load, so that
// the commands that do not use the engine work without it.
func (c Config) CheckEngine() error {
	if c.Engine != EngineQBittorrent {
		return nil
	}
	var errs []error
	if c.QBittorrent.Username == "" {
		errs = append(errs, errors.New("QBittorrent.Username is empty, Engine qbittorrent needs it"))
	}
	if c.QBittorrent.Password == "" {
		errs = append(errs, errors.New("QBittorrent.Password is empty, Engine qbittorrent needs it"))
	}
	return errors.Join(errs...)
}

// SlogLevel returns LogLevel as a slog.Level. It expects a validated Config
// and falls back to info.
func (c Config) SlogLevel() slog.Level {
	switch c.LogLevel {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// NewLogger returns a logger that writes to w at LogLevel, in LogFormat. It
// expects a validated Config and falls back to text.
func (c Config) NewLogger(w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: c.SlogLevel()}
	if c.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// EnsureDirs prepares the directories at startup. It creates DataDir if it
// is missing. DownloadDir must already exist: on the NAS it is a shared
// folder, and creating it would hide a missing or unmounted volume by writing
// to the system disk. Both must be writable.
func (c Config) EnsureDirs() error {
	var errs []error
	if err := os.MkdirAll(c.DataDir, 0o750); err != nil {
		errs = append(errs, fmt.Errorf("DataDir: create %s: %w", c.DataDir, err))
	} else if err := checkWritable(c.DataDir); err != nil {
		errs = append(errs, fmt.Errorf("DataDir: %w", err))
	}
	if err := checkDownloadDir(c.DownloadDir); err != nil {
		errs = append(errs, fmt.Errorf("DownloadDir: %w", err))
	}
	return errors.Join(errs...)
}

// checkDownloadDir checks that dir exists, is a directory and is writable.
func checkDownloadDir(dir string) error {
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s does not exist; create it (on the NAS: a shared folder in DSM) or set VELA_DOWNLOAD_DIR", dir)
	case err != nil:
		return fmt.Errorf("check %s: %w", dir, err)
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	}
	return checkWritable(dir)
}

// checkWritable creates and removes a file in dir.
func checkWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".vela-write-check-*")
	if err != nil {
		return fmt.Errorf("%s is not writable: %w", dir, err)
	}
	name := f.Name()
	closeErr := f.Close()
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("remove write check file: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("%s is not writable: %w", dir, closeErr)
	}
	return nil
}

// redacted tells only whether a secret is set.
func redacted(secret string) string {
	if secret == "" {
		return "unset"
	}
	return "set"
}

// LogValue logs the section, with the password redacted.
func (q QBittorrent) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("URL", q.URL),
		slog.String("Username", q.Username),
		slog.String("Password", redacted(q.Password)),
	)
}

// LogValue logs the configuration as a group. Secrets are redacted: of the
// API key and the password of qBittorrent it tells only whether they are set.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("ListenAddr", c.ListenAddr),
		slog.String("APIKey", redacted(c.APIKey)),
		slog.String("DataDir", c.DataDir),
		slog.String("DownloadDir", c.DownloadDir),
		slog.String("LogLevel", c.LogLevel),
		slog.String("LogFormat", c.LogFormat),
		slog.String("LogFile", c.LogFile),
		slog.String("Engine", c.Engine),
		slog.Attr{Key: "QBittorrent", Value: c.QBittorrent.LogValue()},
		slog.Int("PeerPort", c.PeerPort),
		slog.Int("MaxConnsPerTorrent", c.MaxConnsPerTorrent),
		slog.Bool("DHT", c.DHT),
		slog.Int("MaxActiveDownloads", c.MaxActiveDownloads),
		slog.Int64("DownloadRateLimit", c.DownloadRateLimit),
		slog.Int64("UploadRateLimit", c.UploadRateLimit),
		slog.Group("AltSpeed",
			slog.Bool("Enabled", c.AltSpeed.Enabled),
			slog.Int64("DownloadRateLimit", c.AltSpeed.DownloadRateLimit),
			slog.Int64("UploadRateLimit", c.AltSpeed.UploadRateLimit),
			slog.String("Days", strings.Join(c.AltSpeed.Days, ",")),
			slog.String("From", c.AltSpeed.From),
			slog.String("To", c.AltSpeed.To),
		),
		slog.String("TimeZone", c.TimeZone),
		slog.Float64("SeedRatioLimit", c.SeedRatioLimit),
		slog.Int("SeedTimeLimitMinutes", c.SeedTimeLimitMinutes),
		slog.Group("WatchFolder",
			slog.Bool("Enabled", c.WatchFolder.Enabled),
			slog.Int("RescanIntervalHours", c.WatchFolder.RescanIntervalHours),
			slog.String("ProcessedAction", c.WatchFolder.ProcessedAction),
		),
		slog.Bool("AutoRedownloadMissing", c.AutoRedownloadMissing),
		slog.Int64("MinFreeSpaceBytes", c.MinFreeSpaceBytes),
	)
}
