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
	"encoding/base64"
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
	data := keyRingData{Primary: primary, Keys: map[string]string{}}
	for id, k := range keys {
		data.Keys[id] = base64.StdEncoding.EncodeToString(k)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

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

	cases := map[string]struct {
		raw     string
		wantErr string
	}{
		"valid 32-byte key":    {raw: `{"primary":"key-1","keys":{"key-1":"` + k32 + `"}}`},
		"valid 16-byte key":    {raw: `{"primary":"k","keys":{"k":"` + base64.StdEncoding.EncodeToString(testKey(1, 16)) + `"}}`},
		"valid 24-byte key":    {raw: `{"primary":"k","keys":{"k":"` + base64.StdEncoding.EncodeToString(testKey(1, 24)) + `"}}`},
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
			_, _, err := parseKeyRing([]byte(tc.raw))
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
	if p1.PlainHash != "" {
		t.Errorf("PlainHash = %q, want empty (set by the caller)", p1.PlainHash)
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
		"tampered":        {kr: kr, p: tampered, wantErr: "authentication failed"},
		"wrong key bytes": {kr: other, p: good, wantErr: "authentication failed"},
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

func TestRefresh(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(2, 32)

	t.Run("no backing file is a no-op", func(t *testing.T) {
		kr := mustRing(t, "key-1", map[string][]byte{"key-1": k1})
		if err := kr.Refresh(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("re-reads the file, throttled", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), DataKey)
		write := func(primary string, keys map[string][]byte) {
			t.Helper()
			if err := os.WriteFile(path, ringJSON(t, primary, keys), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write("key-1", map[string][]byte{"key-1": k1})
		kr, err := NewFromFile(path)
		if err != nil {
			t.Fatal(err)
		}

		write("key-2", map[string][]byte{"key-1": k1, "key-2": k2})
		if err := kr.Refresh(); err != nil {
			t.Fatal(err)
		}
		if kr.PrimaryID() != "key-2" {
			t.Fatalf("after Refresh: primary = %q, want key-2", kr.PrimaryID())
		}

		// A second Refresh inside the throttle window must not touch disk.
		write("key-1", map[string][]byte{"key-1": k1})
		if err := kr.Refresh(); err != nil {
			t.Fatal(err)
		}
		if kr.PrimaryID() != "key-2" {
			t.Fatalf("throttled Refresh reloaded: primary = %q", kr.PrimaryID())
		}

		// Past the window it reloads again.
		kr.mu.Lock()
		kr.lastRefresh = time.Now().Add(-2 * refreshThrottle)
		kr.mu.Unlock()
		if err := kr.Refresh(); err != nil {
			t.Fatal(err)
		}
		if kr.PrimaryID() != "key-1" {
			t.Fatalf("after throttle window: primary = %q, want key-1", kr.PrimaryID())
		}
	})
}