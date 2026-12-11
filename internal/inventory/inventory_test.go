package inventory

import (
	"os"
	"path/filepath"
	"testing"
)

func fixture() Host {
	return Host{Name: "vps-a", Address: "192.0.2.1", User: "root", Port: 22, IdentityFile: "/tmp/identity with spaces", KnownHostsFile: "/tmp/known hosts"}
}

func TestInventoryRoundtripAndSafety(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	path := filepath.Join(dir, "union", "hosts.json")
	h := fixture()
	if err := Add(path, h); err != nil {
		t.Fatal(err)
	}
	got, err := Lookup(path, h.Name)
	if err != nil || got != h {
		t.Fatalf("roundtrip: %+v %v", got, err)
	}
	if err := Add(path, h); err == nil {
		t.Fatal("duplicate overwrote host")
	}
	for _, p := range []string{path, path + ".lock"} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("file permissions")
		}
	}
	os.Chmod(path, 0644)
	if _, err := Read(path); err == nil {
		t.Fatal("public inventory accepted")
	}
	os.Chmod(path, 0600)
	other := filepath.Join(filepath.Dir(path), "alias.json")
	os.Symlink(path, other)
	if err := Add(other, Host{Name: "other", Address: h.Address, User: h.User, Port: h.Port, IdentityFile: h.IdentityFile, KnownHostsFile: h.KnownHostsFile}); err == nil {
		t.Fatal("symlink overwritten")
	}
	os.WriteFile(path, []byte(`{"version":99,"hosts":[]}`), 0600)
	if err := Add(path, h); err == nil {
		t.Fatal("future inventory replaced")
	}
}

func TestConnectionFieldsCannotBecomeSSHOptions(t *testing.T) {
	for _, field := range []string{"address", "user", "identity", "known-hosts"} {
		for _, value := range []string{"-oProxyCommand=sh", "root@server", "host;touch /tmp/x", "/tmp/key\nmalicious", "/tmp/%h", "/tmp/${HOME}/key", "/tmp/\"key"} {
			h := fixture()
			switch field {
			case "address":
				h.Address = value
			case "user":
				h.User = value
			case "identity":
				h.IdentityFile = value
			case "known-hosts":
				h.KnownHostsFile = value
			}
			if err := h.Validate(); err == nil {
				t.Errorf("unsafe %s accepted: %q", field, value)
			}
		}
	}
	for _, address := range []string{"example.com", "127.0.0.1", "2001:db8::1"} {
		h := fixture()
		h.Address = address
		if err := h.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}
