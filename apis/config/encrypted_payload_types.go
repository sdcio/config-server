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
// that key rotation and change detection work without decrypting.
type EncryptedPayload struct {
	// KeyID identifies which key in the keyring was used for encryption.
	// Used to detect key rotation without decryption.
	KeyID string `json:"keyID" protobuf:"bytes,1,opt,name=keyID"`
	// PlainHash is a SHA-256 hash of the plaintext before encryption.
	// Stored in clear for efficient change detection without decryption.
	PlainHash string `json:"plainHash" protobuf:"bytes,2,opt,name=plainHash"`
	// Data contains the AES-GCM encrypted, JSON-marshaled payload.
	Data []byte `json:"data" protobuf:"bytes,3,opt,name=data"`
}