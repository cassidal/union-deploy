// Package inventory stores connection metadata, never key contents.
package inventory

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/wire"
)

type Host struct {
	Name           string `json:"name"`
	Address        string `json:"address"`
	User           string `json:"user"`
	Port           uint16 `json:"port"`
	IdentityFile   string `json:"identityFile"`
	KnownHostsFile string `json:"knownHostsFile"`
}
type Inventory struct {
	Version int    `json:"version"`
	Hosts   []Host `json:"hosts"`
}

var username = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$`)
var dns = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}$`)

func (h Host) Validate() error {
	if spec.ValidateID(h.Name) != nil || !username.MatchString(h.User) || h.Port == 0 {
		return errors.New("invalid host name, user or port")
	}
	if net.ParseIP(h.Address) == nil {
		if !dns.MatchString(h.Address) {
			return errors.New("invalid host address")
		}
		for _, label := range strings.Split(strings.TrimSuffix(h.Address, "."), ".") {
			if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
				return errors.New("invalid host address")
			}
		}
	}
	for _, path := range []string{h.IdentityFile, h.KnownHostsFile} {
		// OpenSSH expands percent tokens and environment variables in some options.
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n\t%$\"\\") {
			return errors.New("SSH file paths must be absolute and contain no expansion or control characters")
		}
		for _, r := range path {
			if r < 32 || r == 127 {
				return errors.New("invalid SSH file path")
			}
		}
	}
	return nil
}

func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "union", "hosts.json"), nil
}

func Read(path string) (Inventory, error) {
	result := Inventory{Version: 1, Hosts: []Host{}}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return result, privatefs.ErrUnsafePath
	}
	if _, err := os.Lstat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
		return result, nil
	} else if err != nil {
		return result, err
	}
	if err := privatefs.CheckPath(filepath.Dir(path), true); err != nil {
		return result, err
	}
	f, err := privatefs.File(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	defer f.Close()
	b, err := wire.Read(f)
	if err != nil {
		return result, err
	}
	if err := wire.DecodeJSON(b, &result); err != nil {
		return Inventory{}, errors.New("invalid inventory")
	}
	if result.Version != 1 {
		return Inventory{}, errors.New("unsupported inventory version")
	}
	names := map[string]bool{}
	for _, h := range result.Hosts {
		if err := h.Validate(); err != nil {
			return Inventory{}, err
		}
		if names[h.Name] {
			return Inventory{}, errors.New("duplicate inventory host")
		}
		names[h.Name] = true
	}
	return result, nil
}

func Add(path string, host Host) error {
	if err := host.Validate(); err != nil {
		return err
	}
	return update(path, func(inv *Inventory) error {
		for _, h := range inv.Hosts {
			if h.Name == host.Name {
				return errors.New("host already exists")
			}
		}
		inv.Hosts = append(inv.Hosts, host)
		sort.Slice(inv.Hosts, func(i, j int) bool { return inv.Hosts[i].Name < inv.Hosts[j].Name })
		return nil
	})
}

func Remove(path string, host Host) error {
	return update(path, func(inv *Inventory) error {
		for i, h := range inv.Hosts {
			if h == host {
				inv.Hosts = append(inv.Hosts[:i], inv.Hosts[i+1:]...)
				return nil
			}
		}
		return errors.New("host missing or changed")
	})
}

func update(path string, change func(*Inventory) error) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return privatefs.ErrUnsafePath
	}
	dir := filepath.Dir(path)
	if err := privatefs.Directory(dir); err != nil {
		return err
	}
	lock, err := privatefs.Lock(path + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	inv, err := Read(path)
	if err != nil {
		return err
	}
	if err := change(&inv); err != nil {
		return err
	}
	b, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		return err
	}
	if len(b) > 1<<20 {
		return errors.New("inventory exceeds size limit")
	}
	f, err := os.CreateTemp(dir, ".hosts-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return privatefs.SyncDir(dir)
}

func Lookup(path, name string) (Host, error) {
	inv, err := Read(path)
	if err != nil {
		return Host{}, err
	}
	for _, h := range inv.Hosts {
		if h.Name == name {
			return h, nil
		}
	}
	return Host{}, errors.New("host not found in inventory")
}
