package api

import (
	"errors"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// strictTarget has the kinds of fields decodeStrict walks into.
type strictTarget struct {
	strictEmbedded
	Name   *string        `json:"name,omitempty"`
	Nested *strictNested  `json:"nested,omitempty"`
	List   []strictNested `json:"list,omitempty"`
	Days   []string       `json:"days,omitempty"`
	At     *time.Time     `json:"at,omitempty"`
	Hidden string         `json:"-"`
}

type strictEmbedded struct {
	Inherited *int `json:"inherited,omitempty"`
}

type strictNested struct {
	From *string `json:"from,omitempty"`
}

func TestDecodeStrict(t *testing.T) {
	for _, tc := range []struct {
		name, body, err string
	}{
		{"empty object", `{}`, ""},
		{"every field", `{"name":"a","inherited":1,"nested":{"from":"08:00"},"list":[{"from":"x"}],"days":["mon"],"at":"2027-03-28T01:00:00Z"}`, ""},
		{"unknown field", `{"other":1}`, "invalid input: other: unknown field"},
		{"hidden field", `{"Hidden":"x"}`, "invalid input: Hidden: unknown field"},
		{"unknown nested field", `{"nested":{"to":"x"}}`, "invalid input: nested.to: unknown field"},
		{"unknown field in a list", `{"list":[{},{"to":"x"}]}`, "invalid input: list[1].to: unknown field"},
		{"null", `{"name":null}`, "invalid input: name: must not be null"},
		{"null nested", `{"nested":{"from":null}}`, "invalid input: nested.from: must not be null"},
		{"null in a list", `{"days":["mon",null]}`, "invalid input: days[1]: must not be null"},
		{"wrong type", `{"name":1}`, "invalid input: name: want a string, got number"},
		{"wrong nested type", `{"nested":{"from":true}}`, "invalid input: nested.from: want a string, got bool"},
		{"object for a string", `{"name":{}}`, "invalid input: name: want a string, got object"},
		{"not an object", `"x"`, "invalid input: the body must be a JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v strictTarget
			err := decodeStrict([]byte(tc.body), &v)
			if tc.err == "" {
				if err != nil {
					t.Fatalf("decodeStrict() error = %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.err || !errors.Is(err, engine.ErrInvalidInput) {
				t.Errorf("decodeStrict() error = %v, want %q matching ErrInvalidInput", err, tc.err)
			}
		})
	}
}

func TestSettingName(t *testing.T) {
	for in, want := range map[string]string{
		"MaxActiveDownloads": "maxActiveDownloads",
		"AltSpeed.From":      "altSpeed.from",
		"":                   "",
	} {
		if got := settingName(in); got != want {
			t.Errorf("settingName(%q) = %q, want %q", in, got, want)
		}
	}
}
