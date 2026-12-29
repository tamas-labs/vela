package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v4"
)

const (
	schemaPath  = "../../config.schema.json"
	examplePath = "../../config.example.yaml"
	// nasExamplePath is the example for the NAS, which deploy.sh copies there.
	nasExamplePath = "../../deploy/synology/config.example.yaml"
)

func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	sch, err := jsonschema.NewCompiler().Compile(schemaPath)
	if err != nil {
		t.Fatalf("compile %s: %v", schemaPath, err)
	}
	return sch
}

// yamlValue decodes YAML into a JSON-compatible value for the validator.
func yamlValue(t *testing.T, content string) any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal([]byte(content), &v); err != nil {
		t.Fatalf("decode YAML: %v", err)
	}
	return v
}

// schemaNode is a schema in config.schema.json, as far as the tests read it.
type schemaNode struct {
	AdditionalProperties *bool                  `json:"additionalProperties"`
	Properties           map[string]*schemaNode `json:"properties"`
	Default              json.RawMessage        `json:"default"`
}

// TestSchemaMatchesConfig enforces that a config field is added together with
// its schema: the schema has exactly the fields of Config, with the defaults
// of Defaults. A section is an object of its own, as strict as the top.
func TestSchemaMatchesConfig(t *testing.T) {
	compileSchema(t) // the schema itself is valid JSON Schema

	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	var schema schemaNode
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}

	defaults := reflect.ValueOf(Defaults())
	keys := map[string]bool{}
	for _, f := range configFields() {
		node := &schema
		for i, key := range f.keys {
			keys[strings.Join(f.keys[:i+1], ".")] = true
			if node.Properties[key] == nil {
				node = nil
				break
			}
			node = node.Properties[key]
		}
		if node == nil {
			t.Errorf("field %s (key %q) is missing from %s", f.name(), strings.Join(f.keys, "."), schemaPath)
			continue
		}
		want, err := json.Marshal(defaults.FieldByIndex(f.index).Interface())
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := json.Compact(&got, node.Default); err != nil || got.String() != string(want) {
			t.Errorf("schema default of %s = %s, want %s as in Defaults()", strings.Join(f.keys, "."), node.Default, want)
		}
	}

	var walk func(prefix string, n *schemaNode)
	walk = func(prefix string, n *schemaNode) {
		if n.AdditionalProperties == nil || *n.AdditionalProperties {
			t.Errorf("schema %q: additionalProperties should be false, like the strict YAML loader", prefix)
		}
		for key, prop := range n.Properties {
			path := key
			if prefix != "" {
				path = prefix + "." + key
			}
			if !keys[path] {
				t.Errorf("schema property %q is not a field of Config", path)
			}
			if prop.Properties != nil {
				walk(path, prop)
			}
		}
	}
	walk("", &schema)
}

func TestExampleConfig(t *testing.T) {
	raw, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)

	first, _, _ := strings.Cut(content, "\n")
	if want := "# yaml-language-server: $schema=./config.schema.json"; first != want {
		t.Errorf("first line of %s = %q, want %q", examplePath, first, want)
	}

	if err := compileSchema(t).Validate(yamlValue(t, content)); err != nil {
		t.Errorf("%s does not match the schema: %v", examplePath, err)
	}

	// The example lists every field with its default value.
	cfg, err := Load(examplePath, env(nil))
	if err != nil {
		t.Fatalf("Load(%s) error = %v", examplePath, err)
	}
	if want := Defaults(); !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load(%s) = %+v, want the defaults %+v", examplePath, cfg, want)
	}
	for _, f := range configFields() {
		if !hasKey(t, content, f.keys) {
			t.Errorf("%s does not set %s", examplePath, f.name())
		}
	}
}

// TestNASExampleConfig checks the example for the NAS: it is the example of
// the repository, comments included, but for its header and the fields with
// another value on the NAS. So a field added to one is added to both.
func TestNASExampleConfig(t *testing.T) {
	read := func(path string) (header, body string) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		header, body, ok := strings.Cut(string(raw), "\n\n")
		if !ok {
			t.Fatalf("%s has no header before its first empty line", path)
		}
		return header, body
	}
	header, got := read(nasExamplePath)
	_, want := read(examplePath)

	first, _, _ := strings.Cut(header, "\n")
	if want := "# yaml-language-server: $schema=https://raw.githubusercontent.com/tamas-labs/vela/main/config.schema.json"; first != want {
		t.Errorf("first line of %s = %q, want %q", nasExamplePath, first, want)
	}

	for line, nasLine := range map[string]string{
		"\nLogFormat: text\n":  "\nLogFormat: json\n",
		"\nLogFile: \"\"\n":    "\nLogFile: /volume1/apps/vela/logs/vela.log\n",
		"\n  Username: \"\"\n": "\n  Username: admin\n",
	} {
		if !strings.Contains(want, line) {
			t.Fatalf("%s does not have the line %q", examplePath, strings.TrimSpace(line))
		}
		want = strings.Replace(want, line, nasLine, 1)
	}
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(gotLines), len(wantLines)) {
		if gotLines[i] != wantLines[i] {
			t.Fatalf("%s, line %d after the header = %q, want %q as in %s", nasExamplePath, i+1, gotLines[i], wantLines[i], examplePath)
		}
	}
	if len(gotLines) != len(wantLines) {
		t.Fatalf("%s has %d lines after its header, want %d as in %s", nasExamplePath, len(gotLines), len(wantLines), examplePath)
	}

	if err := compileSchema(t).Validate(yamlValue(t, got)); err != nil {
		t.Errorf("%s does not match the schema: %v", nasExamplePath, err)
	}
	cfg, err := Load(nasExamplePath, env(nil))
	if err != nil {
		t.Fatalf("Load(%s) error = %v", nasExamplePath, err)
	}
	wantCfg := Defaults()
	wantCfg.LogFormat = "json"
	wantCfg.LogFile = "/volume1/apps/vela/logs/vela.log"
	wantCfg.QBittorrent.Username = "admin"
	if !reflect.DeepEqual(cfg, wantCfg) {
		t.Errorf("Load(%s) = %+v, want %+v", nasExamplePath, cfg, wantCfg)
	}
}

// hasKey reports whether a YAML line sets the key at the end of keys, in
// the section of the keys before it: a top-level line for a field of
// Config, a line indented by two spaces after the section's line for a field
// of a section.
func hasKey(t *testing.T, content string, keys []string) bool {
	t.Helper()
	sc := bufio.NewScanner(strings.NewReader(content))
	depth := 0
	for sc.Scan() {
		line := sc.Text()
		indent := strings.Repeat("  ", depth)
		if depth > 0 && line != "" && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, " ") {
			return false // the section ended
		}
		if !strings.HasPrefix(line, indent+keys[depth]+":") {
			continue
		}
		if depth == len(keys)-1 {
			return true
		}
		depth++
	}
	return false
}

// TestSchemaRejectsInvalid checks that the schema is strict where the loader is.
func TestSchemaRejectsInvalid(t *testing.T) {
	sch := compileSchema(t)
	for name, content := range map[string]string{
		"unknown key":            "LogLevl: debug\n",
		"bad LogLevel":           "LogLevel: verbose\n",
		"bad LogFormat":          "LogFormat: xml\n",
		"no port":                "ListenAddr: localhost\n",
		"empty DataDir":          "DataDir: \"\"\n",
		"wrong type":             "ListenAddr: 8090\n",
		"port too big":           "ListenAddr: \":99999\"\n",
		"PeerPort 0":             "PeerPort: 0\n",
		"PeerPort big":           "PeerPort: 65536\n",
		"PeerPort text":          "PeerPort: \"51413\"\n",
		"no conns":               "MaxConnsPerTorrent: 0\n",
		"DHT string":             "DHT: \"yes\"\n",
		"short APIKey":           "APIKey: short\n",
		"AltSpeed unknown key":   "AltSpeed:\n  Enable: true\n",
		"AltSpeed no days":       "AltSpeed:\n  Days: []\n",
		"AltSpeed bad day":       "AltSpeed:\n  Days: [Mon]\n",
		"AltSpeed day twice":     "AltSpeed:\n  Days: [mon, mon]\n",
		"AltSpeed negative":      "AltSpeed:\n  UploadRateLimit: -1\n",
		"AltSpeed short From":    "AltSpeed:\n  From: \"8:00\"\n",
		"AltSpeed To 24:00":      "AltSpeed:\n  To: \"24:00\"\n",
		"AltSpeed not a section": "AltSpeed: true\n",
		"empty TimeZone":         "TimeZone: \"\"\n",
		"SeedRatioLimit low":     "SeedRatioLimit: 0.05\n",
		"SeedRatioLimit below 0": "SeedRatioLimit: -1\n",
		"SeedRatioLimit text":    "SeedRatioLimit: \"2\"\n",
		"SeedTimeLimit below 0":  "SeedTimeLimitMinutes: -1\n",
		"SeedTimeLimit fraction": "SeedTimeLimitMinutes: 1.5\n",
		"bad Engine":             "Engine: qBittorrent\n",
		"QBittorrent password":   "QBittorrent:\n  Password: 12345\n",
		"QBittorrent unknown":    "QBittorrent:\n  User: admin\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := sch.Validate(yamlValue(t, content)); err == nil {
				t.Errorf("schema accepts %q, want an error", content)
			}
		})
	}
}

// TestSchemaListenAddrMatchesCode checks that the schema's ListenAddr pattern
// accepts exactly the ports that Validate accepts. The pattern checks only the
// port: the host is left to the code.
func TestSchemaListenAddrMatchesCode(t *testing.T) {
	sch := compileSchema(t)
	for _, addr := range []string{
		":0", ":1", ":80", ":8090", "127.0.0.1:8090", "[::1]:8090", ":00080",
		":59999", ":60000", ":64999", ":65099", ":65499", ":65529", ":65535",
		":65536", ":65540", ":65600", ":66000", ":70000", ":99999", ":100000",
		"localhost", ":", ":-1", ":+80", ":http", ":80a",
	} {
		t.Run(addr, func(t *testing.T) {
			codeOK := validateListenAddr(addr) == nil
			schemaOK := sch.Validate(map[string]any{"ListenAddr": addr}) == nil
			if codeOK != schemaOK {
				t.Errorf("Validate accepts %q: %v, the schema: %v", addr, codeOK, schemaOK)
			}
		})
	}
}

// TestSchemaSeedRatioLimitMatchesCode checks that the schema accepts
// exactly the seed ratio limits that Validate accepts.
func TestSchemaSeedRatioLimitMatchesCode(t *testing.T) {
	sch := compileSchema(t)
	for _, r := range []float64{0, 0.05, 0.0999, 0.1, 0.5, 1, 2.5, 1000, -0.1, -1} {
		t.Run(fmt.Sprint(r), func(t *testing.T) {
			cfg := Defaults()
			cfg.SeedRatioLimit = r
			codeOK := cfg.Validate() == nil
			schemaOK := sch.Validate(map[string]any{"SeedRatioLimit": r}) == nil
			if codeOK != schemaOK {
				t.Errorf("Validate accepts %v: %v, the schema: %v", r, codeOK, schemaOK)
			}
		})
	}
}

// TestSchemaAltSpeedMatchesCode checks that the schema accepts exactly the
// days and the times of day that Validate accepts.
func TestSchemaAltSpeedMatchesCode(t *testing.T) {
	sch := compileSchema(t)
	for _, tt := range []struct {
		key   string
		value any
	}{
		{"From", "00:00"},
		{"From", "08:00"},
		{"From", "19:59"},
		{"From", "20:00"},
		{"From", "23:59"},
		{"From", "24:00"},
		{"From", "8:00"},
		{"From", "08:60"},
		{"From", "08:00:00"},
		{"From", ""},
		{"To", "29:00"},
		{"To", "-1:00"},
		{"To", "08:0"},
		{"To", "0800"},
		{"To", " 08:00"},
		{"Days", []any{"mon"}},
		{"Days", []any{"sun", "sat"}},
		{"Days", []any{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}},
		{"Days", []any{}},
		{"Days", []any{"Mon"}},
		{"Days", []any{"mon", "mon"}},
		{"Days", []any{"holiday"}},
	} {
		t.Run(fmt.Sprintf("%s %v", tt.key, tt.value), func(t *testing.T) {
			cfg := Defaults()
			switch v := tt.value.(type) {
			case string:
				if tt.key == "From" {
					cfg.AltSpeed.From = v
				} else {
					cfg.AltSpeed.To = v
				}
			case []any:
				cfg.AltSpeed.Days = make([]string, len(v))
				for i, d := range v {
					cfg.AltSpeed.Days[i] = d.(string)
				}
			}
			codeOK := cfg.AltSpeed.validate() == nil
			schemaOK := sch.Validate(map[string]any{"AltSpeed": map[string]any{tt.key: tt.value}}) == nil
			if codeOK != schemaOK {
				t.Errorf("Validate accepts %v: %v, the schema: %v", tt.value, codeOK, schemaOK)
			}
		})
	}
}

// TestSchemaQBittorrentURLMatchesCode checks that the schema and the code
// accept the same addresses of qBittorrent: those on this machine.
func TestSchemaQBittorrentURLMatchesCode(t *testing.T) {
	sch := compileSchema(t)
	for address, want := range map[string]bool{
		"http://127.0.0.1:8081":            true,
		"http://127.0.0.1:8081/":           true,
		"http://127.0.0.1":                 true,
		"http://127.1.2.3:1":               true,
		"http://localhost:65535":           true,
		"http://[::1]:8081":                true,
		"http://[::1]":                     true,
		"http://127.0.0.1:08081":           true,
		"":                                 false,
		"127.0.0.1:8081":                   false,
		"https://127.0.0.1:8081":           false,
		"HTTP://127.0.0.1:8081":            false,
		"http://":                          false,
		"http://:8081":                     false,
		"http://::1":                       false,
		"http://::1:8081":                  false,
		"http://[localhost]:8081":          false,
		"http://127.0.0.1:":                false,
		"http://127.0.0.1:0":               false,
		"http://127.0.0.1:65536":           false,
		"http://127.0.0.1:http":            false,
		"http://127.0.0.256:8081":          false,
		"http://127.0.0.01:8081":           false,
		"http://127.0.0:8081":              false,
		"http://0.0.0.0:8081":              false,
		"http://192.168.1.2:8081":          false,
		"http://nas.local:8081":            false,
		"http://localhost.example:8081":    false,
		"http://127.0.0.1:8081//":          false,
		"http://127.0.0.1:8081/qbt":        false,
		"http://127.0.0.1:8081/?a=b":       false,
		"http://127.0.0.1:8081#a":          false,
		"http://admin:secret@127.0.0.1:80": false,
	} {
		t.Run(address, func(t *testing.T) {
			if err := validateQBittorrentURL(address); (err == nil) != want {
				t.Errorf("validateQBittorrentURL(%q) error = %v, want it accepted: %v", address, err, want)
			}
			err := sch.Validate(map[string]any{"QBittorrent": map[string]any{"URL": address}})
			if (err == nil) != want {
				t.Errorf("the schema on %q: %v, want it accepted: %v", address, err, want)
			}
		})
	}
}

// TestSchemaAPIKeyMatchesCode checks that the schema's APIKey pattern accepts
// exactly the keys that Validate accepts.
func TestSchemaAPIKeyMatchesCode(t *testing.T) {
	sch := compileSchema(t)
	for _, key := range []string{
		"", "0123456789abcde", "0123456789abcdef", "Zm9vYmFyYmF6cXV4cXV1eA-_",
		"!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", "0123456789 abcdef", "0123456789abcdef\t",
		"0123456789abcdef\n", "árvíztűrő-tükörfúrógép", "0123456789abcdef\x7f",
	} {
		t.Run(key, func(t *testing.T) {
			codeOK := validateAPIKey(key) == nil
			schemaOK := sch.Validate(map[string]any{"APIKey": key}) == nil
			if codeOK != schemaOK {
				t.Errorf("Validate accepts %q: %v, the schema: %v", key, codeOK, schemaOK)
			}
		})
	}
}
