package spec

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../examples/" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestExamplesAndJSONRoundTrip(t *testing.T) {
	for _, name := range []string{"vaultwarden", "backup-repository", "backup-destination"} {
		t.Run(name, func(t *testing.T) {
			r, err := Decode(strings.NewReader(string(fixture(t, name))))
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			roundtrip, err := DecodeJSON(b)
			if err != nil || !reflect.DeepEqual(r, roundtrip) {
				t.Fatalf("roundtrip differs: %v", err)
			}
		})
	}
}

func mutated(t *testing.T, name string, mutate func(map[string]any)) []byte {
	t.Helper()
	r, err := Decode(strings.NewReader(string(fixture(t, name))))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	b, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRejectInvalidNepods(t *testing.T) {
	cases := map[string]func(map[string]any){
		"unsupported version":               func(d map[string]any) { d["apiVersion"] = "union/v2" },
		"unknown resource":                  func(d map[string]any) { d["kind"] = "Pod" },
		"path traversal ID":                 func(d map[string]any) { d["metadata"].(map[string]any)["id"] = "../vault" },
		"generation is not user controlled": func(d map[string]any) { d["metadata"].(map[string]any)["generation"] = 1 },
		"missing spec":                      func(d map[string]any) { delete(d, "spec") },
		"null spec":                         func(d map[string]any) { d["spec"] = nil },
		"unknown field":                     func(d map[string]any) { d["spec"].(map[string]any)["shell"] = "echo forbidden" },
		"case alias":                        func(d map[string]any) { d["spec"].(map[string]any)["State"] = "running" },
		"null container":                    func(d map[string]any) { d["spec"].(map[string]any)["container"] = nil },
		"path traversal data": func(d map[string]any) {
			d["spec"].(map[string]any)["data"].([]any)[0].(map[string]any)["id"] = "../../etc"
		},
		"unknown desired state":   func(d map[string]any) { d["spec"].(map[string]any)["state"] = "deleted" },
		"backup interval zero":    func(d map[string]any) { d["spec"].(map[string]any)["backup"].(map[string]any)["every"] = "0s" },
		"backup interval integer": func(d map[string]any) { d["spec"].(map[string]any)["backup"].(map[string]any)["every"] = 30 },
		"duplicate destination": func(d map[string]any) {
			d["spec"].(map[string]any)["backup"].(map[string]any)["destinations"] = []string{"backup-b", "backup-b"}
		},
		"no destinations": func(d map[string]any) {
			d["spec"].(map[string]any)["backup"].(map[string]any)["destinations"] = []string{}
		},
		"unsupported backup method": func(d map[string]any) { d["spec"].(map[string]any)["backup"].(map[string]any)["method"] = "shell" },
	}
	containerCases := map[string]func(map[string]any){
		"mutable image":                func(c map[string]any) { c["image"] = "vaultwarden/server:latest" },
		"bad digest":                   func(c map[string]any) { c["image"] = "vaultwarden/server@sha256:nope" },
		"mount traversal":              func(c map[string]any) { c["mounts"].([]any)[0].(map[string]any)["target"] = "/data/../etc" },
		"root mount":                   func(c map[string]any) { c["mounts"].([]any)[0].(map[string]any)["target"] = "/" },
		"unknown data ref":             func(c map[string]any) { c["mounts"].([]any)[0].(map[string]any)["data"] = "missing" },
		"arbitrary host path":          func(c map[string]any) { c["mounts"].([]any)[0].(map[string]any)["source"] = "/etc" },
		"public app port":              func(c map[string]any) { c["ports"].([]any)[0].(map[string]any)["hostIP"] = "0.0.0.0" },
		"zero port":                    func(c map[string]any) { c["ports"].([]any)[0].(map[string]any)["hostPort"] = 0 },
		"overflow port":                func(c map[string]any) { c["ports"].([]any)[0].(map[string]any)["hostPort"] = 65536 },
		"duplicate binding":            func(c map[string]any) { c["ports"] = append(c["ports"].([]any), c["ports"].([]any)[0]) },
		"metadata service health URL":  func(c map[string]any) { c["healthcheck"].(map[string]any)["url"] = "http://169.254.169.254/latest" },
		"undeclared health port":       func(c map[string]any) { c["healthcheck"].(map[string]any)["url"] = "http://127.0.0.1:9999/alive" },
		"unbounded health timeout":     func(c map[string]any) { c["healthcheck"].(map[string]any)["timeout"] = "1h" },
		"inline secret instead of ref": func(c map[string]any) { c["secrets"].(map[string]any)["ADMIN_TOKEN"] = "not a reference" },
		"conflicting environment":      func(c map[string]any) { c["environment"].(map[string]any)["ADMIN_TOKEN"] = "sensitive-value" },
		"NUL in environment":           func(c map[string]any) { c["environment"].(map[string]any)["DOMAIN"] = "a\x00b" },
	}
	for name, mutate := range containerCases {
		cases[name] = func(d map[string]any) { mutate(d["spec"].(map[string]any)["container"].(map[string]any)) }
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeJSON(mutated(t, "vaultwarden", mutate)); err == nil {
				t.Fatal("invalid resource was accepted")
			}
		})
	}
}

func TestRejectInsecureBackupConfiguration(t *testing.T) {
	for _, u := range []string{
		"http://backup.example.com/vault", "https://user:secret@backup.example.com/vault",
		"https://backup.example.com/../vault", "https://backup.example.com/%2e%2e/vault",
		"https://backup.example.com/vault?password=secret", "https://backup.example.com/vault#fragment",
		"https://backup.example.com:70000/vault", "https://backup.example.com/",
	} {
		b := mutated(t, "backup-destination", func(d map[string]any) { d["spec"].(map[string]any)["url"] = u })
		if _, err := DecodeJSON(b); err == nil {
			t.Fatalf("accepted unsafe destination: %s", u)
		}
	}
	for _, field := range []string{"tlsCertSecret", "tlsKeySecret", "htpasswdSecret", "quotaBytes", "appendOnly"} {
		t.Run(field, func(t *testing.T) {
			b := mutated(t, "backup-repository", func(d map[string]any) { delete(d["spec"].(map[string]any), field) })
			if _, err := DecodeJSON(b); err == nil {
				t.Fatal("accepted incomplete repository")
			}
		})
	}
}

func TestStrictYAML(t *testing.T) {
	b := string(fixture(t, "vaultwarden"))
	cases := map[string]string{
		"multiple documents": b + "\n---\n" + b,
		"duplicate field":    strings.Replace(b, "  state: running", "  state: running\n  state: suspended", 1),
		"anchor":             strings.Replace(b, "  state: running", "  state: &state running", 1),
		"alias":              strings.Replace(b, "  state: running", "  state: *missing", 1),
		"custom tag":         strings.Replace(b, "  state: running", "  state: !secret running", 1),
		"numeric map key":    strings.Replace(b, "      DOMAIN:", "      123:", 1),
		"merge key":          strings.Replace(b, "  state: running", "  <<: {state: running}", 1),
		"secret type error":  strings.Replace(b, "      DOMAIN: https://vault.example.com", "      DOMAIN: {private: do-not-leak-this}", 1),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Decode(strings.NewReader(input))
			if err == nil {
				t.Fatal("invalid YAML was accepted")
			}
			if strings.Contains(err.Error(), "do-not-leak-this") {
				t.Fatal("secret leaked in validation error")
			}
		})
	}
}

func TestReferencesAndOptionalBackup(t *testing.T) {
	b := mutated(t, "vaultwarden", func(d map[string]any) { delete(d["spec"].(map[string]any), "backup") })
	r, err := DecodeJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	refs := CollectReferences(r)
	if !reflect.DeepEqual(refs.Secrets, []string{"vault-admin-token"}) || len(refs.Destinations) != 0 {
		t.Fatalf("unexpected references: %+v", refs)
	}
}

func TestURLDelimitersAndMountOverlap(t *testing.T) {
	for _, suffix := range []string{"?", "#"} {
		b := mutated(t, "vaultwarden", func(d map[string]any) {
			h := d["spec"].(map[string]any)["container"].(map[string]any)["healthcheck"].(map[string]any)
			h["url"] = h["url"].(string) + suffix
		})
		if _, err := DecodeJSON(b); err == nil {
			t.Fatal("health URL with query/fragment delimiter accepted")
		}
		b = mutated(t, "backup-destination", func(d map[string]any) {
			s := d["spec"].(map[string]any)
			s["url"] = s["url"].(string) + suffix
		})
		if _, err := DecodeJSON(b); err == nil {
			t.Fatal("destination URL with query/fragment delimiter accepted")
		}
	}
	b := mutated(t, "vaultwarden", func(d map[string]any) {
		s := d["spec"].(map[string]any)
		s["data"] = append(s["data"].([]any), map[string]any{"id": "nested"})
		c := s["container"].(map[string]any)
		c["mounts"] = append(c["mounts"].([]any), map[string]any{"data": "nested", "target": "/data/attachments"})
	})
	if _, err := DecodeJSON(b); err == nil {
		t.Fatal("overlapping data mounts accepted")
	}
}

func TestIDBoundaries(t *testing.T) {
	for _, id := range []string{"a", "vps-1", strings.Repeat("a", 64)} {
		if err := ValidateID(id); err != nil {
			t.Fatalf("valid id rejected: %v", err)
		}
	}
	for _, id := range []string{"", ".", "..", "-a", "a-", "UPPER", "with/slash", strings.Repeat("a", 65)} {
		if ValidateID(id) == nil {
			t.Fatal("invalid id accepted")
		}
	}
}
