package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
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
	if want := Defaults(); got != want {
		t.Errorf("Load() = %+v, want the defaults %+v", got, want)
	}
}

func TestLoadPrecedence(t *testing.T) {
	path := writeFile(t, `
ListenAddr: "127.0.0.1:9000"
LogLevel: debug
LogFormat: json
MaxConnsPerTorrent: 40
DownloadRateLimit: 2000
`)
	got, err := Load(path, env(map[string]string{
		"VELA_LOG_LEVEL":             "warn",
		"VELA_DOWNLOAD_DIR":          "/srv/downloads",
		"VELA_LOG_FORMAT":            "", // set but empty: ignored
		"VELA_UNKNOWN":               "x",
		"VELA_PEER_PORT":             "6881",
		"VELA_MAX_CONNS_PER_TORRENT": "10",
		"VELA_MAX_ACTIVE_DOWNLOADS":  "5",
		"VELA_UPLOAD_RATE_LIMIT":     "1048576",
		"VELA_DHT":                   "false",
		"VELA_API_KEY":               "env-key-0123456789",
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

		PeerPort:           6881,    // env over default
		MaxConnsPerTorrent: 10,      // env over file
		DHT:                false,   // env over default
		MaxActiveDownloads: 5,       // env over default
		DownloadRateLimit:  2000,    // file over default
		UploadRateLimit:    1 << 20, // env over default
	}
	if got != want {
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
			if want := Defaults(); got != want {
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
			},
			wantErr: []string{
				`VELA_PEER_PORT "http" is not an integer`,
				`VELA_MAX_CONNS_PER_TORRENT "1.5" is not an integer`,
				`VELA_DOWNLOAD_RATE_LIMIT "1MB" is not an integer`,
				`VELA_DHT "on" is not a boolean`,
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

// configFields returns the fields of Config in declaration order.
func configFields() []reflect.StructField {
	typ := reflect.TypeFor[Config]()
	fields := make([]reflect.StructField, typ.NumField())
	for i := range fields {
		fields[i] = typ.Field(i)
	}
	return fields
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
	for i, f := range fields {
		name, ok := byField[val.Field(i).Addr().Interface()]
		if !ok {
			t.Errorf("field %s has no environment variable", f.Name)
			continue
		}
		if want := "VELA_" + upperSnake(f.Name); name != want {
			t.Errorf("field %s: environment variable %s, want %s", f.Name, name, want)
		}
	}
}

// upperSnake turns ListenAddr into LISTEN_ADDR, keeps an acronym such as DHT
// together, and ends one before the next word: APIKey is API_KEY.
func upperSnake(s string) string {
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
		case *int, *int64:
			val = "1"
		case *bool:
			val = "true"
		default:
			val = "x"
		}
		if err := v.set(val); err != nil {
			t.Errorf("%s: set(%q) error = %v", v.name, val, err)
		}
	}
}

// TestLogValueHasEveryField makes sure a new field shows up in the startup log line.
func TestLogValueHasEveryField(t *testing.T) {
	attrs := Defaults().LogValue().Group()
	fields := configFields()
	if len(attrs) != len(fields) {
		t.Fatalf("LogValue has %d attributes, Config has %d fields", len(attrs), len(fields))
	}
	for i, f := range fields {
		if attrs[i].Key != f.Name {
			t.Errorf("attribute %d is %s, want %s", i, attrs[i].Key, f.Name)
		}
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
