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

package keyring

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	configv1 "github.com/sdcio/config-server/apis/config/v1"
)

// testKey returns a deterministic, distinct AES key of the given size.
func testKey(seed byte, size int) []byte {
	k := make([]byte, size)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

// ringJSON builds keyring JSON. keys maps keyID → raw key bytes.
func ringJSON(t *testing.T, primary string, keys map[string][]byte) []byte {
	t.Helper()
	data := keyRingData{Primary: primary, Keys: map[string]string{}, HashKey: base64.StdEncoding.EncodeToString(testHashKey)}
	for id, k := range keys {
		data.Keys[id] = base64.StdEncoding.EncodeToString(k)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// testHashKey is the hashKey of every test keyring built by ringJSON.
var testHashKey = testKey(99, 32)

func mustRing(t *testing.T, primary string, keys map[string][]byte) *KeyRing {
	t.Helper()
	kr, err := NewFromBytes(ringJSON(t, primary, keys))
	if err != nil {
		t.Fatalf("NewFromBytes: %v", err)
	}
	return kr
}

func TestParseKeyRing(t *testing.T) {
	k32 := base64.StdEncoding.EncodeToString(testKey(1, 32))
	hk := `,"hashKey":"` + base64.StdEncoding.EncodeToString(testHashKey) + `"`

	cases := map[string]struct {
		raw     string
		wantErr string
	}{
		"valid 32-byte key":    {raw: `{"primary":"key-1","keys":{"key-1":"` + k32 + `"}` + hk + `}`},
		"no hashKey":           {raw: `{"primary":"key-1","keys":{"key-1":"` + k32 + `"}}`, wantErr: "no hashKey"},
		"short hashKey":        {raw: `{"primary":"key-1","keys":{"key-1":"` + k32 + `"},"hashKey":"` + base64.StdEncoding.EncodeToString(testKey(1, 16)) + `"}`, wantErr: "hashKey must be 32 bytes"},
		"hashKey reuses a key": {raw: `{"primary":"key-1","keys":{"key-1":"` + k32 + `"},"hashKey":"` + k32 + `"}`, wantErr: "same as the key"},
		"16-byte key rejected": {raw: `{"primary":"k","keys":{"k":"` + base64.StdEncoding.EncodeToString(testKey(1, 16)) + `"}}`, wantErr: "must be 32 bytes"},
		"24-byte key rejected": {raw: `{"primary":"k","keys":{"k":"` + base64.StdEncoding.EncodeToString(testKey(1, 24)) + `"}}`, wantErr: "must be 32 bytes"},
		"not json":             {raw: `nope`, wantErr: "unmarshal keyring"},
		"no primary":           {raw: `{"keys":{"key-1":"` + k32 + `"}}`, wantErr: "no primary key"},
		"no keys":              {raw: `{"primary":"key-1","keys":{}}`, wantErr: "no keys"},
		"primary not in keys":  {raw: `{"primary":"key-2","keys":{"key-1":"` + k32 + `"}}`, wantErr: `primary keyID "key-2" not found`},
		"bad base64":           {raw: `{"primary":"key-1","keys":{"key-1":"!!!"}}`, wantErr: "base64 decode"},
		"bad key length":       {raw: `{"primary":"key-1","keys":{"key-1":"` + base64.StdEncoding.EncodeToString(testKey(1, 31)) + `"}}`, wantErr: "got 31"},
		"keyID not label-safe": {raw: `{"primary":"key/1","keys":{"key/1":"` + k32 + `"}}`, wantErr: "not a valid label value"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseKeyRing([]byte(tc.raw))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)})
	plain := []byte(`[{"path":"/","value":{"password":"s3cret"}}]`)

	p1, err := kr.Encrypt(plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if p1.KeyID != "key-1" {
		t.Errorf("KeyID = %q, want key-1", p1.KeyID)
	}
	if p1.PlainHash != kr.Fingerprint(plain) {
		t.Errorf("PlainHash = %q, want Fingerprint(plaintext)", p1.PlainHash)
	}
	if bytes.Contains(p1.Data, []byte("s3cret")) {
		t.Fatal("ciphertext contains plaintext")
	}

	got, err := kr.Decrypt(p1)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("Decrypt = %q, want %q", got, plain)
	}

	// Fresh nonce per call: the same plaintext must not produce the same bytes.
	p2, err := kr.Encrypt(plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(p1.Data, p2.Data) {
		t.Fatal("two encryptions of the same plaintext produced identical ciphertext")
	}
}

func TestEncryptEmptyPlaintext(t *testing.T) {
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)})
	p, err := kr.Encrypt(nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := kr.Decrypt(p)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Decrypt = %q, want empty", got)
	}
}

func TestRotationKeepsOldPayloadsReadable(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(100, 32)
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": k1})

	old, err := kr.Encrypt([]byte("old"))
	if err != nil {
		t.Fatal(err)
	}

	// Rotate: add key-2 and promote it, keeping key-1 for draining.
	if err := kr.LoadBytes(ringJSON(t, "key-2", map[string][]byte{"key-1": k1, "key-2": k2})); err != nil {
		t.Fatal(err)
	}
	if kr.PrimaryID() != "key-2" {
		t.Fatalf("PrimaryID = %q, want key-2", kr.PrimaryID())
	}
	if !kr.NeedsReencryption(old) {
		t.Error("payload on the retired primary should need re-encryption")
	}
	got, err := kr.Decrypt(old)
	if err != nil || string(got) != "old" {
		t.Fatalf("Decrypt(old) = %q, %v; want \"old\"", got, err)
	}

	fresh, err := kr.Encrypt([]byte("new"))
	if err != nil {
		t.Fatal(err)
	}
	if fresh.KeyID != "key-2" {
		t.Errorf("new payload KeyID = %q, want key-2", fresh.KeyID)
	}
	if kr.NeedsReencryption(fresh) {
		t.Error("payload on the current primary should not need re-encryption")
	}

	// Retire key-1: old payloads become unreadable with ErrUnknownKeyID.
	if err := kr.LoadBytes(ringJSON(t, "key-2", map[string][]byte{"key-2": k2})); err != nil {
		t.Fatal(err)
	}
	if _, err := kr.Decrypt(old); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("Decrypt after retire: err = %v, want ErrUnknownKeyID", err)
	}
}

func TestDecryptErrors(t *testing.T) {
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)})
	good, err := kr.Encrypt([]byte("payload"))
	if err != nil {
		t.Fatal(err)
	}

	tampered := good
	tampered.Data = append([]byte(nil), good.Data...)
	tampered.Data[len(tampered.Data)-1] ^= 0xff

	// Same key ID, different key material: what a replica with a diverged
	// keyring would see.
	other := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(7, 32)})

	withByte := func(i int, b byte) configv1.EncryptedPayload {
		p := good
		p.Data = append([]byte(nil), good.Data...)
		p.Data[i] = b
		return p
	}

	cases := map[string]struct {
		kr      *KeyRing
		p       configv1.EncryptedPayload
		wantErr string
		is      error
	}{
		"empty payload":   {kr: kr, p: configv1.EncryptedPayload{}, wantErr: "no key ID or data"},
		"no data":         {kr: kr, p: configv1.EncryptedPayload{KeyID: "key-1"}, wantErr: "no key ID or data"},
		"unknown key ID":  {kr: kr, p: configv1.EncryptedPayload{KeyID: "key-9", Data: good.Data}, is: ErrUnknownKeyID},
		"too short":       {kr: kr, p: configv1.EncryptedPayload{KeyID: "key-1", Data: []byte{1, 2, 3}}, wantErr: "too short"},
		"header only":     {kr: kr, p: configv1.EncryptedPayload{KeyID: "key-1", Data: good.Data[:headerSize]}, wantErr: "too short"},
		"unknown version": {kr: kr, p: withByte(0, 9), wantErr: "unsupported payload format version 9"},
		"fingerprint off": {kr: kr, p: withByte(1, good.Data[1]^0xff), is: ErrKeyChanged},
		"tampered":        {kr: kr, p: tampered, wantErr: "authentication failed"},
		"wrong key bytes": {kr: other, p: good, is: ErrKeyChanged},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tc.kr.Decrypt(tc.p)
			if err == nil {
				t.Fatal("expected an error")
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("err = %v, want errors.Is %v", err, tc.is)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestNeedsReencryptionEmptyKeyID(t *testing.T) {
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)})
	if !kr.NeedsReencryption(configv1.EncryptedPayload{}) {
		t.Fatal("a payload with no KeyID must be reported as needing re-encryption")
	}
}

func TestLoadBytesFailureKeepsPreviousRing(t *testing.T) {
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)})
	p, err := kr.Encrypt([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}

	if err := kr.LoadBytes([]byte(`{"primary":"key-2","keys":{}}`)); err == nil {
		t.Fatal("expected LoadBytes to reject an empty key set")
	}
	if kr.PrimaryID() != "key-1" || !kr.Has("key-1") {
		t.Fatalf("previous ring was replaced: primary=%q keys=%v", kr.PrimaryID(), kr.KeyIDs())
	}
	if _, err := kr.Decrypt(p); err != nil {
		t.Fatalf("Decrypt after failed reload: %v", err)
	}
}

func TestKeyIDsAndHas(t *testing.T) {
	kr := mustRing(t, "b", map[string][]byte{
		"c": testKey(3, 32), "a": testKey(1, 32), "b": testKey(2, 32),
	})
	if got, want := kr.KeyIDs(), []string{"a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("KeyIDs = %v, want %v", got, want)
	}
	if !kr.Has("a") || kr.Has("z") {
		t.Errorf("Has: a=%v z=%v, want true/false", kr.Has("a"), kr.Has("z"))
	}
}

func TestNewFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DataKey)

	// Missing file must be detectable as fs.ErrNotExist: Load relies on this to
	// treat "not mounted" as optional rather than fatal.
	if _, err := NewFromFile(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: err = %v, want fs.ErrNotExist", err)
	}

	if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFromFile(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("malformed file: err = %v, want a parse error", err)
	}

	if err := os.WriteFile(path, ringJSON(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)}), 0o600); err != nil {
		t.Fatal(err)
	}
	kr, err := NewFromFile(path)
	if err != nil {
		t.Fatalf("NewFromFile: %v", err)
	}
	if kr.PrimaryID() != "key-1" {
		t.Fatalf("PrimaryID = %q", kr.PrimaryID())
	}
}

func TestNewFromBytesReturnsNilOnError(t *testing.T) {
	kr, err := NewFromBytes([]byte(`{"primary":"k","keys":{}}`))
	if err == nil {
		t.Fatal("expected an error")
	}
	if kr != nil {
		t.Fatal("NewFromBytes returned a keyring alongside an error")
	}
}

func TestOnRotate(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(2, 32)
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": k1})

	var got []string
	kr.OnRotate(func(from, to string) { got = append(got, from+"->"+to) })

	// Adding a key is not a rotation.
	addKey := ringJSON(t, "key-1", map[string][]byte{"key-1": k1, "key-2": k2})
	if err := kr.LoadBytes(addKey); err != nil {
		t.Fatal(err)
	}
	// Identical bytes are a no-op.
	if err := kr.LoadBytes(addKey); err != nil {
		t.Fatal(err)
	}
	// A failed load is neither a rotation nor a change.
	if err := kr.LoadBytes([]byte(`{"primary":"key-2","keys":{}}`)); err == nil {
		t.Fatal("expected an error")
	}
	if len(got) != 0 {
		t.Fatalf("rotations before promotion: %v", got)
	}

	// Promoting key-2 is.
	if err := kr.LoadBytes(ringJSON(t, "key-2", map[string][]byte{"key-1": k1, "key-2": k2})); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "key-1->key-2" {
		t.Fatalf("rotations = %v, want [key-1->key-2]", got)
	}
}

func TestDecryptReloadsOnUnknownKey(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(2, 32)
	path := filepath.Join(t.TempDir(), DataKey)
	write := func(primary string, keys map[string][]byte) {
		t.Helper()
		if err := os.WriteFile(path, ringJSON(t, primary, keys), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A replica that is ahead encrypted with key-2.
	ahead := mustRing(t, "key-2", map[string][]byte{"key-1": k1, "key-2": k2})
	payload, err := ahead.Encrypt([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}

	// This replica loaded the file before key-2 existed.
	write("key-1", map[string][]byte{"key-1": k1})
	kr, err := NewFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rotations []string
	kr.OnRotate(func(from, to string) { rotations = append(rotations, from+"->"+to) })

	// The file has since been republished; the watcher has not fired yet.
	write("key-2", map[string][]byte{"key-1": k1, "key-2": k2})

	plain, err := kr.Decrypt(payload)
	if err != nil {
		t.Fatalf("Decrypt did not catch up with the file: %v", err)
	}
	if string(plain) != "secret" {
		t.Fatalf("Decrypt = %q", plain)
	}
	// The reload went through the same path as the watcher: the rotation hook
	// fired, so consumers re-encrypt.
	if kr.PrimaryID() != "key-2" || len(rotations) != 1 || rotations[0] != "key-1->key-2" {
		t.Fatalf("primary = %q, rotations = %v", kr.PrimaryID(), rotations)
	}
}

func TestDecryptUnknownKeyAfterReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), DataKey)
	if err := os.WriteFile(path, ringJSON(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)}), 0o600); err != nil {
		t.Fatal(err)
	}
	kr, err := NewFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	retired := configv1.EncryptedPayload{KeyID: "key-0", Data: make([]byte, 64)}

	if _, err := kr.Decrypt(retired); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("err = %v, want ErrUnknownKeyID", err)
	}
	// The miss reload is throttled: a second miss right away does not re-read.
	kr.mu.RLock()
	first := kr.lastFileReload
	kr.mu.RUnlock()
	if _, err := kr.Decrypt(retired); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("err = %v, want ErrUnknownKeyID", err)
	}
	kr.mu.RLock()
	second := kr.lastFileReload
	kr.mu.RUnlock()
	if first.IsZero() || !second.Equal(first) {
		t.Fatalf("throttle not applied: first=%v second=%v", first, second)
	}
}

func TestReloadKeepsKeysOnBadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), DataKey)
	if err := os.WriteFile(path, ringJSON(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)}), 0o600); err != nil {
		t.Fatal(err)
	}
	kr, err := NewFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := kr.Reload(context.Background()); err == nil {
		t.Fatal("Reload accepted a malformed file")
	}
	if kr.PrimaryID() != "key-1" {
		t.Fatalf("primary = %q after a failed reload, want key-1", kr.PrimaryID())
	}

	// A keyring built from bytes has no file: Reload is a no-op.
	if err := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)}).Reload(context.Background()); err != nil {
		t.Fatalf("Reload without a file: %v", err)
	}
}

func TestPayloadFormat(t *testing.T) {
	key := testKey(1, 32)
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": key})
	plain := []byte("payload")

	p, err := kr.Encrypt(plain)
	if err != nil {
		t.Fatal(err)
	}
	fp := fingerprint(key)
	if p.Data[0] != payloadV1 {
		t.Errorf("version byte = %d, want %d", p.Data[0], payloadV1)
	}
	if !bytes.Equal(p.Data[1:headerSize], fp[:]) {
		t.Errorf("fingerprint = %x, want %x", p.Data[1:headerSize], fp)
	}
	// header | 12-byte nonce | ciphertext | 16-byte tag
	if want := headerSize + 12 + len(plain) + 16; len(p.Data) != want {
		t.Errorf("len(Data) = %d, want %d", len(p.Data), want)
	}

	// The fingerprint depends on the key material only, and differs per key.
	if fingerprint(key) != fp || fingerprint(testKey(2, 32)) == fp {
		t.Error("fingerprint is not a stable, per-key value")
	}
}

func TestReloadRejectsChangedKeyMaterial(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(2, 32)
	path := filepath.Join(t.TempDir(), DataKey)
	if err := os.WriteFile(path, ringJSON(t, "key-1", map[string][]byte{"key-1": k1}), 0o600); err != nil {
		t.Fatal(err)
	}
	kr, err := NewFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := kr.Encrypt([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}

	// key-1 replaced in place, through the file and through LoadBytes.
	replaced := ringJSON(t, "key-1", map[string][]byte{"key-1": k2})
	if err := os.WriteFile(path, replaced, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := kr.Reload(context.Background()); !errors.Is(err, ErrKeyChanged) {
		t.Fatalf("Reload: err = %v, want ErrKeyChanged", err)
	}
	if err := kr.LoadBytes(replaced); !errors.Is(err, ErrKeyChanged) {
		t.Fatalf("LoadBytes: err = %v, want ErrKeyChanged", err)
	}
	// Also when the replaced key is no longer primary.
	if err := kr.LoadBytes(ringJSON(t, "key-2", map[string][]byte{"key-1": k2, "key-2": k1})); !errors.Is(err, ErrKeyChanged) {
		t.Fatalf("LoadBytes (demoted): err = %v, want ErrKeyChanged", err)
	}

	// The previous keys stay in place: existing payloads still decrypt.
	if got, err := kr.Decrypt(p); err != nil || string(got) != "x" {
		t.Fatalf("Decrypt after rejected reload = %q, %v", got, err)
	}

	// Rotating properly, with a new key ID, is accepted.
	if err := kr.LoadBytes(ringJSON(t, "key-2", map[string][]byte{"key-1": k1, "key-2": k2})); err != nil {
		t.Fatalf("rotation to a new key ID: %v", err)
	}
}

// The rotation hook runs after the keyring locks are released, so it may call
// back into the keyring.
func TestOnRotateMayReenterKeyRing(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(2, 32)
	path := filepath.Join(t.TempDir(), DataKey)
	if err := os.WriteFile(path, ringJSON(t, "key-1", map[string][]byte{"key-1": k1}), 0o600); err != nil {
		t.Fatal(err)
	}
	kr, err := NewFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var seen string
	kr.OnRotate(func(_, _ string) {
		if err := kr.Reload(context.Background()); err != nil {
			t.Errorf("Reload in hook: %v", err)
		}
		seen = kr.PrimaryID()
	})

	if err := os.WriteFile(path, ringJSON(t, "key-2", map[string][]byte{"key-1": k1, "key-2": k2}), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- kr.Reload(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reload deadlocked when the rotation hook called back into the keyring")
	}
	if seen != "key-2" {
		t.Fatalf("hook saw primary %q, want key-2", seen)
	}
}

func TestNeedsReencryptionReadsHeader(t *testing.T) {
	k1 := testKey(1, 32)
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": k1, "key-0": testKey(2, 32)})

	current, err := kr.Encrypt([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	// Same key ID, different key material: the key was replaced.
	other := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(7, 32)})
	replaced, err := other.Encrypt([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	withData := func(data []byte) configv1.EncryptedPayload {
		return configv1.EncryptedPayload{KeyID: "key-1", Data: data}
	}
	oldVersion := append([]byte(nil), current.Data...)
	oldVersion[0] = 0

	tests := map[string]struct {
		p    configv1.EncryptedPayload
		want bool
	}{
		"current":           {p: current, want: false},
		"no key ID":         {p: configv1.EncryptedPayload{Data: current.Data}, want: true},
		"other key ID":      {p: configv1.EncryptedPayload{KeyID: "key-0", Data: current.Data}, want: true},
		"key replaced":      {p: replaced, want: true},
		"other version":     {p: withData(oldVersion), want: true},
		"no header":         {p: withData([]byte("ct")), want: true},
		"no data":           {p: withData(nil), want: true},
		"header only, kept": {p: withData(current.Data[:headerSize]), want: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := kr.NeedsReencryption(tc.p); got != tc.want {
				t.Errorf("NeedsReencryption() = %v, want %v", got, tc.want)
			}
		})
	}

	// The replaced payload is flagged, but it cannot be re-encrypted: decrypting
	// it reports ErrKeyChanged, so the caller rebuilds it from source.
	if _, err := kr.Decrypt(replaced); !errors.Is(err, ErrKeyChanged) {
		t.Fatalf("Decrypt(replaced) err = %v, want ErrKeyChanged", err)
	}
}

func TestFingerprintIsKeyed(t *testing.T) {
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)})
	value := []byte("password")

	got := kr.Fingerprint(value)
	if got != kr.Fingerprint(value) {
		t.Fatal("Fingerprint is not stable")
	}
	if got == kr.Fingerprint([]byte("passw0rd")) {
		t.Fatal("different inputs gave the same fingerprint")
	}
	// Without the hashKey, a guess cannot be checked: the plain SHA-256 of the
	// value is not what is stored.
	plain := sha256.Sum256(value)
	if got == hex.EncodeToString(plain[:]) {
		t.Fatal("Fingerprint is an unkeyed SHA-256")
	}
	mac := hmac.New(sha256.New, testHashKey)
	mac.Write(value)
	if want := hex.EncodeToString(mac.Sum(nil)); got != want {
		t.Fatalf("Fingerprint = %s, want HMAC-SHA256(hashKey, data) = %s", got, want)
	}

	// Rotating the encryption keys leaves fingerprints alone.
	if err := kr.LoadBytes(ringJSON(t, "key-2", map[string][]byte{"key-1": testKey(1, 32), "key-2": testKey(2, 32)})); err != nil {
		t.Fatal(err)
	}
	if kr.Fingerprint(value) != got {
		t.Fatal("rotation changed the fingerprint")
	}
}

func TestReloadRejectsChangedHashKey(t *testing.T) {
	k1 := testKey(1, 32)
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": k1})
	before := kr.Fingerprint([]byte("x"))

	raw, err := json.Marshal(keyRingData{
		Primary: "key-1",
		Keys:    map[string]string{"key-1": base64.StdEncoding.EncodeToString(k1)},
		HashKey: base64.StdEncoding.EncodeToString(testKey(42, 32)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.LoadBytes(raw); !errors.Is(err, ErrKeyChanged) || !strings.Contains(err.Error(), "hashKey") {
		t.Fatalf("LoadBytes with another hashKey: err = %v, want ErrKeyChanged naming the hashKey", err)
	}
	if kr.Fingerprint([]byte("x")) != before {
		t.Fatal("the rejected reload changed the hashKey")
	}
}

// Reencrypt moves a payload to the primary key and keeps its PlainHash; a
// payload it cannot decrypt fails with the reason.
func TestReencrypt(t *testing.T) {
	plain := []byte(`[{"path":"/","value":{"password":"s3cret"}}]`)
	old := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)})
	p, err := old.Encrypt(plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	p.PlainHash = "SEEDHASH"

	rotated := mustRing(t, "key-2", map[string][]byte{"key-1": testKey(1, 32), "key-2": testKey(2, 32)})
	got, err := rotated.Reencrypt(p)
	if err != nil {
		t.Fatalf("Reencrypt: %v", err)
	}
	if got.KeyID != "key-2" || got.PlainHash != "SEEDHASH" || rotated.NeedsReencryption(got) {
		t.Fatalf("got keyID %q, plainHash %q, needs re-encryption %v; want key-2, SEEDHASH, false",
			got.KeyID, got.PlainHash, rotated.NeedsReencryption(got))
	}
	back, err := rotated.Decrypt(got)
	if err != nil || !bytes.Equal(back, plain) {
		t.Fatalf("Decrypt = %q, %v; want the plaintext", back, err)
	}

	retired := mustRing(t, "key-2", map[string][]byte{"key-2": testKey(2, 32)})
	if _, err := retired.Reencrypt(p); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("retired key: err = %v, want ErrUnknownKeyID", err)
	}
	replaced := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(9, 32)})
	if _, err := replaced.Reencrypt(p); !errors.Is(err, ErrKeyChanged) {
		t.Fatalf("replaced key: err = %v, want ErrKeyChanged", err)
	}
}
