package config

import (
	"errors"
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
`)
	got, err := Load(path, env(map[string]string{
		"VELA_LOG_LEVEL":             "warn",
		"VELA_DOWNLOAD_DIR":          "/srv/downloads",
		"VELA_LOG_FORMAT":            "", // set but empty: ignored
		"VELA_UNKNOWN":               "x",
		"VELA_PEER_PORT":             "6881",
		"VELA_MAX_CONNS_PER_TORRENT": "10",
		"VELA_DHT":                   "false",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := Config{
		ListenAddr:  "127.0.0.1:9000",   // file over default
		DataDir:     Defaults().DataDir, // default
		DownloadDir: "/srv/downloads",   // env over default
		LogLevel:    "warn",             // env over file
		LogFormat:   "json",             // empty env leaves the file value

		PeerPort:           6881,  // env over default
		MaxConnsPerTorrent: 10,    // env over file
		DHT:                false, // env over default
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
			},
			wantErr: []string{
				`VELA_PEER_PORT "http" is not an integer`,
				`VELA_MAX_CONNS_PER_TORRENT "1.5" is not an integer`,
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
	cfg.DownloadDir = filepath.Join(root, "b", "downloads")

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

	cfg := Defaults()
	cfg.DataDir = filepath.Join(file, "data") // parent is a regular file
	cfg.DownloadDir = readOnly

	err := cfg.EnsureDirs()
	if err == nil {
		t.Fatal("EnsureDirs() error = nil, want an error")
	}
	if !strings.Contains(err.Error(), "DataDir: create") {
		t.Errorf("EnsureDirs() error = %q, want a DataDir create error", err)
	}
	if os.Geteuid() == 0 {
		t.Log("running as root: the read-only directory is writable, skipping that check")
		return
	}
	if !strings.Contains(err.Error(), "DownloadDir: "+readOnly+" is not writable") {
		t.Errorf("EnsureDirs() error = %q, want a DownloadDir not writable error", err)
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

// upperSnake turns ListenAddr into LISTEN_ADDR and keeps an acronym such as
// DHT together.
func upperSnake(s string) string {
	var b strings.Builder
	prevLower := false
	for _, r := range s {
		upper := r >= 'A' && r <= 'Z'
		if upper && prevLower {
			b.WriteByte('_')
		}
		b.WriteRune(r)
		prevLower = !upper
	}
	return strings.ToUpper(b.String())
}

func TestUpperSnake(t *testing.T) {
	for in, want := range map[string]string{
		"ListenAddr":         "LISTEN_ADDR",
		"MaxConnsPerTorrent": "MAX_CONNS_PER_TORRENT",
		"DHT":                "DHT",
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
		case *int:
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
