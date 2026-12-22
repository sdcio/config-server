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

package configsnapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
)

// ErrNoKeyRing is why an encrypted entry cannot be opened without a keyring.
var ErrNoKeyRing = errors.New("the entry is encrypted and no keyring is mounted")

// Seal is the payload of a snapshot entry for plain: encrypted with kr, in
// clear (an empty keyID) when kr is nil. Both carry the fingerprint.
func Seal(kr *keyring.KeyRing, plain []byte) (configv1.EncryptedPayload, error) {
	if kr != nil {
		return kr.Encrypt(plain)
	}
	return configv1.EncryptedPayload{Data: plain, PlainHash: Fingerprint(kr, plain)}, nil
}

// Open returns the plaintext of a snapshot entry payload: in clear when its
// keyID is empty, decrypted with kr otherwise.
func Open(kr *keyring.KeyRing, p configv1.EncryptedPayload) ([]byte, error) {
	if p.KeyID == "" {
		return p.Data, nil
	}
	if kr == nil {
		return nil, ErrNoKeyRing
	}
	return kr.Decrypt(p)
}

// Fingerprint is the fingerprint of plain that change detection compares: the
// keyed one of kr, as the resolver's, or a plain SHA-256 when kr is nil: the
// entries then hold nothing secret.
func Fingerprint(kr *keyring.KeyRing, plain []byte) string {
	if kr != nil {
		return kr.Fingerprint(plain)
	}
	sum := sha256.Sum256(plain)
	return hex.EncodeToString(sum[:])
}
