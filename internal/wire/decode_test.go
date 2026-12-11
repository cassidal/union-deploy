package wire

import (
	"strings"
	"testing"
)

func TestStrictJSON(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}
	for name, input := range map[string]string{
		"duplicate":         `{"name":"first","name":"second"}`,
		"escaped duplicate": `{"name":"first","na\u006de":"second"}`,
		"case alias":        `{"Name":"case"}`,
		"unknown":           `{"name":"ok","private-token":"secret"}`,
		"trailing":          `{"name":"ok"} {"name":"extra"}`,
		"null":              `{"name":null}`,
		"wrong type":        `{"name":123}`,
		"empty":             ``,
		"depth":             strings.Repeat("[", MaxDepth+2) + strings.Repeat("]", MaxDepth+2),
	} {
		t.Run(name, func(t *testing.T) {
			var v payload
			err := DecodeJSON([]byte(input), &v)
			if err == nil {
				t.Fatal("invalid JSON was accepted")
			}
			if strings.Contains(err.Error(), "private-token") || strings.Contains(err.Error(), "secret") {
				t.Fatal("input leaked in error")
			}
		})
	}
	var v payload
	if err := DecodeJSON([]byte(`{"name":"ok"}`), &v); err != nil || v.Name != "ok" {
		t.Fatalf("valid payload: %+v %v", v, err)
	}
}

func TestReadLimit(t *testing.T) {
	if _, err := Read(strings.NewReader(strings.Repeat(" ", MaxBytes))); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(strings.NewReader(strings.Repeat(" ", MaxBytes+1))); err != ErrTooLarge {
		t.Fatalf("expected size limit, got %v", err)
	}
}
