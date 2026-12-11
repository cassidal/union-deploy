// Package wire implements bounded, strict decoding shared by configuration and RPC.
package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

const (
	MaxBytes = 1 << 20
	MaxDepth = 32
)

var ErrTooLarge = errors.New("input exceeds 1 MiB limit")

func Read(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxBytes+1))
	if err != nil {
		return nil, errors.New("cannot read input")
	}
	if len(b) > MaxBytes {
		return nil, ErrTooLarge
	}
	return b, nil
}

// DecodeJSON rejects duplicate keys, case-insensitive field aliases, unknown
// fields, excessive nesting, trailing values and null for non-nullable fields.
// Errors deliberately do not contain input values, which may include secrets.
func DecodeJSON(b []byte, dst any) error {
	if len(b) > MaxBytes {
		return ErrTooLarge
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	v, err := value(d, 0)
	if err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("expected exactly one JSON value")
	}
	t := reflect.TypeOf(dst)
	if t == nil || t.Kind() != reflect.Pointer {
		return errors.New("decode target must be a pointer")
	}
	if err := fields(v, t.Elem(), "$"); err != nil {
		return err
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return errors.New("invalid JSON field type or value")
	}
	return nil
}

func value(d *json.Decoder, depth int) (any, error) {
	if depth > MaxDepth {
		return nil, errors.New("maximum nesting depth exceeded")
	}
	t, err := d.Token()
	if err != nil {
		return nil, errors.New("invalid JSON")
	}
	switch t {
	case json.Delim('{'):
		m := make(map[string]any)
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, errors.New("invalid JSON object")
			}
			k, ok := key.(string)
			if !ok {
				return nil, errors.New("invalid JSON object key")
			}
			if _, exists := m[k]; exists {
				return nil, errors.New("duplicate JSON field")
			}
			v, err := value(d, depth+1)
			if err != nil {
				return nil, err
			}
			m[k] = v
		}
		if close, err := d.Token(); err != nil || close != json.Delim('}') {
			return nil, errors.New("invalid JSON object")
		}
		return m, nil
	case json.Delim('['):
		a := make([]any, 0)
		for d.More() {
			v, err := value(d, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		if close, err := d.Token(); err != nil || close != json.Delim(']') {
			return nil, errors.New("invalid JSON array")
		}
		return a, nil
	default:
		if _, ok := t.(json.Delim); ok {
			return nil, errors.New("invalid JSON delimiter")
		}
		return t, nil
	}
}

var rawMessage = reflect.TypeFor[json.RawMessage]()

func fields(v any, t reflect.Type, path string) error {
	if t == rawMessage {
		return nil // The resource discriminator selects its schema in spec.DecodeJSON.
	}
	if t.Kind() == reflect.Pointer {
		if v == nil {
			return nil
		}
		return fields(v, t.Elem(), path)
	}
	if v == nil {
		return fmt.Errorf("%s: null is not allowed", path)
	}
	switch t.Kind() {
	case reflect.Struct:
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object", path)
		}
		allowed := make(map[string]reflect.Type)
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if f.IsExported() && name != "-" && name != "" {
				allowed[name] = f.Type
			}
		}
		for k, v := range m {
			ft, ok := allowed[k]
			if !ok {
				return fmt.Errorf("%s: unknown field", path)
			}
			if err := fields(v, ft, path+"."+k); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		if a, ok := v.([]any); ok {
			for _, item := range a {
				if err := fields(item, t.Elem(), path+"[]"); err != nil {
					return err
				}
			}
		}
	case reflect.Map:
		if m, ok := v.(map[string]any); ok {
			for _, item := range m {
				if err := fields(item, t.Elem(), path+".*"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
