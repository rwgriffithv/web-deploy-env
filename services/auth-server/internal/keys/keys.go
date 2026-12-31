// Package keys owns the auth server's Ed25519 signing keys and JWKS material.
// Private keys are files in AUTH_KEY_DIR, never database rows. The service
// self-initializes an empty directory and fails closed on corrupt metadata or
// unexpected key files.
package keys

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	authkitjwks "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwks"
)

const metadataFile = "keys.json"

type Status string

const (
	StatusActive   Status = "active"
	StatusRetiring Status = "retiring"
	StatusRetired  Status = "retired"
)

type KeyMeta struct {
	KID         string `json:"kid"`
	Status      Status `json:"status"`
	CreatedAt   int64  `json:"createdAt"`
	ActivatedAt int64  `json:"activatedAt"`
	RetiresAt   *int64 `json:"retiresAt,omitempty"`
}

type metadata struct {
	Version   int       `json:"version"`
	ActiveKID string    `json:"activeKid"`
	Keys      []KeyMeta `json:"keys"`
}

type Manager struct {
	mu    sync.RWMutex
	dir   string
	meta  metadata
	privs map[string]ed25519.PrivateKey
}

// Open loads or initializes the key directory.
func Open(dir string) (*Manager, error) {
	if dir == "" {
		return nil, errors.New("auth key directory is not configured")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create key directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("secure key directory: %w", err)
	}
	m := &Manager{dir: dir, privs: map[string]ed25519.PrivateKey{}}
	metaPath := filepath.Join(dir, metadataFile)
	_, err := checkRegularSecretFile(metaPath, "key metadata")
	if errors.Is(err, os.ErrNotExist) {
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			return nil, fmt.Errorf("read key directory: %w", readErr)
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasSuffix(name, ".pem") || strings.HasSuffix(name, ".tmp") {
				return nil, errors.New("key files exist without key metadata; restore a backup or recreate the key directory")
			}
		}
		if err := m.initialize(time.Now().Unix()); err != nil {
			return nil, err
		}
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, fmt.Errorf("read key metadata: %w", err)
	}
	meta, err := decodeMetadata(raw)
	if err != nil {
		return nil, err
	}
	m.meta = meta
	now := time.Now().Unix()
	for _, entry := range meta.Keys {
		path := filepath.Join(dir, entry.KID+".pem")
		switch entry.Status {
		case StatusActive:
			key, err := loadPrivateKeyFile(path, entry.KID)
			if err != nil {
				return nil, fmt.Errorf("load key %s: %w", entry.KID, err)
			}
			m.privs[entry.KID] = key
		case StatusRetiring:
			if entry.RetiresAt != nil && now < *entry.RetiresAt {
				key, err := loadPrivateKeyFile(path, entry.KID)
				if err != nil {
					return nil, fmt.Errorf("load key %s: %w", entry.KID, err)
				}
				m.privs[entry.KID] = key
			} else if err := checkOptionalKeyFile(path, entry.KID); err != nil {
				return nil, fmt.Errorf("check key %s: %w", entry.KID, err)
			}
		case StatusRetired:
			if err := checkOptionalKeyFile(path, entry.KID); err != nil {
				return nil, fmt.Errorf("check key %s: %w", entry.KID, err)
			}
		}
	}
	if err := validateDirectoryEntries(dir, meta); err != nil {
		return nil, err
	}
	return m, nil
}

func decodeMetadata(raw []byte) (metadata, error) {
	var meta metadata
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&meta); err != nil {
		return metadata{}, fmt.Errorf("parse key metadata: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return metadata{}, errors.New("parse key metadata: trailing data")
	}
	canonical, err := encodeMetadata(meta)
	if err != nil {
		return metadata{}, err
	}
	if !bytes.Equal(raw, canonical) {
		return metadata{}, errors.New("parse key metadata: metadata is not canonical JSON")
	}
	if err := validateMetadata(meta); err != nil {
		return metadata{}, err
	}
	return meta, nil
}

func encodeMetadata(meta metadata) ([]byte, error) {
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode key metadata: %w", err)
	}
	return append(raw, '\n'), nil
}

func validKID(kid string) bool {
	if len(kid) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(kid)
	if err != nil || len(decoded) != 32 {
		return false
	}
	return base64.RawURLEncoding.EncodeToString(decoded) == kid
}

func validateMetadata(meta metadata) error {
	if meta.Version != 1 {
		return fmt.Errorf("unsupported key metadata version %d", meta.Version)
	}
	if meta.ActiveKID == "" {
		return errors.New("key metadata has no active key; restore a backup or recreate the key directory")
	}
	if len(meta.Keys) == 0 {
		return errors.New("key metadata active key is missing or not active")
	}
	seen := make(map[string]struct{}, len(meta.Keys))
	active := 0
	activeMatches := false
	for _, entry := range meta.Keys {
		if !validKID(entry.KID) {
			return fmt.Errorf("key metadata has invalid kid %q", entry.KID)
		}
		if _, duplicate := seen[entry.KID]; duplicate {
			return fmt.Errorf("key metadata has duplicate kid %s", entry.KID)
		}
		seen[entry.KID] = struct{}{}
		switch entry.Status {
		case StatusActive, StatusRetiring, StatusRetired:
		default:
			return fmt.Errorf("key metadata entry %s has invalid status %q", entry.KID, entry.Status)
		}
		if entry.CreatedAt < 0 {
			return fmt.Errorf("key metadata entry %s has invalid createdAt", entry.KID)
		}
		if entry.ActivatedAt < entry.CreatedAt {
			return fmt.Errorf("key metadata entry %s has activatedAt before createdAt", entry.KID)
		}
		if entry.RetiresAt != nil && *entry.RetiresAt < entry.ActivatedAt {
			return fmt.Errorf("key metadata entry %s has retiresAt before activatedAt", entry.KID)
		}
		if entry.Status == StatusActive {
			if entry.RetiresAt != nil {
				return fmt.Errorf("key metadata active entry %s must not have retiresAt", entry.KID)
			}
			active++
			if active > 1 {
				return errors.New("key metadata has multiple active keys")
			}
			if entry.KID == meta.ActiveKID {
				activeMatches = true
			}
			continue
		}
		if entry.RetiresAt == nil {
			return fmt.Errorf("key metadata entry %s is %s without retiresAt", entry.KID, entry.Status)
		}
	}
	if active == 0 || !activeMatches {
		return errors.New("key metadata active key is missing or not active")
	}
	return nil
}

func checkRegularSecretFile(path, label string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular non-symlink file", label)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s permissions are too open (%o); expected 0600", label, info.Mode().Perm())
	}
	return info, nil
}

func loadPrivateKeyFile(path, kid string) (ed25519.PrivateKey, error) {
	if _, err := checkRegularSecretFile(path, "private key "+kid); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("invalid private key PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not Ed25519")
	}
	public, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("private key has no Ed25519 public key")
	}
	thumbprint, err := Thumbprint(public)
	if err != nil {
		return nil, err
	}
	if thumbprint != kid {
		return nil, fmt.Errorf("private key thumbprint %s does not match kid", thumbprint)
	}
	return key, nil
}

func checkOptionalKeyFile(path, kid string) error {
	_, err := checkRegularSecretFile(path, "private key "+kid)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func validateDirectoryEntries(dir string, meta metadata) error {
	referenced := make(map[string]struct{}, len(meta.Keys))
	for _, entry := range meta.Keys {
		referenced[entry.KID+".pem"] = struct{}{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read key directory: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == metadataFile {
			continue
		}
		if strings.HasSuffix(name, ".tmp") {
			return fmt.Errorf("unexpected temporary file %s in key directory", name)
		}
		if strings.HasSuffix(name, ".pem") {
			if _, ok := referenced[name]; !ok {
				return fmt.Errorf("unreferenced key file %s; restore a backup or remove the orphan", name)
			}
		}
	}
	return nil
}

func (m *Manager) initialize(now int64) error {
	kid, key, err := generate()
	if err != nil {
		return err
	}
	m.meta = metadata{
		Version:   1,
		ActiveKID: kid,
		Keys: []KeyMeta{{
			KID:         kid,
			Status:      StatusActive,
			CreatedAt:   now,
			ActivatedAt: now,
		}},
	}
	m.privs[kid] = key
	if err := m.writePrivateKey(kid, key); err != nil {
		return err
	}
	return m.writeMetadata()
}

func generate() (string, ed25519.PrivateKey, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, fmt.Errorf("generate Ed25519 key: %w", err)
	}
	kid, err := Thumbprint(public)
	if err != nil {
		return "", nil, err
	}
	return kid, private, nil
}

func (m *Manager) writePrivateKey(kid string, key ed25519.PrivateKey) error {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("marshal private key: %w", err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if block == nil {
		return errors.New("encode private key")
	}
	path := filepath.Join(m.dir, kid+".pem")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, block, 0o600); err != nil {
		return fmt.Errorf("write private key: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fmt.Errorf("secure private key: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("install private key: %w", err)
	}
	return nil
}

func (m *Manager) writeMetadata() error {
	raw, err := encodeMetadata(m.meta)
	if err != nil {
		return err
	}
	path := filepath.Join(m.dir, metadataFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write key metadata: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fmt.Errorf("secure key metadata: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("install key metadata: %w", err)
	}
	return nil
}

// Thumbprint returns the RFC 7638 JWK thumbprint for an Ed25519 public key.
func Thumbprint(public ed25519.PublicKey) (string, error) {
	return authkitjwks.Thumbprint(public)
}

type JWK = authkitjwks.JWK

func (m *Manager) JWKS() []JWK {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []JWK{}
	for _, entry := range m.meta.Keys {
		if entry.Status == StatusRetired {
			continue
		}
		key := m.privs[entry.KID]
		if key == nil {
			continue
		}
		public := key.Public().(ed25519.PublicKey)
		out = append(out, JWK{
			Kty: "OKP",
			Crv: "Ed25519",
			X:   base64.RawURLEncoding.EncodeToString(public),
			KID: entry.KID,
			Alg: "EdDSA",
			Use: "sig",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].KID < out[j].KID })
	return out
}

func (m *Manager) ActiveKID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.meta.ActiveKID
}

func (m *Manager) Active() (string, ed25519.PrivateKey, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	key := m.privs[m.meta.ActiveKID]
	if key == nil {
		return "", nil, errors.New("active signing key is unavailable")
	}
	return m.meta.ActiveKID, key, nil
}

func (m *Manager) PublicKey(kid string) (ed25519.PublicKey, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	key := m.privs[kid]
	if key == nil {
		return nil, false
	}
	for _, entry := range m.meta.Keys {
		if entry.KID == kid && entry.Status != StatusRetired {
			return key.Public().(ed25519.PublicKey), true
		}
	}
	return nil, false
}

func (m *Manager) Keys() []KeyMeta {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]KeyMeta, len(m.meta.Keys))
	copy(out, m.meta.Keys)
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// Rotate generates a new active key and leaves the old active key in JWKS as
// retiring until retiresAt. Verifiers refresh on an unknown kid.
func (m *Manager) Rotate(now, retiresAt int64) (KeyMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kid, key, err := generate()
	if err != nil {
		return KeyMeta{}, err
	}
	previous := m.meta
	previous.Keys = append([]KeyMeta(nil), m.meta.Keys...)
	for i := range m.meta.Keys {
		if m.meta.Keys[i].Status == StatusActive {
			m.meta.Keys[i].Status = StatusRetiring
			retire := retiresAt
			m.meta.Keys[i].RetiresAt = &retire
		}
	}
	entry := KeyMeta{
		KID:         kid,
		Status:      StatusActive,
		CreatedAt:   now,
		ActivatedAt: now,
	}
	m.meta.Keys = append(m.meta.Keys, entry)
	m.meta.ActiveKID = kid
	m.privs[kid] = key
	if err := m.writePrivateKey(kid, key); err != nil {
		m.meta = previous
		delete(m.privs, kid)
		return KeyMeta{}, err
	}
	if err := m.writeMetadata(); err != nil {
		m.meta = previous
		delete(m.privs, kid)
		_ = os.Remove(filepath.Join(m.dir, kid+".pem"))
		return KeyMeta{}, err
	}
	return entry, nil
}

// EmergencyRotate activates a new key, retires every prior key immediately,
// and evicts all prior keys from memory once the new metadata is committed.
func (m *Manager) EmergencyRotate(now int64) (KeyMeta, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kid, key, err := generate()
	if err != nil {
		return KeyMeta{}, nil, err
	}
	previous := m.meta
	previous.Keys = append([]KeyMeta(nil), m.meta.Keys...)
	retired := []string{}
	for i := range m.meta.Keys {
		if m.meta.Keys[i].Status != StatusRetired {
			retired = append(retired, m.meta.Keys[i].KID)
			m.meta.Keys[i].Status = StatusRetired
			retire := now
			m.meta.Keys[i].RetiresAt = &retire
		}
	}
	entry := KeyMeta{
		KID:         kid,
		Status:      StatusActive,
		CreatedAt:   now,
		ActivatedAt: now,
	}
	m.meta.Keys = append(m.meta.Keys, entry)
	m.meta.ActiveKID = kid
	m.privs[kid] = key
	if err := m.writePrivateKey(kid, key); err != nil {
		m.meta = previous
		delete(m.privs, kid)
		return KeyMeta{}, nil, err
	}
	if err := m.writeMetadata(); err != nil {
		m.meta = previous
		delete(m.privs, kid)
		_ = os.Remove(filepath.Join(m.dir, kid+".pem"))
		return KeyMeta{}, nil, err
	}
	for prior := range m.privs {
		if prior != kid {
			delete(m.privs, prior)
		}
	}
	return entry, retired, nil
}

// CleanupRetiredKeyFiles unlinks the private key files of every retired entry.
// Emergency rotation calls it after database revocation; failures leave the
// retired metadata in place so GC can retry.
func (m *Manager) CleanupRetiredKeyFiles() error {
	m.mu.RLock()
	dir := m.dir
	kids := make([]string, 0, len(m.meta.Keys))
	for _, entry := range m.meta.Keys {
		if entry.Status == StatusRetired {
			kids = append(kids, entry.KID)
		}
	}
	m.mu.RUnlock()
	var errs []error
	for _, kid := range kids {
		path := filepath.Join(dir, kid+".pem")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove key %s: %w", kid, err))
		}
	}
	return errors.Join(errs...)
}

// Prune removes any key whose verification window has closed. A retiring key
// stays available until its retiresAt; a retired key is already unusable.
// Files are unlinked before metadata is committed so any failure can be
// retried by the next GC run with missing files tolerated.
func (m *Manager) Prune(now int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	original := m.meta
	original.Keys = append([]KeyMeta(nil), m.meta.Keys...)
	kept := make([]KeyMeta, 0, len(m.meta.Keys))
	removed := []string{}
	for _, entry := range m.meta.Keys {
		expired := entry.Status == StatusRetired ||
			(entry.Status == StatusRetiring && entry.RetiresAt != nil && *entry.RetiresAt <= now)
		if expired {
			removed = append(removed, entry.KID)
			continue
		}
		kept = append(kept, entry)
	}
	if len(removed) == 0 {
		return 0, nil
	}
	for _, kid := range removed {
		delete(m.privs, kid)
	}
	for _, kid := range removed {
		path := filepath.Join(m.dir, kid+".pem")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("remove key %s: %w", kid, err)
		}
	}
	m.meta.Keys = kept
	if err := m.writeMetadata(); err != nil {
		m.meta = original
		return 0, err
	}
	return int64(len(removed)), nil
}
