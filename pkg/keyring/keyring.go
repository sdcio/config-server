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
//
// # Payload format
//
// EncryptedPayload.Data is versioned. Format 1 is:
//
//	version (1 byte, 0x01) | key fingerprint (8 bytes) | nonce (12 bytes) | ciphertext | GCM tag (16 bytes)
//
// The version and fingerprint form a header that is authenticated as GCM
// additional data, so it cannot be altered without failing decryption. The
// fingerprint (see fingerprint) identifies the key material, not just the key
// ID: a payload written with a key that has since been replaced under the same
// ID fails with ErrKeyChanged instead of an opaque authentication error. A
// future format bumps the version byte; Decrypt rejects versions it does not
// know.
//
// A key ID must never be reused for different key material. A reload that
// tries to is rejected and the previous keys stay in place (see install).
package keyring

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// ErrKeyChanged is returned by Decrypt when the payload was written with
// different key material than the keyring now holds under the same key ID.
// The keyring rejects such a change on reload, so this means the key was
// replaced while the process was not running (or on another replica). The
// payload cannot be decrypted with the current key: restore the original key,
// or re-create the payload from its source.
var ErrKeyChanged = errors.New("key material changed")

const (
	// payloadV1 is the version byte of the current payload format.
	payloadV1 byte = 0x01
	// fingerprintSize is the length of the key fingerprint in the header.
	fingerprintSize = 8
	// headerSize is version + fingerprint.
	headerSize = 1 + fingerprintSize
	// fingerprintContext separates the fingerprint HMAC from any other use of
	// the key.
	fingerprintContext = "sdcio.dev/keyring/fingerprint/v1"
)

// keyEntry is one key of the ring.
type keyEntry struct {
	key []byte
	fp  [fingerprintSize]byte
}

// fingerprint identifies key material without revealing it: the first 8 bytes
// of HMAC-SHA256(key, fingerprintContext).
func fingerprint(key []byte) [fingerprintSize]byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(fingerprintContext))
	var fp [fingerprintSize]byte
	copy(fp[:], mac.Sum(nil))
	return fp
}

// keyRingData is the JSON structure stored in the keyring file / Secret.
//
//	{
//	  "primary": "v2",
//	  "keys": {
//	    "v1": "base64-encoded-32-bytes...",
//	    "v2": "base64-encoded-32-bytes..."
//	  },
//	  "hashKey": "base64-encoded-32-bytes..."
//	}
//
// keys are the encryption keys, which rotate. hashKey keys the fingerprints
// (see Fingerprint), which must stay the same across rotations, so it is a key
// of its own that does not rotate.
type keyRingData struct {
	Primary string            `json:"primary"`
	Keys    map[string]string `json:"keys"`    // keyID → base64-encoded AES key
	HashKey string            `json:"hashKey"` // base64-encoded HMAC key
}

// parsedKeyRing is a validated keyRingData.
type parsedKeyRing struct {
	primary string
	keys    map[string]keyEntry
	hashKey []byte
}

// KeyRing holds the set of AES keys used to encrypt and decrypt SensitiveConfig
// and TargetSnapshot payloads. It is loaded at startup and reloaded in place on
// rotation, so callers keep one pointer for the life of the process. All
// methods are safe for concurrent use.
type KeyRing struct {
	mu      sync.RWMutex
	primary string
	keys    map[string]keyEntry // keyID → key and its fingerprint
	// hashKey keys Fingerprint. It never changes once loaded, see
	// checkKeysUnchanged.
	hashKey []byte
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

	// reloadMu serializes reloads from reading the source to swapping the
	// keys, so bytes read earlier can never be installed over bytes read later,
	// even when the watcher and Decrypt reload at once. It is released before
	// the rotation hook runs.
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
	// No hook is registered yet, so this cannot fire OnRotate.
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
// fn is called after the reload has finished and every keyring lock is
// released, so it may call back into the KeyRing, Reload included. It runs on
// the reloading goroutine, so it must not block: send on a buffered channel,
// or drop. Reloads from different goroutines can call it concurrently, and two
// rotations in quick succession may be reported out of order: treat it as a
// "primary changed, resync" signal and read PrimaryID for the current state.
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
	return kr.reload(context.Background(), func() ([]byte, error) { return raw, nil })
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
	return kr.reload(ctx, func() ([]byte, error) {
		raw, err := os.ReadFile(kr.path)
		if err != nil {
			recordReload(resultReadError)
			log.FromContext(ctx).Error("cannot read keyring, keeping previous keyring", "keyring", kr.path, "err", err)
			return nil, fmt.Errorf("read keyring %q: %w", kr.path, err)
		}
		return raw, nil
	})
}

// pendingRotation is a primary change to report through the OnRotate hook.
type pendingRotation struct {
	fn       func(oldPrimary, newPrimary string)
	from, to string
}

// reload reads the key set and installs it under reloadMu, then fires the
// rotation hook once the lock is released. Reading inside the lock is what
// keeps an older read from being installed after a newer one; firing outside
// it is what lets the hook call back into the keyring.
func (kr *KeyRing) reload(ctx context.Context, read func() ([]byte, error)) error {
	rot, err := func() (*pendingRotation, error) {
		kr.reloadMu.Lock()
		defer kr.reloadMu.Unlock()
		raw, err := read()
		if err != nil {
			return nil, err
		}
		return kr.install(ctx, raw)
	}()
	if rot != nil {
		rot.fn(rot.from, rot.to)
	}
	return err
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

// install is the single place where a key set is parsed, checked against the
// current one, swapped in and recorded in the metrics. It returns the rotation
// to report, if any; reload fires it after releasing the lock. The caller must
// hold reloadMu.
func (kr *KeyRing) install(ctx context.Context, raw []byte) (*pendingRotation, error) {
	h := sha256.Sum256(raw)
	kr.mu.RLock()
	unchanged := kr.keys != nil && h == kr.lastHash
	kr.mu.RUnlock()
	if unchanged {
		return nil, nil
	}

	log := log.FromContext(ctx).With("keyring", kr.path)
	parsed, err := parseKeyRing(raw)
	if err != nil {
		recordReload(resultParseError)
		log.Error("cannot parse keyring, keeping previous keyring", "primary", kr.PrimaryID(), "err", err)
		return nil, err
	}
	if err := kr.checkKeysUnchanged(parsed); err != nil {
		recordReload(resultKeyChanged)
		log.Error("keyring changes the key material of an existing key ID, keeping previous keyring", "primary", kr.PrimaryID(), "err", err)
		return nil, err
	}

	kr.mu.Lock()
	oldPrimary := kr.primary
	primary := parsed.primary
	kr.primary, kr.keys, kr.hashKey, kr.lastHash = primary, parsed.keys, parsed.hashKey, h
	onRotate := kr.onRotate
	kr.mu.Unlock()

	recordReload(resultOK)
	recordKeyRing(kr)

	switch oldPrimary {
	case "":
		// Initial load: the caller logs it with its own context.
		return nil, nil
	case primary:
		log.Info("keyring reloaded", "primary", primary, "keys", kr.fingerprints())
		return nil, nil
	default:
		log.Info("keyring primary rotated", "from", oldPrimary, "to", primary, "keys", kr.fingerprints())
		if onRotate == nil {
			return nil, nil
		}
		return &pendingRotation{fn: onRotate, from: oldPrimary, to: primary}, nil
	}
}

// checkKeysUnchanged rejects a key set that keeps a key ID but changes its key
// material. Payloads written with the old material would become unreadable,
// and replicas that have and have not reloaded would disagree about what the
// ID means. Rotating means adding a new ID and promoting it.
//
// It also rejects a changed hashKey: every stored fingerprint would stop
// matching at once, so every Config would be resolved and transacted again.
// That is safe but heavy, so it is not something a reload does; a restart
// with the new hashKey does it deliberately.
func (kr *KeyRing) checkKeysUnchanged(next parsedKeyRing) error {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	if kr.hashKey != nil && !hmac.Equal(kr.hashKey, next.hashKey) {
		return fmt.Errorf("%w: hashKey changed — it must not change while running; restart to change it, which re-resolves and re-applies every Config once", ErrKeyChanged)
	}
	for id, e := range next.keys {
		if cur, ok := kr.keys[id]; ok && cur.fp != e.fp {
			return fmt.Errorf(
				"%w: keyID %q now has fingerprint %s, was %s — a key ID must never be reused for a different key; add the new key under a new ID and promote it",
				ErrKeyChanged, id, hex.EncodeToString(e.fp[:]), hex.EncodeToString(cur.fp[:]),
			)
		}
	}
	return nil
}

// parseKeyRing validates and decodes the keyring JSON. Pure: no receiver, no
// lock, no side effects.
func parseKeyRing(raw []byte) (parsedKeyRing, error) {
	var data keyRingData
	if err := json.Unmarshal(raw, &data); err != nil {
		return parsedKeyRing{}, fmt.Errorf("unmarshal keyring: %w", err)
	}
	if data.Primary == "" {
		return parsedKeyRing{}, errors.New("keyring has no primary key")
	}
	if len(data.Keys) == 0 {
		return parsedKeyRing{}, errors.New("keyring has no keys")
	}

	keys := make(map[string]keyEntry, len(data.Keys))
	for id, b64 := range data.Keys {
		if errs := validation.IsValidLabelValue(id); len(errs) > 0 {
			return parsedKeyRing{}, fmt.Errorf(
				"keyID %q is not a valid label value (%s) — key IDs are recorded on objects as the %s label",
				id, strings.Join(errs, "; "), config.EncryptionKeyIDKey,
			)
		}
		key, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return parsedKeyRing{}, fmt.Errorf("keyID %q: base64 decode: %w", id, err)
		}
		if len(key) != keySize {
			return parsedKeyRing{}, fmt.Errorf("keyID %q: key must be %d bytes (AES-256), got %d", id, keySize, len(key))
		}
		keys[id] = keyEntry{key: key, fp: fingerprint(key)}
	}

	if _, ok := keys[data.Primary]; !ok {
		return parsedKeyRing{}, fmt.Errorf("primary keyID %q not found in keys", data.Primary)
	}

	hashKey, err := parseHashKey(data.HashKey, keys)
	if err != nil {
		return parsedKeyRing{}, err
	}
	return parsedKeyRing{primary: data.Primary, keys: keys, hashKey: hashKey}, nil
}

// parseHashKey decodes the hashKey. It is required, and it must not be one of
// the encryption keys: one key material, one purpose.
func parseHashKey(b64 string, keys map[string]keyEntry) ([]byte, error) {
	if b64 == "" {
		return nil, errors.New("keyring has no hashKey: add one (32 random bytes, base64), see hack/keyring-secret.sh")
	}
	hashKey, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("hashKey: base64 decode: %w", err)
	}
	if len(hashKey) != keySize {
		return nil, fmt.Errorf("hashKey must be %d bytes, got %d", keySize, len(hashKey))
	}
	for id, e := range keys {
		if hmac.Equal(e.key, hashKey) {
			return nil, fmt.Errorf("hashKey is the same as the key %q: use its own random bytes", id)
		}
	}
	return hashKey, nil
}

// Fingerprint returns the keyed fingerprint of data: hex(HMAC-SHA256(hashKey,
// data)). It is what SensitiveConfigs and TargetSnapshots store to detect
// change (SecretKeyHashes, EncryptedPayload.PlainHash): equal inputs give equal
// fingerprints, but without the hashKey a fingerprint cannot be computed for a
// guess, so storing it in clear does not let anyone test candidate values (a
// device password, say) offline.
func (kr *KeyRing) Fingerprint(data []byte) string {
	kr.mu.RLock()
	key := kr.hashKey
	kr.mu.RUnlock()

	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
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

// fingerprints returns "keyID=fingerprint" for every key, sorted by key ID, for
// logging. The fingerprint identifies the key material without revealing it,
// so operators can tell two keys with the same ID apart.
func (kr *KeyRing) fingerprints() []string {
	kr.mu.RLock()
	out := make([]string, 0, len(kr.keys))
	for id, e := range kr.keys {
		out = append(out, id+"="+hex.EncodeToString(e.fp[:]))
	}
	kr.mu.RUnlock()

	sort.Strings(out)
	return out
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

// NeedsReencryption reports whether the payload is not in the form Encrypt
// would write now, so it should be rewritten. It reads only the payload's key
// ID and header and never decrypts, so it is cheap enough to run over every
// stored payload. It returns true when:
//
//   - the key ID is empty (an incomplete payload);
//   - the key ID is not the current primary (the primary rotated);
//   - the header is missing or has an older (or unknown) format version;
//   - the header's fingerprint does not match the primary's key material, i.e.
//     the key was replaced under the same ID.
//
// Not every such payload can be re-encrypted: one written with replaced key
// material cannot be decrypted, and Decrypt reports it with ErrKeyChanged. The
// caller then has to rebuild the payload from its source.
func (kr *KeyRing) NeedsReencryption(payload configv1.EncryptedPayload) bool {
	if payload.KeyID == "" {
		return true
	}
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	if payload.KeyID != kr.primary {
		return true
	}
	return !headerIsCurrent(payload.Data, kr.keys[kr.primary])
}

// headerIsCurrent reports whether data starts with the header sealPayload
// writes for e: the current format version and e's fingerprint.
func headerIsCurrent(data []byte, e keyEntry) bool {
	return len(data) >= headerSize &&
		data[0] == payloadV1 &&
		hmac.Equal(data[1:headerSize], e.fp[:])
}

// Encrypt encrypts plaintext with the current primary key using AES-GCM and
// returns an EncryptedPayload with KeyID, Data and PlainHash populated. Data is
// in the current payload format (see the package documentation); PlainHash is
// Fingerprint(plaintext), so a caller cannot store a payload without the
// fingerprint change detection compares.
func (kr *KeyRing) Encrypt(plaintext []byte) (configv1.EncryptedPayload, error) {
	kr.mu.RLock()
	keyID := kr.primary
	entry, ok := kr.keys[keyID]
	kr.mu.RUnlock()

	// Invariant: parseKeyRing guarantees primary ∈ keys. Checked anyway so a
	// future refactor that breaks it fails with a readable error rather than
	// "invalid key size 0".
	if !ok {
		return configv1.EncryptedPayload{},
			fmt.Errorf("primary keyID %q missing from keyring", keyID)
	}

	ct, err := sealPayload(entry, plaintext)
	if err != nil {
		return configv1.EncryptedPayload{}, fmt.Errorf("encrypt: %w", err)
	}

	return configv1.EncryptedPayload{
		KeyID:     keyID,
		Data:      ct,
		PlainHash: kr.Fingerprint(plaintext),
	}, nil
}

// Reencrypt rewraps payload under the current primary key. Only the wrapping
// key changes, so PlainHash is carried over as is. A payload on a retired key
// fails with an error wrapping ErrUnknownKeyID, one written with key material
// that was replaced under the same ID with ErrKeyChanged: the caller then has
// to rebuild the payload from its source.
func (kr *KeyRing) Reencrypt(payload configv1.EncryptedPayload) (configv1.EncryptedPayload, error) {
	plain, err := kr.Decrypt(payload)
	if err != nil {
		return configv1.EncryptedPayload{}, fmt.Errorf("decrypt: %w", err)
	}
	out, err := kr.Encrypt(plain)
	if err != nil {
		return configv1.EncryptedPayload{}, err
	}
	out.PlainHash = payload.PlainHash
	return out, nil
}

// Decrypt decrypts the payload using the key identified by payload.KeyID.
//
// If that key is not held, Decrypt re-reads the keyring file (throttled) and
// tries once more, so a replica that is behind on a rotation catches up without
// the caller doing anything. Only if the key is still missing does it return an
// error wrapping ErrUnknownKeyID. A payload written with different key material
// under the same key ID fails with an error wrapping ErrKeyChanged.
func (kr *KeyRing) Decrypt(payload configv1.EncryptedPayload) ([]byte, error) {
	if payload.KeyID == "" || len(payload.Data) == 0 {
		return nil, errors.New("payload has no key ID or data")
	}

	entry, primary, ok := kr.lookup(payload.KeyID)
	if !ok && kr.reloadOnMiss() {
		entry, primary, ok = kr.lookup(payload.KeyID)
	}
	if !ok {
		return nil, fmt.Errorf(
			"%w %q (primary is %q): either this replica has not picked up the rotated keyring yet, or the key was retired while payloads still referenced it",
			ErrUnknownKeyID, payload.KeyID, primary,
		)
	}

	plain, err := openPayload(payload.KeyID, entry, payload.Data)
	if err != nil {
		return nil, fmt.Errorf("decrypt keyID %q: %w", payload.KeyID, err)
	}
	return plain, nil
}

// lookup returns the key for keyID and the current primary.
func (kr *KeyRing) lookup(keyID string) (keyEntry, string, bool) {
	kr.mu.RLock()
	defer kr.mu.RUnlock()
	entry, ok := kr.keys[keyID]
	return entry, kr.primary, ok
}

// ── AES-GCM primitives ───────────────────────────────────────────────────────

// newAEAD returns AES-GCM with random 96-bit nonces: Seal generates the nonce
// and prepends it to the ciphertext, Open reads it back from there.
func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// header returns the format-1 header for a key: version byte and fingerprint.
func header(e keyEntry) []byte {
	h := make([]byte, headerSize)
	h[0] = payloadV1
	copy(h[1:], e.fp[:])
	return h
}

// sealPayload encrypts plaintext in the current payload format:
// header | nonce | ciphertext+tag, with the header as additional data.
//
// The ciphertext is not bound to the object that holds it (namespace/name).
// That would be a new format: a new version byte with that identity added to
// the additional data, which NeedsReencryption can then report on so the
// existing re-encryption path migrates old payloads.
func sealPayload(e keyEntry, plaintext []byte) ([]byte, error) {
	aead, err := newAEAD(e.key)
	if err != nil {
		return nil, err
	}
	aad := header(e)
	out := make([]byte, headerSize, headerSize+aead.Overhead()+len(plaintext))
	copy(out, aad)
	return aead.Seal(out, nil, plaintext, aad), nil
}

// openPayload decrypts data produced by sealPayload. The header is checked before
// decrypting so an unknown format or replaced key gets a precise error; GCM
// then authenticates it together with the ciphertext.
func openPayload(keyID string, e keyEntry, data []byte) ([]byte, error) {
	if len(data) < headerSize {
		return nil, fmt.Errorf("payload too short (%d bytes)", len(data))
	}
	if v := data[0]; v != payloadV1 {
		return nil, fmt.Errorf("unsupported payload format version %d (this build reads %d)", v, payloadV1)
	}
	if !hmac.Equal(data[1:headerSize], e.fp[:]) {
		return nil, fmt.Errorf(
			"%w: keyID %q: payload was written with key fingerprint %s, the keyring holds %s — the key was replaced under the same ID",
			ErrKeyChanged, keyID, hex.EncodeToString(data[1:headerSize]), hex.EncodeToString(e.fp[:]),
		)
	}

	aead, err := newAEAD(e.key)
	if err != nil {
		return nil, err
	}
	if len(data)-headerSize < aead.Overhead() {
		return nil, fmt.Errorf("payload too short (%d bytes)", len(data))
	}
	plain, err := aead.Open(nil, nil, data[headerSize:], data[:headerSize])
	if err != nil {
		return nil, fmt.Errorf("authentication failed (corrupted or tampered data): %w", err)
	}
	return plain, nil
}
