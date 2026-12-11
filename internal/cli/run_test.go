package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestValidationDoesNotEchoValues(t *testing.T) {
	b, err := os.ReadFile("../../examples/vaultwarden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	input := strings.Replace(string(b), "https://vault.example.com", "do-not-echo-this-value", 1)
	var out, stderr bytes.Buffer
	code := Run("union", []string{"validate", "-"}, strings.NewReader(input), &out, &stderr)
	if code != 0 {
		t.Fatalf("validate failed: %s", stderr.String())
	}
	if strings.Contains(out.String()+stderr.String(), "do-not-echo-this-value") {
		t.Fatal("configuration value leaked")
	}
	var result map[string]any
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result["valid"] != true || result["scope"] != "offline-schema-only" {
		t.Fatalf("unexpected result: %v", result)
	}
}

func TestNoPretendDeployment(t *testing.T) {
	for _, command := range []string{"apply", "backup"} {
		var out, stderr bytes.Buffer
		if code := Run("union-agent", []string{command}, strings.NewReader(""), &out, &stderr); code != 2 || out.Len() != 0 {
			t.Fatalf("unimplemented command reported success: %s", command)
		}
	}
}

func TestValidationFailures(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := Run("union", []string{"validate", "-"}, strings.NewReader("not a resource"), &out, &stderr); code != 1 || out.Len() != 0 {
		t.Fatal("invalid input reported success")
	}
	if code := Run("union", []string{"validate"}, strings.NewReader(""), &out, &stderr); code != 2 {
		t.Fatal("bad argument count not rejected")
	}
}
