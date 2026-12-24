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

package config

// EncryptedPayload is the encrypted envelope shared by SensitiveConfig and
// TargetSnapshot. It is produced and consumed by pkg/keyring.
//
// Only the ciphertext is secret. KeyID and PlainHash are stored in clear so
// that key rotation and change detection work without decrypting; PlainHash is
// keyed, so storing it in clear reveals nothing about the plaintext.
type EncryptedPayload struct {
	// KeyID identifies which key in the keyring was used for encryption.
	// Used to detect key rotation without decryption. Empty in a
	// TargetSnapshot entry kept in clear (no keyring mounted): Data is then
	// the plaintext and PlainHash its SHA-256 (hex). A SensitiveConfig is
	// always encrypted.
	KeyID string `json:"keyID" protobuf:"bytes,1,opt,name=keyID"`
	// PlainHash is the keyed fingerprint (HMAC-SHA256 with the keyring's
	// hashKey, hex) of the plaintext before encryption. Stored in clear for
	// change detection without decryption; without the keyring it cannot be
	// used to test guessed plaintexts.
	PlainHash string `json:"plainHash" protobuf:"bytes,2,opt,name=plainHash"`
	// Data contains the AES-GCM encrypted, JSON-marshaled payload.
	Data []byte `json:"data" protobuf:"bytes,3,opt,name=data"`
}
