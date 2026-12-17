/*
Copyright 2026 Nokia.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package keyring holds the AES keys used to encrypt and decrypt SensitiveConfig
// and TargetSnapshot payloads.
//
// The keyring is sourced from a projected Secret volume rather than read through
// the Kubernetes API. That keeps reading the keyring Secret out of the
// controller's RBAC and removes any dependency on manager start ordering.
//
// The mount is optional. A missing keyring is not an error at load time; the
// reconcilers that need one assert it during SetupWithManager (see
// ctrlconfig.ControllerConfig.RequireKeyRing), so the failure names the
// reconciler instead of surfacing as a nil keyring on the first Encrypt.
//
// Reloading is owned by KeyRing: FileWatcher (watcher.go) only decides when to
// reload, and Decrypt reloads on its own when it meets a key ID it does not
// hold. Either way the same code installs the keys, records the metrics and
// fires the rotation hook (OnRotate).
package keyring

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/henderiw/logger/log"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// DataKey is the file name inside the mounted keyring directory. It is also the
// Secret data key the volume projects from, so the two always agree.
const DataKey = "keyring.json"

// Key IDs are recorded on encrypted objects as the config.EncryptionKeyIDKey
// label, so they must be valid label values. parseKeyRing enforces that, so a
// bad ID is rejected on load rather than discovered on the first write.

// keySize is the only accepted key length: AES-256.
const keySize = 32

// ErrUnknownKeyID is returned by Decrypt when the payload references a key ID
// this keyring does not hold, even after re-reading the keyring file.
//
// Decrypt already handles the common cause: during rotation each replica picks
// up the new keyring independently (kubelet propagation is per node and takes
// up to ~60s), so a replica that is behind re-reads the file and retries before
// returning this. If it is still returned, either kubelet has not republished
// the volume on this node yet (requeue with backoff) or the key was retired
// while payloads still referenced it (re-resolve from the source).
var ErrUnknownKeyID = errors.New("unknown key ID")

// keyRingData is the JSON structure stored in the keyring file / Secret.
//
//	{
//	  "primary": "v2",
//	  "keys": {
//	    "v1": "base64-encoded-32-bytes...",
//	    "v2": "base64-encoded-32-bytes..."
//	  }
//	}
type keyRingData struct {
	Primary string            `json:"primary"`
	Keys    map[string]string `json:"keys"` // keyID → base64-encoded AES key
}

// KeyRing holds the set of AES keys used to encrypt and decrypt SensitiveConfig
// and TargetSnapshot payloads. It is loaded at startup and reloaded in place on
// rotation, so callers keep one pointer for the life of the process. All
// methods are safe for concurrent use.
type KeyRing struct {
	mu      sync.RWMutex
	primary string
	keys    map[string][]byte // keyID → raw AES key
	// lastHash is the SHA-256 of the bytes currently installed, so a reload of
	// unchanged bytes is a read and a compare, not a re-parse.
	lastHash [32]byte
	// lastFileReload throttles the reload Decrypt does on a key miss.
	lastFileReload time.Time
	// onRotate is called after the primary key ID changes. See OnRotate.
	onRotate func(oldPrimary, newPrimary string)

	// path is the backing file, set only by NewFromFile. Empty for keyrings
	// built from bytes, which makes file reloads a no-op.
	path string

	// reloadMu serializes installs, so compare, swap and the rotation hook
	// happen in order even when the watcher and Decrypt reload at once.
	reloadMu sync.Mutex
}

// NewFromFile loads a keyring from a file — the default, used with a projected
// Secret volume. A missing file is reported as an error wrapping
// fs.ErrNotExist, so callers can treat "not mounted" differently.
func NewFromFile(path string) (*KeyRing, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read keyring %q: %w", path, err)
	}
	kr := &KeyRing{path: path}
	if err := kr.LoadBytes(raw); err != nil {
		return nil, fmt.Errorf("load keyring %q: %w", path, err)
	}
	return kr, nil
}

// NewFromBytes loads a keyring from raw JSON. Useful for tests and for callers
// that obtain the bytes some other way — e.g. a Secret:
//
//	kr, err := keyring.NewFromBytes(secret.Data[keyring.DataKey])
//
// The package deliberately does not import corev1: extracting the data key is
// the caller's business, and keeping it out means the keyring has no Kubernetes
// dependency at all.
func NewFromBytes(raw []byte) (*KeyRing, error) {
	kr := &KeyRing{}
	if err := kr.LoadBytes(raw); err != nil {
		return nil, err
	}
	return kr, nil
}

// OnRotate registers fn to be called after the primary key ID changes, whatever
// triggered the reload (the file watcher, or Decrypt meeting an unknown key).
// Adding a key to the ring is not a rotation; promoting one is. It replaces any
// earlier fn.
//
// fn is called without the keyring lock held, but on the reloading goroutine,
// so it must not block: send on a buffered channel, or drop.
func (kr *KeyRing) OnRotate(fn func(oldPrimary, newPrimary string)) {
	kr.mu.Lock()
	defer kr.mu.Unlock()
	kr.onRotate = fn
}

// Path returns the backing file, or "" for a keyring built from bytes.
func (kr *KeyRing) Path() string { return kr.path }

// LoadBytes parses raw JSON and atomically installs it as the active key set.
// Identical bytes are a no-op.
//
// Parsing happens before the swap, so a malformed payload can never leave the
// keyring half-updated: on error the previous key set stays in place and the
// error is counted in sdc_keyring_reload_total.
func (kr *KeyRing) LoadBytes(raw []byte) error {
	return kr.install(context.Background(), raw)
}

// Reload re-reads the backing file and installs it if it changed. It is what
// FileWatcher calls on every event and poll tick. A keyring built from bytes
// has no file, so this is a no-op for it.
//
// A failed reload keeps the previous keys and is counted and logged: a typo'd
// Secret then looks like "rotation has not happened yet", and the metric is
// what makes that visible.
func (kr *KeyRing) Reload(ctx context.Context) error {
	if kr.path == "" {
		return nil
	}
	raw, err := os.ReadFile(kr.path)
	if err != nil {
		recordReload(resultReadError)
		log.FromContext(ctx).Error("cannot read keyring, keeping previous keyring", "keyring", kr.path, "err", err)
		return fmt.Errorf("read keyring %q: %w", kr.path, err)
	}
	return kr.install(ctx, raw)
}

// fileReloadThrottle bounds how often a key miss in Decrypt re-reads the file.
const fileReloadThrottle = time.Second

// reloadOnMiss re-reads the backing file after Decrypt met an unknown key ID,
// at most once per fileReloadThrottle. A miss usually means this replica is
// behind the current keyring, and reading the file is cheaper than waiting for
// the next watcher tick. It reports whether a reload was attempted.
func (kr *KeyRing) reloadOnMiss() bool {
	kr.mu.Lock()
	if kr.path == "" || time.Since(kr.lastFileReload) < fileReloadThrottle {
		kr.mu.Unlock()
		return false
	}
	kr.lastFileReload = time.Now()
	kr.mu.Unlock()

	// Errors are counted and logged by Reload; the caller reports the miss.
	_ = kr.Reload(context.Background())
	return true
}

// install is the single place where a key set is parsed, swapped in, recorded
// in the metrics and announced through onRotate.
func (kr *KeyRing) install(ctx context.Context, raw []byte) error {
	kr.reloadMu.Lock()
	defer kr.reloadMu.Unlock()

	h := sha256.Sum256(raw)
	kr.mu.RLock()
	unchanged := kr.keys != nil && h == kr.lastHash
	kr.mu.RUnlock()
	if unchanged {
		return nil
	}

	log := log.FromContext(ctx).With("keyring", kr.path)
	primary, keys, err := parseKeyRing(raw)
	if err != nil {
		recordReload(resultParseError)
		log.Error("cannot parse keyring, keeping previous keyring", "primary", kr.PrimaryID(), "err", err)
		return err
	}

	kr.mu.Lock()
	oldPrimary := kr.primary
	kr.primary, kr.keys, kr.lastHash = primary, keys, h
	onRotate := kr.onRotate
	kr.mu.Unlock()

	recordReload(resultOK)
	recordKeyRing(kr)

	switch {
	case oldPrimary == "":
		// Initial load: the caller logs it with its own context.
	case oldPrimary == primary:
		log.Info("keyring reloaded", "primary", primary, "keys", kr.KeyIDs())
	default:
		log.Info("keyring primary rotated", "from", oldPrimary, "to", primary, "keys", kr.KeyIDs())
		if onRotate != nil {
			onRotate(oldPrimary, primary)
		}
	}
	return nil
}

// parseKeyRing validates and decodes the keyring JSON. Pure: no receiver, no
// lock, no side effects.
func parseKeyRing(raw []byte) (string, map[string][]byte, error) {
	var data keyRingData
	if err := json.Unmarshal(raw, &data); err != nil {
		return "", nil, fmt.Errorf("unmarshal keyring: %w", err)
	}
	if data.Primary == "" {
		return "", nil, errors.New("keyring has no primary key")
	}
	if len(data.Keys) == 0 {
		return "", nil, errors.New("keyring has no keys")
	}

	keys := make(map[string][]byte, len(data.Keys))
	for id, b64 := range data.Keys {
		if errs := validation.IsValidLabelValue(id); len(errs) > 0 {
			return "", nil, fmt.Errorf(
				"keyID %q is not a valid label value (%s) — key IDs are recorded on objects as the %s label",
				id, strings.Join(errs, "; "), config.EncryptionKeyIDKey,
			)
		}
		key, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return "", nil, fmt.Errorf("keyID %q: base64 decode: %w", id, err)
		}
		if len(key) != keySize {
			return "", nil, fmt.Errorf("keyID %q: key must be %d bytes (AES-256), got %d", id, keySize, len(key))
		}
		keys[id] = key
	}

	if _, ok := keys[data.Primary]; !ok {
		return "", nil, fmt.Errorf("primary keyID %q not found in keys", data.Primary)
	}
	return data.Primary, keys, nil
}

// PrimaryID returns the current primary key ID.
func (kr *KeyRing) PrimaryID() string {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	return kr.primary
}

// KeyIDs returns all key IDs currently held, sorted. Used for logging and for
// the rotation drain metric.
func (kr *KeyRing) KeyIDs() []string {
	kr.mu.RLock()
	ids := make([]string, 0, len(kr.keys))
	for id := range kr.keys {
		ids = append(ids, id)
	}
	kr.mu.RUnlock()

	sort.Strings(ids)
	return ids
}

// Has reports whether the keyring holds the given key ID. Lets callers
// distinguish "not yet propagated" from a genuine decrypt failure without
// attempting the decrypt.
func (kr *KeyRing) Has(keyID string) bool {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	_, ok := kr.keys[keyID]
	return ok
}

// NeedsReencryption reports whether the payload was encrypted with a key that is
// no longer primary — i.e. it should be re-encrypted. Safe to call without
// decrypting.
func (kr *KeyRing) NeedsReencryption(payload configv1.EncryptedPayload) bool {
	if payload.KeyID == "" {
		// Empty KeyID = old payload with data: null. Force re-resolution so the
		// Resolver writes a proper encrypted payload.
		return true
	}
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	return payload.KeyID != kr.primary
}

// Encrypt encrypts plaintext with the current primary key using AES-GCM and
// returns an EncryptedPayload with KeyID and Data populated.
//
// PlainHash is NOT set here — the caller sets it from the hash of the plaintext,
// so the hash is always of the original data.
func (kr *KeyRing) Encrypt(plaintext []byte) (configv1.EncryptedPayload, error) {
	kr.mu.RLock()
	keyID := kr.primary
	key, ok := kr.keys[keyID]
	kr.mu.RUnlock()

	// Invariant: parseKeyRing guarantees primary ∈ keys. Checked anyway so a
	// future refactor that breaks it fails with a readable error rather than
	// "invalid key size 0".
	if !ok {
		return configv1.EncryptedPayload{},
			fmt.Errorf("primary keyID %q missing from keyring", keyID)
	}

	ct, err := aesGCMEncrypt(key, plaintext)
	if err != nil {
		return configv1.EncryptedPayload{}, fmt.Errorf("encrypt: %w", err)
	}

	return configv1.EncryptedPayload{
		KeyID: keyID,
		Data:  ct,
		// PlainHash set by caller
	}, nil
}

// Decrypt decrypts the payload using the key identified by payload.KeyID.
//
// If that key is not held, Decrypt re-reads the keyring file (throttled) and
// tries once more, so a replica that is behind on a rotation catches up without
// the caller doing anything. Only if the key is still missing does it return an
// error wrapping ErrUnknownKeyID.
func (kr *KeyRing) Decrypt(payload configv1.EncryptedPayload) ([]byte, error) {
	if payload.KeyID == "" || len(payload.Data) == 0 {
		return nil, errors.New("payload has no key ID or data")
	}

	key, primary, ok := kr.lookup(payload.KeyID)
	if !ok && kr.reloadOnMiss() {
		key, primary, ok = kr.lookup(payload.KeyID)
	}
	if !ok {
		return nil, fmt.Errorf(
			"%w %q (primary is %q): either this replica has not picked up the rotated keyring yet, or the key was retired while payloads still referenced it",
			ErrUnknownKeyID, payload.KeyID, primary,
		)
	}

	plain, err := aesGCMDecrypt(key, payload.Data)
	if err != nil {
		return nil, fmt.Errorf("decrypt keyID %q: %w", payload.KeyID, err)
	}
	return plain, nil
}

// lookup returns the key for keyID and the current primary.
func (kr *KeyRing) lookup(keyID string) ([]byte, string, bool) {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	key, ok := kr.keys[keyID]
	return key, kr.primary, ok
}

// ── AES-GCM primitives ───────────────────────────────────────────────────────

// aesGCMEncrypt encrypts plaintext with AES-GCM.
// Output format: [ nonce (12 bytes) | ciphertext+tag ]
//
// No additional authenticated data is used: the ciphertext is not bound to the
// object that holds it. Binding it (e.g. to namespace/name) is a format change.
// It can be added later without a migration step of its own: a version field
// on EncryptedPayload (absent meaning "no AAD"), with NeedsReencryption also
// reporting old-version payloads, lets the existing re-encryption path move
// them over the same way it drains a retired key.
func aesGCMEncrypt(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	// Seal appends ciphertext+tag to nonce.
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

// aesGCMDecrypt decrypts AES-GCM ciphertext produced by aesGCMEncrypt.
func aesGCMDecrypt(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonceSize := gcm.NonceSize()
	if len(ciphertext) < nonceSize {
		return nil, fmt.Errorf("ciphertext too short (%d bytes)", len(ciphertext))
	}

	nonce, ct := ciphertext[:nonceSize], ciphertext[nonceSize:]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("authentication failed (wrong key or corrupted data): %w", err)
	}
	return plain, nil
}
