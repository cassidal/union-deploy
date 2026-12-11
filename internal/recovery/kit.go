// Package recovery owns portable, recipient-encrypted disaster recovery kits.
package recovery

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/nacl/box"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
	"uniondeploy/internal/wire"
)

const MaxKitBytes = 512 << 10

var ErrKit = errors.New("recovery_kit_invalid_or_unavailable")

type Destination struct {
	ID           string                     `json:"id"`
	Generation   uint64                     `json:"generation"`
	RepositoryID string                     `json:"repositoryID"`
	Spec         spec.BackupDestinationSpec `json:"spec"`
	Secrets      map[string]string          `json:"secrets"`
}
type Kit struct {
	Version      string        `json:"version"`
	CreatedAt    string        `json:"createdAt"`
	Owner        string        `json:"owner"`
	NepodID      string        `json:"nepodID"`
	Destinations []Destination `json:"destinations"`
}
type Sealed struct {
	Version    string `json:"version"`
	Recipient  string `json:"recipient"`
	Ciphertext []byte `json:"ciphertext"`
}

func Keygen() (public, private []byte, err error) {
	p, s, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, ErrKit
	}
	return p[:], s[:], nil
}
func Seal(k Kit, public []byte) (Sealed, error) {
	if len(public) != 32 {
		return Sealed{}, ErrKit
	}
	recipient, err := ecdh.X25519().NewPublicKey(public)
	if err != nil {
		return Sealed{}, ErrKit
	}
	check, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return Sealed{}, ErrKit
	}
	if _, err = check.ECDH(recipient); err != nil {
		return Sealed{}, ErrKit
	}
	var key [32]byte
	copy(key[:], public)
	raw, err := json.Marshal(k)
	if err != nil || len(raw) > MaxKitBytes {
		return Sealed{}, ErrKit
	}
	ciphertext, err := box.SealAnonymous(nil, raw, &key, rand.Reader)
	if err != nil {
		return Sealed{}, ErrKit
	}
	return Sealed{Version: "union-recovery/sealed-v1", Recipient: fmt.Sprintf("%x", sha256.Sum256(public)), Ciphertext: ciphertext}, nil
}
func Open(s Sealed, public, private []byte) (Kit, error) {
	var k Kit
	if len(public) != 32 || len(private) != 32 || s.Version != "union-recovery/sealed-v1" || s.Recipient != fmt.Sprintf("%x", sha256.Sum256(public)) || len(s.Ciphertext) > MaxKitBytes+box.AnonymousOverhead {
		return k, ErrKit
	}
	var p, q [32]byte
	copy(p[:], public)
	copy(q[:], private)
	raw, ok := box.OpenAnonymous(nil, s.Ciphertext, &p, &q)
	if !ok || wire.DecodeJSON(raw, &k) != nil || k.Version != "union-recovery/v1" || k.CreatedAt == "" || (len(k.Owner) != 32 || !spec.ValidSHA256(k.Owner+k.Owner)) || spec.ValidateID(k.NepodID) != nil || len(k.Destinations) == 0 || len(k.Destinations) > 64 {
		return Kit{}, ErrKit
	}
	if _, err := time.Parse(time.RFC3339Nano, k.CreatedAt); err != nil {
		return Kit{}, ErrKit
	}
	seen := map[string]bool{}
	for _, d := range k.Destinations {
		doc := spec.BackupDestination{APIVersion: spec.APIVersion, Kind: spec.KindBackupDestination, Metadata: spec.Metadata{ID: d.ID}, Spec: d.Spec}
		b, _ := json.Marshal(doc)
		_, err := spec.DecodeJSON(b)
		if err != nil || seen[d.ID] || d.Generation == 0 || !spec.ValidSHA256(d.RepositoryID) {
			return Kit{}, ErrKit
		}
		seen[d.ID] = true
		refs := spec.CollectReferences(&doc).Secrets
		if len(d.Secrets) != len(refs) {
			return Kit{}, ErrKit
		}
		for _, ref := range refs {
			v, ok := d.Secrets[ref]
			if !ok || len(v) == 0 || len(v) > secrets.MaxSecretBytes {
				return Kit{}, ErrKit
			}
		}
	}
	return k, nil
}
func Export(ctx context.Context, s *store.Store, checker secrets.Checker, id string, public []byte) (Sealed, error) {
	resource, err := s.Resource(ctx, state.ResourceRef{Kind: spec.KindNepod, ID: id})
	if err != nil {
		return Sealed{}, err
	}
	decoded, err := spec.DecodeJSON(resource.Document)
	if err != nil {
		return Sealed{}, ErrKit
	}
	n, ok := decoded.(*spec.Nepod)
	if !ok || n.Spec.Backup == nil || len(n.Spec.Backup.Destinations) == 0 {
		return Sealed{}, ErrKit
	}
	owner, err := s.RuntimeOwner(ctx)
	if err != nil {
		return Sealed{}, err
	}
	k := Kit{Version: "union-recovery/v1", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), Owner: owner, NepodID: id}
	for _, id := range n.Spec.Backup.Destinations {
		resource, err := s.Resource(ctx, state.ResourceRef{Kind: spec.KindBackupDestination, ID: id})
		if err != nil || resource.AppliedGeneration != resource.Generation {
			return Sealed{}, ErrKit
		}
		doc, err := spec.DecodeJSON(resource.Document)
		if err != nil {
			return Sealed{}, ErrKit
		}
		dest := doc.(*spec.BackupDestination)
		repositoryID, err := s.DestinationRepository(ctx, id, resource.Generation)
		if err != nil {
			return Sealed{}, ErrKit
		}
		d := Destination{ID: id, Generation: resource.Generation, RepositoryID: repositoryID, Spec: dest.Spec, Secrets: map[string]string{}}
		for _, ref := range spec.CollectReferences(dest).Secrets {
			value, err := checker.Environment(ctx, ref)
			if err != nil {
				return Sealed{}, ErrKit
			}
			d.Secrets[ref] = value
		}
		k.Destinations = append(k.Destinations, d)
	}
	return Seal(k, public)
}

// WriteNew never overwrites a key or kit. Only sealed bytes/keys go here.
func WriteNew(path string, value any) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || privatefs.CheckPath(filepath.Dir(path), true) != nil {
		return ErrKit
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return ErrKit
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".recovery-")
	if err != nil {
		return ErrKit
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(raw, '\n'))
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = privatefs.RenameNew(f.Name(), path)
	}
	if err == nil {
		err = privatefs.SyncDir(filepath.Dir(path))
	}
	return err
}
func Read(path string, target any) error {
	f, err := privatefs.File(path, false)
	if err != nil {
		return ErrKit
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(raw) > 1<<20 || wire.DecodeJSON(raw, target) != nil {
		return ErrKit
	}
	return nil
}

// Keys are JSON/base64; the public key travels to A, the private key never does.
type PrivateKey struct {
	Public  []byte `json:"public"`
	Private []byte `json:"private"`
}
type PublicKey struct {
	Public []byte `json:"public"`
}
