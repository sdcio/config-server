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

package v1

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/henderiw/logger/log"
)

// Fingerprints
//
// Everything that decides "is this stale?" for a Config and its resolved
// SensitiveConfig is computed here, with one hash and one encoding:
//
//   - ConfigSpec.GetHash      → SensitiveConfigSpec.ConfigHash
//   - Fingerprint(secret key) → SensitiveConfigSpec.SecretKeyHashes[SecretKeyRef(name, key)]
//   - Fingerprint(plaintext)  → EncryptedPayload.PlainHash
//
// All three are hex-encoded SHA-256 (Fingerprint). The spec hash is taken over
// the spec's JSON encoding, so it relies on optional fields being omitempty:
// a field added without omitempty would change the hash of every existing
// Config. The tests in fingerprint_test.go pin that contract.
//
// GetShaSum is the older SHA-1 over the same encoding, compared against
// status.appliedConfig by the transactor. It is kept as is until appliedConfig
// is replaced by TargetSnapshot.

// Fingerprint returns the hex-encoded SHA-256 of data.
func Fingerprint(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// SecretKeyRef is the key under which a Secret key's fingerprint is stored in
// SensitiveConfigSpec.SecretKeyHashes: "<secretName>/<key>". Secret names
// cannot contain "/", so the first "/" separates the two.
func SecretKeyRef(secretName, key string) string {
	return secretName + "/" + key
}

// GetHash returns the fingerprint of the whole spec, Vars included. The
// resolver records it on the SensitiveConfig to detect that the Config changed;
// any spec input that affects the resolved output must be part of this hash.
func (r *ConfigSpec) GetHash() (string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("marshal config spec: %w", err)
	}
	return Fingerprint(raw), nil
}

// GetShaSum calculates the SHA-1 of the config spec. Legacy: used only to
// compare a Config against status.appliedConfig. A marshal failure is logged
// and yields the zero sum.
func (r *ConfigSpec) GetShaSum(ctx context.Context) [20]byte {
	log := log.FromContext(ctx)
	appliedSpec, err := json.Marshal(r)
	if err != nil {
		log.Error("cannot marshal appliedConfig", "error", err)
		return [20]byte{}
	}
	return sha1.Sum(appliedSpec)
}