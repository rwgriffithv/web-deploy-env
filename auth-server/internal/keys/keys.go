// Package keys owns the auth server's Ed25519 signing keys and JWKS material.
// Private keys are files in AUTH_KEY_DIR, never database rows. The service
// self-initializes an empty directory and fails closed on corrupt metadata.
package keys

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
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
	raw, err := os.ReadFile(filepath.Join(dir, metadataFile))
	if errors.Is(err, os.ErrNotExist) {
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			return nil, fmt.Errorf("read key directory: %w", readErr)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".pem") || strings.HasSuffix(entry.Name(), ".tmp") {
				return nil, errors.New("key files exist without key metadata; restore a backup or recreate the key directory")
			}
		}
		if err := m.initialize(time.Now().Unix()); err != nil {
			return nil, err
		}
		return m, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read key metadata: %w", err)
	}
	if err := json.Unmarshal(raw, &m.meta); err != nil {
		return nil, fmt.Errorf("parse key metadata: %w", err)
	}
	if m.meta.Version != 1 {
		return nil, fmt.Errorf("unsupported key metadata version %d", m.meta.Version)
	}
	if m.meta.ActiveKID == "" {
		return nil, errors.New("key metadata has no active key; restore a backup or recreate the key directory")
	}
	foundActive := false
	for _, entry := range m.meta.Keys {
		if entry.KID == m.meta.ActiveKID && entry.Status == StatusActive {
			foundActive = true
		}
		key, err := readPrivateKey(filepath.Join(dir, entry.KID+".pem"))
		if err != nil {
			return nil, fmt.Errorf("load key %s: %w", entry.KID, err)
		}
		m.privs[entry.KID] = key
	}
	if !foundActive {
		return nil, errors.New("key metadata active key is missing or not active")
	}
	return m, nil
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

func readPrivateKey(path string) (ed25519.PrivateKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("private key permissions are too open (%o); expected 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" {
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
	return key, nil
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
	raw, err := json.MarshalIndent(m.meta, "", "  ")
	if err != nil {
		return fmt.Errorf("encode key metadata: %w", err)
	}
	raw = append(raw, '\n')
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
	if len(public) != ed25519.PublicKeySize {
		return "", errors.New("invalid Ed25519 public key")
	}
	canonical, err := json.Marshal(struct {
		Crv string `json:"crv"`
		Kty string `json:"kty"`
		X   string `json:"x"`
	}{
		Crv: "Ed25519",
		Kty: "OKP",
		X:   base64.RawURLEncoding.EncodeToString(public),
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	KID string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
}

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

// EmergencyRotate activates a new key and retires every prior key immediately.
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
	return entry, retired, nil
}

// Prune removes any key whose verification window has closed. A retiring key
// stays available until its retiresAt; a retired key is already unusable.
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
	m.meta.Keys = kept
	// Metadata is authoritative: update it before deleting key material so a
	// crash cannot leave metadata pointing at a missing private key.
	if err := m.writeMetadata(); err != nil {
		m.meta = original
		return 0, err
	}
	for _, kid := range removed {
		if err := os.Remove(filepath.Join(m.dir, kid+".pem")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return int64(len(removed)), err
		}
		delete(m.privs, kid)
	}
	return int64(len(removed)), nil
}
