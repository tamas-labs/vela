package config

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// env returns a LookupEnvFunc backed by a map.
func env(vars map[string]string) LookupEnvFunc {
	return func(key string) (string, bool) {
		v, ok := vars[key]
		return v, ok
	}
}

// writeFile writes content to a file in a temporary directory and returns its path.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDefaults(t *testing.T) {
	got, err := Load("", env(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if want := Defaults(); !reflect.DeepEqual(got, want) {
		t.Errorf("Load() = %+v, want the defaults %+v", got, want)
	}
}

func TestLoadPrecedence(t *testing.T) {
	path := writeFile(t, `
ListenAddr: "127.0.0.1:9000"
LogLevel: debug
LogFormat: json
LogFile: /srv/logs/vela.log
Engine: anacrolix
QBittorrent:
  URL: http://localhost:9091
  Username: admin
  Password: file-password
MaxConnsPerTorrent: 40
DownloadRateLimit: 2000
AltSpeed:
  Enabled: true
  DownloadRateLimit: 500
  Days: [sat, sun]
  From: "22:00"
SeedTimeLimitMinutes: 1440
WatchFolder:
  Enabled: true
  ProcessedAction: rename
MinFreeSpaceBytes: 0
`)
	got, err := Load(path, env(map[string]string{
		"VELA_LOG_LEVEL":                          "warn",
		"VELA_DOWNLOAD_DIR":                       "/srv/downloads",
		"VELA_LOG_FORMAT":                         "", // set but empty: ignored
		"VELA_UNKNOWN":                            "x",
		"VELA_ENGINE":                             "qbittorrent",
		"VELA_QBITTORRENT_PASSWORD":               "env-password",
		"VELA_PEER_PORT":                          "6881",
		"VELA_MAX_CONNS_PER_TORRENT":              "10",
		"VELA_MAX_ACTIVE_DOWNLOADS":               "5",
		"VELA_UPLOAD_RATE_LIMIT":                  "1048576",
		"VELA_DHT":                                "false",
		"VELA_API_KEY":                            "env-key-0123456789",
		"VELA_ALT_SPEED_UPLOAD_RATE_LIMIT":        "300",
		"VELA_ALT_SPEED_DAYS":                     "fri, sat",
		"VELA_ALT_SPEED_TO":                       "06:00",
		"VELA_TIME_ZONE":                          "UTC",
		"VELA_SEED_RATIO_LIMIT":                   "1.5",
		"VELA_WATCH_FOLDER_RESCAN_INTERVAL_HOURS": "24",
		"VELA_WATCH_FOLDER_PROCESSED_ACTION":      "keep",
		"VELA_AUTO_REDOWNLOAD_MISSING":            "true",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := Config{
		ListenAddr:  "127.0.0.1:9000",     // file over default
		APIKey:      "env-key-0123456789", // env over default
		DataDir:     Defaults().DataDir,   // default
		DownloadDir: "/srv/downloads",     // env over default
		LogLevel:    "warn",               // env over file
		LogFormat:   "json",               // empty env leaves the file value
		LogFile:     "/srv/logs/vela.log", // file over default

		Engine: "qbittorrent", // env over file
		QBittorrent: QBittorrent{
			URL:      "http://localhost:9091", // file over default
			Username: "admin",                 // file over default
			Password: "env-password",          // env over file
		},

		PeerPort:           6881,    // env over default
		MaxConnsPerTorrent: 10,      // env over file
		DHT:                false,   // env over default
		MaxActiveDownloads: 5,       // env over default
		DownloadRateLimit:  2000,    // file over default
		UploadRateLimit:    1 << 20, // env over default
		AltSpeed: AltSpeed{
			Enabled:           true,                   // file over default
			DownloadRateLimit: 500,                    // file over default
			UploadRateLimit:   300,                    // env over default
			Days:              []string{"fri", "sat"}, // env over file, trimmed
			From:              "22:00",                // file over default
			To:                "06:00",                // env over default
		},
		TimeZone:             "UTC", // env over default
		SeedRatioLimit:       1.5,   // env over default
		SeedTimeLimitMinutes: 1440,  // file over default
		WatchFolder: WatchFolder{
			Enabled:             true,   // file over default
			RescanIntervalHours: 24,     // env over default
			ProcessedAction:     "keep", // env over file
		},
		AutoRedownloadMissing: true, // env over default
		MinFreeSpaceBytes:     0,    // file over default: 0 is off, not unset
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() =\n %+v, want\n %+v", got, want)
	}
}

func TestLoadEmptyFile(t *testing.T) {
	for name, content := range map[string]string{
		"empty":         "",
		"only comments": "# nothing set\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Load(writeFile(t, content), env(nil))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if want := Defaults(); !reflect.DeepEqual(got, want) {
				t.Errorf("Load() = %+v, want the defaults %+v", got, want)
			}
		})
	}
}

func TestLoadInvalid(t *testing.T) {
	tests := []struct {
		name    string
		file    string // YAML content; no file if empty
		env     map[string]string
		wantErr []string // substrings of the error message
	}{
		{
			name:    "unknown key",
			file:    "LogLevl: debug\n",
			wantErr: []string{"parse config file", "LogLevl"},
		},
		{
			name:    "wrong type",
			file:    "ListenAddr: [8090]\n",
			wantErr: []string{"parse config file"},
		},
		{
			name:    "broken YAML",
			file:    "LogLevel: [debug\n",
			wantErr: []string{"parse config file"},
		},
		{
			name:    "invalid LogLevel in the file",
			file:    "LogLevel: verbose\n",
			wantErr: []string{`LogLevel "verbose" is invalid`, "debug, info, warn, error"},
		},
		{
			name:    "invalid LogFormat in the env",
			env:     map[string]string{"VELA_LOG_FORMAT": "xml"},
			wantErr: []string{`LogFormat "xml" is invalid`, "text, json"},
		},
		{
			name:    "env overrides a valid file value with an invalid one",
			file:    "LogLevel: debug\n",
			env:     map[string]string{"VELA_LOG_LEVEL": "DEBUG"},
			wantErr: []string{`LogLevel "DEBUG" is invalid`},
		},
		{
			name:    "ListenAddr without port",
			env:     map[string]string{"VELA_LISTEN_ADDR": "localhost"},
			wantErr: []string{`ListenAddr "localhost" is invalid`},
		},
		{
			name:    "ListenAddr with a bad port",
			env:     map[string]string{"VELA_LISTEN_ADDR": ":70000"},
			wantErr: []string{`ListenAddr ":70000" has an invalid port`},
		},
		{
			name:    "empty directories",
			file:    "DataDir: \"\"\nDownloadDir: \"\"\n",
			wantErr: []string{"DataDir is empty", "DownloadDir is empty"},
		},
		{
			name:    "PeerPort out of range",
			file:    "PeerPort: 0\n",
			wantErr: []string{"PeerPort 0 is invalid, want 1-65535"},
		},
		{
			name:    "PeerPort too large in the env",
			env:     map[string]string{"VELA_PEER_PORT": "65536"},
			wantErr: []string{"PeerPort 65536 is invalid"},
		},
		{
			name:    "MaxConnsPerTorrent below 1",
			file:    "MaxConnsPerTorrent: 0\n",
			wantErr: []string{"MaxConnsPerTorrent 0 is invalid, want at least 1"},
		},
		{
			name:    "MaxActiveDownloads below 1",
			file:    "MaxActiveDownloads: 0\n",
			wantErr: []string{"MaxActiveDownloads 0 is invalid, want 1-20"},
		},
		{
			name:    "MaxActiveDownloads above 20",
			env:     map[string]string{"VELA_MAX_ACTIVE_DOWNLOADS": "21"},
			wantErr: []string{"MaxActiveDownloads 21 is invalid, want 1-20"},
		},
		{
			name:    "DownloadRateLimit negative",
			file:    "DownloadRateLimit: -1\n",
			wantErr: []string{"DownloadRateLimit -1 is invalid, want 0 (no limit) or more"},
		},
		{
			name:    "UploadRateLimit negative",
			env:     map[string]string{"VELA_UPLOAD_RATE_LIMIT": "-5"},
			wantErr: []string{"UploadRateLimit -5 is invalid, want 0 (no limit) or more"},
		},
		{
			name:    "AltSpeed limits negative",
			file:    "AltSpeed:\n  DownloadRateLimit: -1\n",
			env:     map[string]string{"VELA_ALT_SPEED_UPLOAD_RATE_LIMIT": "-2"},
			wantErr: []string{"AltSpeed.DownloadRateLimit -1 is invalid", "AltSpeed.UploadRateLimit -2 is invalid"},
		},
		{
			name:    "AltSpeed without days",
			file:    "AltSpeed:\n  Days: []\n",
			wantErr: []string{"AltSpeed.Days is invalid: no day given"},
		},
		{
			name:    "AltSpeed with an unknown day in the env",
			env:     map[string]string{"VELA_ALT_SPEED_DAYS": "mon,funday"},
			wantErr: []string{`AltSpeed.Days is invalid: "funday" is not a day`},
		},
		{
			name:    "AltSpeed times invalid",
			file:    "AltSpeed:\n  From: \"8:00\"\n  To: \"24:00\"\n",
			wantErr: []string{`AltSpeed.From is invalid: "8:00"`, `AltSpeed.To is invalid: "24:00"`},
		},
		{
			name:    "AltSpeed unknown key",
			file:    "AltSpeed:\n  Enable: true\n",
			wantErr: []string{"parse config file", "Enable"},
		},
		{
			name:    "TimeZone unknown",
			env:     map[string]string{"VELA_TIME_ZONE": "Europe/Atlantis"},
			wantErr: []string{`TimeZone "Europe/Atlantis" is invalid`},
		},
		{
			name:    "TimeZone empty",
			file:    "TimeZone: \"\"\n",
			wantErr: []string{"TimeZone is empty"},
		},
		{
			name:    "SeedRatioLimit below the lowest",
			file:    "SeedRatioLimit: 0.05\n",
			wantErr: []string{"SeedRatioLimit 0.05 is invalid, want 0 (no limit) or at least 0.1"},
		},
		{
			name:    "SeedRatioLimit negative in the env",
			env:     map[string]string{"VELA_SEED_RATIO_LIMIT": "-1"},
			wantErr: []string{"SeedRatioLimit -1 is invalid"},
		},
		{
			name:    "SeedRatioLimit infinite",
			file:    "SeedRatioLimit: .inf\n",
			wantErr: []string{"SeedRatioLimit +Inf is invalid"},
		},
		{
			name:    "SeedRatioLimit not a number",
			env:     map[string]string{"VELA_SEED_RATIO_LIMIT": "NaN"},
			wantErr: []string{"SeedRatioLimit NaN is invalid"},
		},
		{
			name:    "SeedTimeLimitMinutes negative",
			file:    "SeedTimeLimitMinutes: -1\n",
			wantErr: []string{"SeedTimeLimitMinutes -1 is invalid, want 0 (no limit) or more"},
		},
		{
			name:    "MinFreeSpaceBytes negative",
			env:     map[string]string{"VELA_MIN_FREE_SPACE_BYTES": "-1"},
			wantErr: []string{"MinFreeSpaceBytes -1 is invalid, want 0 (off) or more"},
		},
		{
			name:    "WatchFolder.RescanIntervalHours negative",
			file:    "WatchFolder:\n  RescanIntervalHours: -1\n",
			wantErr: []string{"WatchFolder.RescanIntervalHours -1 is invalid, want 0 (never) to 168"},
		},
		{
			name:    "WatchFolder.RescanIntervalHours over a week",
			env:     map[string]string{"VELA_WATCH_FOLDER_RESCAN_INTERVAL_HOURS": "169"},
			wantErr: []string{"WatchFolder.RescanIntervalHours 169 is invalid"},
		},
		{
			name:    "WatchFolder.ProcessedAction unknown",
			env:     map[string]string{"VELA_WATCH_FOLDER_PROCESSED_ACTION": "delete"},
			wantErr: []string{`WatchFolder.ProcessedAction "delete" is invalid, want keep or rename`},
		},
		{
			name:    "WatchFolder.Enabled not a boolean",
			env:     map[string]string{"VELA_WATCH_FOLDER_ENABLED": "yes"},
			wantErr: []string{`VELA_WATCH_FOLDER_ENABLED "yes" is not a boolean`},
		},
		{
			name:    "AutoRedownloadMissing not a boolean",
			file:    "AutoRedownloadMissing: sometimes\n",
			wantErr: []string{"AutoRedownloadMissing"},
		},
		{
			name:    "APIKey too short",
			env:     map[string]string{"VELA_API_KEY": "short-key"},
			wantErr: []string{"APIKey is too short, want at least 16 characters"},
		},
		{
			name:    "APIKey with a space",
			file:    "APIKey: \"with a space 0123456789\"\n",
			wantErr: []string{"APIKey has a character other than visible ASCII"},
		},
		{
			name:    "Engine unknown",
			file:    "Engine: transmission\n",
			wantErr: []string{`invalid Engine "transmission", want qbittorrent or anacrolix`},
		},
		{
			name:    "QBittorrent.URL of another machine",
			env:     map[string]string{"VELA_QBITTORRENT_URL": "http://nas.local:8081"},
			wantErr: []string{`QBittorrent.URL "http://nas.local:8081" is invalid, want http://127.0.0.1:port`},
		},
		{
			name:    "QBittorrent unknown key",
			file:    "QBittorrent:\n  User: admin\n",
			wantErr: []string{"parse config file", "User"},
		},
		{
			name:    "DHT is not a boolean in the file",
			file:    "DHT: maybe\n",
			wantErr: []string{"parse config file"},
		},
		{
			name: "env values that do not parse",
			env: map[string]string{
				"VELA_PEER_PORT":             "http",
				"VELA_MAX_CONNS_PER_TORRENT": "1.5",
				"VELA_DHT":                   "on",
				"VELA_DOWNLOAD_RATE_LIMIT":   "1MB",
				"VELA_SEED_RATIO_LIMIT":      "two",
			},
			wantErr: []string{
				`VELA_PEER_PORT "http" is not an integer`,
				`VELA_MAX_CONNS_PER_TORRENT "1.5" is not an integer`,
				`VELA_DOWNLOAD_RATE_LIMIT "1MB" is not an integer`,
				`VELA_DHT "on" is not a boolean`,
				`VELA_SEED_RATIO_LIMIT "two" is not a number`,
			},
		},
		{
			name: "every invalid field is reported",
			env: map[string]string{
				"VELA_LISTEN_ADDR":           "nope",
				"VELA_LOG_LEVEL":             "loud",
				"VELA_LOG_FORMAT":            "xml",
				"VELA_PEER_PORT":             "-1",
				"VELA_MAX_CONNS_PER_TORRENT": "0",
			},
			wantErr: []string{"ListenAddr", "LogLevel", "LogFormat", "PeerPort", "MaxConnsPerTorrent"},
		},
		{
			name: "env and validation errors together",
			env: map[string]string{
				"VELA_PEER_PORT": "abc",
				"VELA_LOG_LEVEL": "loud",
			},
			wantErr: []string{`VELA_PEER_PORT "abc" is not an integer`, `LogLevel "loud" is invalid`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := ""
			if tt.file != "" {
				path = writeFile(t, tt.file)
			}
			_, err := Load(path, env(tt.env))
			if err == nil {
				t.Fatal("Load() error = nil, want an error")
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Load() error = %q, want it to contain %q", err, want)
				}
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.yaml")
	_, err := Load(path, env(nil))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load() error = %v, want a not-exist error", err)
	}
	if !strings.Contains(err.Error(), "missing.yaml") {
		t.Errorf("Load() error = %q, want it to name the file", err)
	}
}

func TestEnsureDirs(t *testing.T) {
	root := t.TempDir()
	cfg := Defaults()
	cfg.DataDir = filepath.Join(root, "a", "data")
	cfg.DownloadDir = filepath.Join(root, "downloads")
	if err := os.Mkdir(cfg.DownloadDir, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs() error = %v", err)
	}
	for _, dir := range []string{cfg.DataDir, cfg.DownloadDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("directory %s: %v", dir, err)
		}
		if len(entries) != 0 {
			t.Errorf("directory %s has %d entries after the write check, want none", dir, len(entries))
		}
	}

	// A second call on existing directories succeeds as well.
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs() on existing directories error = %v", err)
	}
}

func TestEnsureDirsInvalid(t *testing.T) {
	root := t.TempDir()

	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(root, "read-only")
	if err := os.Mkdir(readOnly, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })
	missing := filepath.Join(root, "missing")

	tests := []struct {
		name        string
		dataDir     string
		downloadDir string
		want        string
		skipRoot    bool // root can write to a read-only directory
	}{
		{
			name:        "DataDir parent is a file",
			dataDir:     filepath.Join(file, "data"),
			downloadDir: root,
			want:        "DataDir: create " + filepath.Join(file, "data"),
		},
		{
			name:        "DataDir read-only",
			dataDir:     readOnly,
			downloadDir: root,
			want:        "DataDir: " + readOnly + " is not writable",
			skipRoot:    true,
		},
		{
			name:        "DownloadDir missing",
			dataDir:     filepath.Join(root, "data"),
			downloadDir: missing,
			want:        "DownloadDir: " + missing + " does not exist; create it",
		},
		{
			name:        "DownloadDir is a file",
			dataDir:     filepath.Join(root, "data"),
			downloadDir: file,
			want:        "DownloadDir: " + file + " is not a directory",
		},
		{
			name:        "DownloadDir read-only",
			dataDir:     filepath.Join(root, "data"),
			downloadDir: readOnly,
			want:        "DownloadDir: " + readOnly + " is not writable",
			skipRoot:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipRoot && os.Geteuid() == 0 {
				t.Skip("root can write to a read-only directory")
			}
			cfg := Defaults()
			cfg.DataDir, cfg.DownloadDir = tt.dataDir, tt.downloadDir
			err := cfg.EnsureDirs()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("EnsureDirs() error = %v, want one containing %q", err, tt.want)
			}
		})
	}

	// A missing DownloadDir is reported, not created.
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing DownloadDir after EnsureDirs: Stat error = %v, want ErrNotExist", err)
	}
}

func TestSlogLevel(t *testing.T) {
	for level, want := range map[string]string{
		"debug": "DEBUG",
		"info":  "INFO",
		"warn":  "WARN",
		"error": "ERROR",
	} {
		cfg := Config{LogLevel: level}
		if got := cfg.SlogLevel().String(); got != want {
			t.Errorf("SlogLevel() for %q = %s, want %s", level, got, want)
		}
	}
}

func TestNewLogger(t *testing.T) {
	for _, tt := range []struct {
		format string
		want   string // the start of the debug-free output
	}{
		{"text", "time="},
		{"json", `{"time":`},
	} {
		t.Run(tt.format, func(t *testing.T) {
			var buf strings.Builder
			cfg := Config{LogLevel: "warn", LogFormat: tt.format}
			logger := cfg.NewLogger(&buf)
			logger.Info("left out")
			logger.Warn("kept", "k", "v")
			out := buf.String()
			if !strings.HasPrefix(out, tt.want) || strings.Count(out, "\n") != 1 {
				t.Errorf("output = %q, want one %s line", out, tt.format)
			}
			if strings.Contains(out, "left out") || !strings.Contains(out, "kept") {
				t.Errorf("output = %q, want only the warning", out)
			}
		})
	}
}

// configField is a field of Config with a value of its own: a field of
// Config itself, or one of a section of it (a struct field, e.g. AltSpeed).
type configField struct {
	// path are the names of the fields from Config, e.g. [AltSpeed From].
	path []string
	// keys are their YAML keys.
	keys []string
	// index finds the field with reflect.Value.FieldByIndex.
	index []int
}

// name is the field as the error messages and the log line name it, e.g.
// AltSpeed.From.
func (f configField) name() string { return strings.Join(f.path, ".") }

// configFields returns the fields of Config in declaration order, those of a
// section in its place.
func configFields() []configField {
	return structFields(reflect.TypeFor[Config](), nil, nil, nil)
}

func structFields(typ reflect.Type, path, keys []string, index []int) []configField {
	var fields []configField
	for i := range typ.NumField() {
		f := typ.Field(i)
		p := append(slices.Clone(path), f.Name)
		k := append(slices.Clone(keys), f.Tag.Get("yaml"))
		idx := append(slices.Clone(index), i)
		if f.Type.Kind() == reflect.Struct {
			fields = append(fields, structFields(f.Type, p, k, idx)...)
			continue
		}
		fields = append(fields, configField{path: p, keys: k, index: idx})
	}
	return fields
}

// envName is the VELA_ variable of a field: VELA_ and the names on its path
// in upper snake case, e.g. VELA_ALT_SPEED_FROM.
func envName(path []string) string {
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = upperSnake(p)
	}
	return "VELA_" + strings.Join(parts, "_")
}

// TestEveryFieldHasEnvVar keeps envVars in step with Config: every field has
// exactly one VELA_ variable named after it.
func TestEveryFieldHasEnvVar(t *testing.T) {
	var cfg Config
	vars := envVars(&cfg)
	byField := make(map[any]string, len(vars))
	for _, v := range vars {
		byField[v.field] = v.name
	}

	fields := configFields()
	if len(vars) != len(fields) {
		t.Errorf("envVars has %d entries, Config has %d fields", len(vars), len(fields))
	}
	val := reflect.ValueOf(&cfg).Elem()
	for _, f := range fields {
		name, ok := byField[val.FieldByIndex(f.index).Addr().Interface()]
		if !ok {
			t.Errorf("field %s has no environment variable", f.name())
			continue
		}
		if want := envName(f.path); name != want {
			t.Errorf("field %s: environment variable %s, want %s", f.name(), name, want)
		}
	}
}

// upperSnake turns ListenAddr into LISTEN_ADDR, keeps an acronym such as DHT
// together, and ends one before the next word: APIKey is API_KEY. QBittorrent
// is one word.
func upperSnake(s string) string {
	s = strings.ReplaceAll(s, "QBittorrent", "Qbittorrent")
	isUpper := func(c byte) bool { return c >= 'A' && c <= 'Z' }
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if i > 0 && isUpper(c) {
			prevLower := !isUpper(s[i-1])
			acronymEnd := isUpper(s[i-1]) && i+1 < len(s) && !isUpper(s[i+1])
			if prevLower || acronymEnd {
				b.WriteByte('_')
			}
		}
		b.WriteByte(c)
	}
	return strings.ToUpper(b.String())
}

func TestUpperSnake(t *testing.T) {
	for in, want := range map[string]string{
		"ListenAddr":         "LISTEN_ADDR",
		"MaxConnsPerTorrent": "MAX_CONNS_PER_TORRENT",
		"DHT":                "DHT",
		"APIKey":             "API_KEY",
		"PeerPort":           "PEER_PORT",
		"AltSpeed":           "ALT_SPEED",
		"TimeZone":           "TIME_ZONE",
		"QBittorrent":        "QBITTORRENT",
	} {
		if got := upperSnake(in); got != want {
			t.Errorf("upperSnake(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestEnvVarTypes makes sure every field type that envVars uses can be set.
func TestEnvVarTypes(t *testing.T) {
	var cfg Config
	for _, v := range envVars(&cfg) {
		var val string
		switch v.field.(type) {
		case *int, *int64, *float64:
			val = "1"
		case *bool:
			val = "true"
		case *[]string:
			val = "a,b"
		default:
			val = "x"
		}
		if err := v.set(val); err != nil {
			t.Errorf("%s: set(%q) error = %v", v.name, val, err)
		}
	}
}

// TestLogValueHasEveryField makes sure a new field shows up in the startup
// log line, a field of a section in a group of its name.
func TestLogValueHasEveryField(t *testing.T) {
	var keys []string
	var walk func(prefix string, attrs []slog.Attr)
	walk = func(prefix string, attrs []slog.Attr) {
		for _, a := range attrs {
			if a.Value.Kind() == slog.KindGroup {
				walk(prefix+a.Key+".", a.Value.Group())
				continue
			}
			keys = append(keys, prefix+a.Key)
		}
	}
	walk("", Defaults().LogValue().Group())
	fields := configFields()
	if len(keys) != len(fields) {
		t.Fatalf("LogValue has %d attributes, Config has %d fields", len(keys), len(fields))
	}
	for i, f := range fields {
		if keys[i] != f.name() {
			t.Errorf("attribute %d is %s, want %s", i, keys[i], f.name())
		}
	}
}

// TestLogValueSection checks how the line shows the fields of a section.
func TestLogValueSection(t *testing.T) {
	var buf strings.Builder
	cfg := Defaults()
	cfg.NewLogger(&buf).Info("starting", "config", cfg)
	for _, want := range []string{"config.AltSpeed.Enabled=false", "config.AltSpeed.Days=mon,tue,wed,thu,fri", "config.AltSpeed.From=08:00", "config.TimeZone=Europe/Budapest", "config.WatchFolder.Enabled=false", "config.WatchFolder.RescanIntervalHours=0", "config.WatchFolder.ProcessedAction=keep", "config.Engine=qbittorrent", "config.QBittorrent.URL=http://127.0.0.1:8081"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log line %q, want %s", buf.String(), want)
		}
	}
}

func TestAltSpeedWindow(t *testing.T) {
	w, err := Defaults().AltSpeed.Window()
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Days.String(); got != "mon,tue,wed,thu,fri" || w.From.String() != "08:00" || w.To.String() != "23:00" {
		t.Errorf("Window() = %s %s-%s, want the defaults", got, w.From, w.To)
	}
	for _, change := range []func(*AltSpeed){
		func(a *AltSpeed) { a.Days = nil },
		func(a *AltSpeed) { a.From = "8" },
		func(a *AltSpeed) { a.To = "" },
	} {
		a := Defaults().AltSpeed
		change(&a)
		if _, err := a.Window(); err == nil {
			t.Errorf("Window() of %+v: error = nil, want an error", a)
		}
	}
}

func TestLocation(t *testing.T) {
	loc, err := Defaults().Location()
	if err != nil || loc.String() != "Europe/Budapest" {
		t.Errorf("Location() = %v, %v, want Europe/Budapest", loc, err)
	}
	cfg := Defaults()
	cfg.TimeZone = "Nowhere/Nothing"
	if _, err := cfg.Location(); err == nil {
		t.Error("Location() of an unknown zone: error = nil, want an error")
	}
}

// TestLogValueHidesAPIKey checks that the startup line tells only whether the
// API key is set, and that a validation error does not show it either.
func TestLogValueHidesAPIKey(t *testing.T) {
	const key = "secret-key-0123456789"
	for _, tc := range []struct {
		key, want string
	}{
		{"", "unset"},
		{key, "set"},
	} {
		cfg := Defaults()
		cfg.APIKey = tc.key
		var buf strings.Builder
		cfg.NewLogger(&buf).Info("starting", "config", cfg)
		if !strings.Contains(buf.String(), "config.APIKey="+tc.want) {
			t.Errorf("log line %q, want config.APIKey=%s", buf.String(), tc.want)
		}
		if tc.key != "" && strings.Contains(buf.String(), tc.key) {
			t.Errorf("log line %q shows the API key", buf.String())
		}
	}

	for _, bad := range []string{"secret-short", "secret with a space"} {
		_, err := Load("", env(map[string]string{"VELA_API_KEY": bad}))
		if err == nil || strings.Contains(err.Error(), bad) {
			t.Errorf("Load() with APIKey %q: error = %v, want one that does not show the key", bad, err)
		}
	}
}

// TestLogValueHidesPassword checks that no log line shows the password of
// qBittorrent, in either format, nor does an error about the configuration.
func TestLogValueHidesPassword(t *testing.T) {
	const password = "secret-password-0123"
	for _, format := range logFormats() {
		for _, tc := range []struct {
			password, want string
		}{
			{"", "unset"},
			{password, "set"},
		} {
			cfg := Defaults()
			cfg.LogFormat = format
			cfg.QBittorrent.Username = "admin"
			cfg.QBittorrent.Password = tc.password
			var buf strings.Builder
			logger := cfg.NewLogger(&buf)
			logger.Info("starting", "config", cfg)
			logger.Info("section", "section", cfg.QBittorrent)
			want := map[string]string{"text": "Password=" + tc.want, "json": `"Password":"` + tc.want + `"`}[format]
			if strings.Count(buf.String(), want) != 2 || !strings.Contains(buf.String(), "admin") {
				t.Errorf("%s log %q, want %s in both lines, and the user name", format, buf.String(), want)
			}
			if tc.password != "" && strings.Contains(buf.String(), tc.password) {
				t.Errorf("%s log %q shows the password", format, buf.String())
			}
		}
	}

	_, err := Load("", env(map[string]string{
		"VELA_QBITTORRENT_URL":      "http://admin:" + password + "@127.0.0.1:8081",
		"VELA_QBITTORRENT_PASSWORD": password,
	}))
	if err == nil || strings.Contains(err.Error(), password) {
		t.Errorf("Load() with a password in the URL: error = %v, want one that does not show it", err)
	}
}

func TestCheckEngine(t *testing.T) {
	for _, tt := range []struct {
		name             string
		engine           string
		username, passwd string
		wantErr          []string
	}{
		{"qbittorrent without a login", EngineQBittorrent, "", "", []string{"QBittorrent.Username is empty", "QBittorrent.Password is empty"}},
		{"qbittorrent without a password", EngineQBittorrent, "admin", "", []string{"QBittorrent.Password is empty"}},
		{"qbittorrent", EngineQBittorrent, "admin", "password", nil},
		{"anacrolix", EngineAnacrolix, "", "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			cfg.Engine, cfg.QBittorrent.Username, cfg.QBittorrent.Password = tt.engine, tt.username, tt.passwd
			err := cfg.CheckEngine()
			if (err == nil) != (len(tt.wantErr) == 0) {
				t.Fatalf("CheckEngine() error = %v, want %q", err, tt.wantErr)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("CheckEngine() error = %q, want it to contain %q", err, want)
				}
			}
		})
	}
}
