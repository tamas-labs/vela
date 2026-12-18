package api

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/tamas-labs/vela/internal/engine"
)

// decodeStrict decodes the JSON object data into v, a pointer to a struct of
// the generated code, more strictly than encoding/json: an unknown field or a
// null is refused at any depth, and so is a body that is not an object. It
// reads the fields from the struct, so a field added to the spec needs no
// change here. Every error matches engine.ErrInvalidInput, and its message
// starts with the field in the API's name, e.g. "altSpeed.from: ...".
func decodeStrict(data []byte, v any) error {
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%w: read the body: %w", engine.ErrInvalidInput, err)
	}
	if _, ok := doc.(map[string]any); !ok {
		return fmt.Errorf("%w: the body must be a JSON object", engine.ErrInvalidInput)
	}
	if err := checkFields(doc, reflect.TypeOf(v), ""); err != nil {
		return fmt.Errorf("%w: %w", engine.ErrInvalidInput, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(v); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return fmt.Errorf("%w: %s: want %s, got %s", engine.ErrInvalidInput,
				typeErr.Field, jsonKind(typeErr.Type), typeErr.Value)
		}
		return fmt.Errorf("%w: read the body: %w", engine.ErrInvalidInput, err)
	}
	return nil
}

// checkFields checks value, decoded into an any, against t, the type it is
// to be decoded into: no null, and in an object no field t does not have.
// The types of the values are left to encoding/json. path is where value is,
// e.g. "altSpeed.from"; "" for the body itself.
func checkFields(value any, t reflect.Type, path string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if value == nil {
		return fmt.Errorf("%s: must not be null", path)
	}
	if decodesItself(t) {
		return nil
	}
	switch v := value.(type) {
	case map[string]any:
		if t.Kind() != reflect.Struct {
			return nil
		}
		fields := jsonFields(t)
		// In the order of the keys, so that the error is the same every time.
		for _, key := range slices.Sorted(maps.Keys(v)) {
			ft, ok := fields[key]
			if !ok {
				return fmt.Errorf("%s: unknown field", joinPath(path, key))
			}
			if err := checkFields(v[key], ft, joinPath(path, key)); err != nil {
				return err
			}
		}
	case []any:
		if t.Kind() != reflect.Slice && t.Kind() != reflect.Array {
			return nil
		}
		for i, elem := range v {
			if err := checkFields(elem, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// decodesItself reports whether a value of type t decodes itself from JSON,
// e.g. a time.Time: its fields are not those of the JSON.
func decodesItself(t reflect.Type) bool {
	p := reflect.PointerTo(t)
	return p.Implements(reflect.TypeFor[json.Unmarshaler]()) ||
		p.Implements(reflect.TypeFor[encoding.TextUnmarshaler]())
}

// jsonFields returns the fields of the struct type t by their JSON names, as
// encoding/json finds them, with those of embedded structs.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type)
	for f := range t.Fields() {
		if !f.IsExported() && !f.Anonymous {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if f.Anonymous && name == "" && ft.Kind() == reflect.Struct {
			for n, typ := range jsonFields(ft) {
				if _, ok := fields[n]; !ok {
					fields[n] = typ
				}
			}
			continue
		}
		if name == "" {
			name = f.Name
		}
		fields[name] = f.Type
	}
	return fields
}

// joinPath returns the path of the field key in the object at path.
func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// jsonKind names the JSON value that a Go type t is decoded from.
func jsonKind(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "an integer"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "true or false"
	case reflect.Struct, reflect.Map:
		return "an object"
	case reflect.Slice, reflect.Array:
		return "an array"
	default:
		return t.String()
	}
}
