package engine_test

import (
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/tamas-labs/vela/internal/engine"
)

const hexHash = "0123456789abcdef0123456789abcdef01234567"

func TestParseInfoHash(t *testing.T) {
	h, err := engine.ParseInfoHash(hexHash)
	if err != nil {
		t.Fatalf("ParseInfoHash error = %v", err)
	}
	if h.String() != hexHash {
		t.Errorf("String() = %s, want %s", h, hexHash)
	}
	if h.IsZero() {
		t.Error("IsZero() = true for a parsed hash")
	}

	upper, err := engine.ParseInfoHash(strings.ToUpper(hexHash))
	if err != nil || upper != h {
		t.Errorf("ParseInfoHash(upper case) = %s, %v; want %s", upper, err, h)
	}

	for _, bad := range []string{"", "0123", hexHash + "00", strings.Replace(hexHash, "0", "g", 1)} {
		if _, err := engine.ParseInfoHash(bad); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("ParseInfoHash(%q) error = %v, want ErrInvalidInput", bad, err)
		}
	}
}

func TestInfoHashJSON(t *testing.T) {
	h, _ := engine.ParseInfoHash(hexHash)
	data, err := json.Marshal(map[string]engine.InfoHash{"hash": h})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"hash":"` + hexHash + `"}`; string(data) != want {
		t.Errorf("JSON = %s, want %s", data, want)
	}

	var back map[string]engine.InfoHash
	if err := json.Unmarshal(data, &back); err != nil || back["hash"] != h {
		t.Errorf("round trip = %v, %v; want %s", back, err, h)
	}
	if err := json.Unmarshal([]byte(`{"hash":"nope"}`), &back); !errors.Is(err, engine.ErrInvalidInput) {
		t.Errorf("Unmarshal of a bad hash error = %v, want ErrInvalidInput", err)
	}
}

func TestAddRequestValidate(t *testing.T) {
	const magnet = "magnet:?xt=urn:btih:" + hexHash
	tests := []struct {
		name    string
		req     engine.AddRequest
		wantErr string // empty: valid
	}{
		{"magnet", engine.AddRequest{Magnet: magnet, SavePath: "/downloads"}, ""},
		{"torrent", engine.AddRequest{Torrent: []byte("d...e"), SavePath: "/downloads"}, ""},
		{"no source", engine.AddRequest{SavePath: "/downloads"}, "neither"},
		{"both sources", engine.AddRequest{Magnet: magnet, Torrent: []byte("x"), SavePath: "/downloads"}, "both"},
		{"empty SavePath", engine.AddRequest{Magnet: magnet}, "SavePath is empty"},
		{"relative SavePath", engine.AddRequest{Magnet: magnet, SavePath: "downloads/x"}, "not absolute"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("Validate() error = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, engine.ErrInvalidInput) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Validate() error = %v, want ErrInvalidInput containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestNoAnacrolixImport keeps the interface package free of the torrent
// library, including indirect imports.
func TestNoAnacrolixImport(t *testing.T) {
	goCmd, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go command not found")
	}
	out, err := exec.Command(goCmd, "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	for pkg := range strings.FieldsSeq(string(out)) {
		if strings.Contains(pkg, "anacrolix") {
			t.Errorf("internal/engine depends on %s", pkg)
		}
	}
}
