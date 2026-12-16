package config

import (
	"bufio"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v4"
)

const (
	schemaPath  = "../../config.schema.json"
	examplePath = "../../config.example.yaml"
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

// TestSchemaMatchesConfig enforces that a config field is added together with
// its schema: the schema has exactly the fields of Config, with the defaults
// of Defaults.
func TestSchemaMatchesConfig(t *testing.T) {
	compileSchema(t) // the schema itself is valid JSON Schema

	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		AdditionalProperties *bool `json:"additionalProperties"`
		Properties           map[string]struct {
			Default json.RawMessage `json:"default"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}

	if schema.AdditionalProperties == nil || *schema.AdditionalProperties {
		t.Error("schema: additionalProperties should be false, like the strict YAML loader")
	}

	defaults := reflect.ValueOf(Defaults())
	var keys []string
	for i, f := range configFields() {
		key := f.Tag.Get("yaml")
		keys = append(keys, key)
		prop, ok := schema.Properties[key]
		if !ok {
			t.Errorf("field %s (key %q) is missing from %s", f.Name, key, schemaPath)
			continue
		}
		want, err := json.Marshal(defaults.Field(i).Interface())
		if err != nil {
			t.Fatal(err)
		}
		if string(prop.Default) != string(want) {
			t.Errorf("schema default of %s = %s, want %s as in Defaults()", key, prop.Default, want)
		}
	}
	for key := range schema.Properties {
		if !slices.Contains(keys, key) {
			t.Errorf("schema property %q is not a field of Config", key)
		}
	}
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
	if want := Defaults(); cfg != want {
		t.Errorf("Load(%s) = %+v, want the defaults %+v", examplePath, cfg, want)
	}
	for _, f := range configFields() {
		if !hasKey(t, content, f.Tag.Get("yaml")) {
			t.Errorf("%s does not set %s", examplePath, f.Name)
		}
	}
}

// hasKey reports whether a top-level YAML line sets key.
func hasKey(t *testing.T, content, key string) bool {
	t.Helper()
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), key+":") {
			return true
		}
	}
	return false
}

// TestSchemaRejectsInvalid checks that the schema is strict where the loader is.
func TestSchemaRejectsInvalid(t *testing.T) {
	sch := compileSchema(t)
	for name, content := range map[string]string{
		"unknown key":   "LogLevl: debug\n",
		"bad LogLevel":  "LogLevel: verbose\n",
		"bad LogFormat": "LogFormat: xml\n",
		"no port":       "ListenAddr: localhost\n",
		"empty DataDir": "DataDir: \"\"\n",
		"wrong type":    "ListenAddr: 8090\n",
		"port too big":  "ListenAddr: \":99999\"\n",
		"PeerPort 0":    "PeerPort: 0\n",
		"PeerPort big":  "PeerPort: 65536\n",
		"PeerPort text": "PeerPort: \"51413\"\n",
		"no conns":      "MaxConnsPerTorrent: 0\n",
		"DHT string":    "DHT: \"yes\"\n",
		"short APIKey":  "APIKey: short\n",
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
