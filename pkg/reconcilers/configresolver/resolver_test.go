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

package configresolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	configv1apply "github.com/sdcio/config-server/pkg/generated/applyconfiguration/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ── test helpers ────────────────────────────────────────────────────────────────

func blob(path, jsonValue string) configv1.ConfigBlob {
	return configv1.ConfigBlob{
		Path:  path,
		Value: runtime.RawExtension{Raw: []byte(jsonValue)},
	}
}

// mustJSONEqual compares two JSON byte slices structurally (key order agnostic).
func mustJSONEqual(t *testing.T, got []byte, wantJSON string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("unmarshal got %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(wantJSON), &w); err != nil {
		t.Fatalf("unmarshal want %q: %v", wantJSON, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("json mismatch:\n got: %#v\nwant: %#v", g, w)
	}
}

// ── exactVarName / isValidVarName ────────────────────────────────────────────────

// Test_exactVarName locks the exact-match contract: only a whole-value, single,
// well-formed ${vars.<name>} is a reference. Everything else (interpolation,
// multiple placeholders, missing delimiters, bad charset) returns "" and is
// therefore routed to resolveLeaf's marker guard rather than substituted.
func Test_exactVarName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"${vars.pw}", "pw"},
		{"${vars.my.var-name_1}", "my.var-name_1"}, // full CRD charset: . - _
		{"${vars.}", ""},                           // empty name
		{"${vars.a}${vars.b}", ""},                 // two placeholders -> invalid middle
		{"${vars.pw", ""},                          // no closing brace
		{"vars.pw}", ""},                           // no opening marker
		{"foo${vars.pw}", ""},                      // marker not at start (not whole value)
		{"${vars.pw}bar", ""},                      // brace not at end (not whole value)
		{"${vars.a b}", ""},                        // space not in charset
		{"${vars.a/b}", ""},                        // slash not in charset
		{"plain", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := exactVarName(c.in); got != c.want {
			t.Errorf("exactVarName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func Test_isValidVarName(t *testing.T) {
	valid := []string{"abc", "a.b-c_1", "A0", "x.y.z", "kebab-case", "snake_case"}
	for _, s := range valid {
		if !isValidVarName(s) {
			t.Errorf("isValidVarName(%q) = false, want true", s)
		}
	}
	invalid := []string{"a}", "a$", "a b", "a/b", "a:b", "a[0]"}
	for _, s := range invalid {
		if isValidVarName(s) {
			t.Errorf("isValidVarName(%q) = true, want false", s)
		}
	}
}

// ── resolveLeaf (the engine seam) ────────────────────────────────────────────────

func Test_resolveLeaf(t *testing.T) {
	lr := &leafResolver{
		values:     map[string]string{"pw": "S3CR3T"},
		unresolved: map[string]error{"broken": errors.New("secret \"nope\" not found")},
	}

	t.Run("exact hit substitutes and is sensitive", func(t *testing.T) {
		got, sensitive, err := lr.resolveLeaf("${vars.pw}")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if got != "S3CR3T" || !sensitive {
			t.Errorf("got (%q,%v), want (S3CR3T,true)", got, sensitive)
		}
	})

	t.Run("plain literal passes through, not sensitive", func(t *testing.T) {
		for _, s := range []string{"plain", "", "192.0.2.1", "hello world"} {
			got, sensitive, err := lr.resolveLeaf(s)
			if err != nil || got != s || sensitive {
				t.Errorf("resolveLeaf(%q) = (%q,%v,%v), want (%q,false,nil)", s, got, sensitive, err, s)
			}
		}
	})

	t.Run("undefined var errors", func(t *testing.T) {
		_, _, err := lr.resolveLeaf("${vars.ghost}")
		if err == nil || !strings.Contains(err.Error(), "undefined") {
			t.Errorf("want undefined error, got %v", err)
		}
	})

	t.Run("unresolved referenced var surfaces its reason", func(t *testing.T) {
		_, _, err := lr.resolveLeaf("${vars.broken}")
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("want fetch-reason error, got %v", err)
		}
	})

	t.Run("interpolation / malformed are rejected, never shipped", func(t *testing.T) {
		// Includes a value that *contains* a resolvable var — still rejected,
		// because exact-match mode does not interpolate.
		for _, s := range []string{
			"foo ${vars.pw} bar",   // interpolation attempt
			"${vars.pw}${vars.pw}", // two placeholders
			"${vars.pw",            // missing closing brace
			"prefix ${vars.",       // bare marker mid-string
		} {
			got, sensitive, err := lr.resolveLeaf(s)
			if err == nil {
				t.Errorf("resolveLeaf(%q) = (%q,%v,nil), want error", s, got, sensitive)
			}
		}
	})
}

// ── substituteBlobs (the single walk) ────────────────────────────────────────────

func Test_substituteBlobs(t *testing.T) {
	lr := &leafResolver{values: map[string]string{"pw": "s3cr3t", "cert": "CERTDATA"}}

	cases := []struct {
		name      string
		blobs     []configv1.ConfigBlob
		wantVals  []string // expected resolved JSON per blob, in order
		wantPaths []string
	}{
		{
			name:      "map value",
			blobs:     []configv1.ConfigBlob{blob("/system", `{"auth":{"password":"${vars.pw}"}}`)},
			wantVals:  []string{`{"auth":{"password":"s3cr3t"}}`},
			wantPaths: []string{"/system/auth/password"},
		},
		{
			// leaf-list: two refs at the SAME keyless path collapse to one path.
			name:      "leaf-list array elements",
			blobs:     []configv1.ConfigBlob{blob("/", `{"acls":["${vars.pw}","plain","${vars.cert}"]}`)},
			wantVals:  []string{`{"acls":["s3cr3t","plain","CERTDATA"]}`},
			wantPaths: []string{"/acls"},
		},
		{
			// keyed list: each entry resolved independently, single keyless path.
			name:      "keyed list, secret per entry",
			blobs:     []configv1.ConfigBlob{blob("/", `{"interface":[{"name":"eth0","hash":"${vars.pw}"},{"name":"eth1","hash":"${vars.cert}"}]}`)},
			wantVals:  []string{`{"interface":[{"name":"eth0","hash":"s3cr3t"},{"name":"eth1","hash":"CERTDATA"}]}`},
			wantPaths: []string{"/interface/hash"},
		},
		{
			name:      "deeply nested map and array",
			blobs:     []configv1.ConfigBlob{blob("/", `{"a":{"b":[{"c":"${vars.pw}"}]}}`)},
			wantVals:  []string{`{"a":{"b":[{"c":"s3cr3t"}]}}`},
			wantPaths: []string{"/a/b/c"},
		},
		{
			name:      "blob path key predicate stripped to prefix",
			blobs:     []configv1.ConfigBlob{blob("/network-instance[name=default]", `{"protocols":{"bgp":{"auth":"${vars.pw}"}}}`)},
			wantVals:  []string{`{"protocols":{"bgp":{"auth":"s3cr3t"}}}`},
			wantPaths: []string{"/network-instance/protocols/bgp/auth"},
		},
		{
			// The root guard fires only for SECRET-derived values: a plain literal
			// at the blob root still passes through untouched.
			name:      "plain root string passes, no path captured",
			blobs:     []configv1.ConfigBlob{blob("/", `"hello"`)},
			wantVals:  []string{`"hello"`},
			wantPaths: nil,
		},
		{
			name:      "non-ref scalars untouched",
			blobs:     []configv1.ConfigBlob{blob("/", `{"x":"hello","y":42,"z":true,"n":null}`)},
			wantVals:  []string{`{"x":"hello","y":42,"z":true,"n":null}`},
			wantPaths: nil,
		},
		{
			name: "multiple blobs: paths deduped and sorted",
			blobs: []configv1.ConfigBlob{
				blob("/z", `{"k":"${vars.pw}"}`),
				blob("/a", `{"k":"${vars.cert}"}`),
			},
			wantVals:  []string{`{"k":"s3cr3t"}`, `{"k":"CERTDATA"}`},
			wantPaths: []string{"/a/k", "/z/k"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, paths, err := lr.substituteBlobs(c.blobs)
			if err != nil {
				t.Fatalf("substituteBlobs: %v", err)
			}
			if len(out) != len(c.wantVals) {
				t.Fatalf("got %d blobs, want %d", len(out), len(c.wantVals))
			}
			for i := range out {
				if out[i].Path != c.blobs[i].Path {
					t.Errorf("blob[%d] path changed: %q -> %q", i, c.blobs[i].Path, out[i].Path)
				}
				mustJSONEqual(t, out[i].Value.Raw, c.wantVals[i])
			}
			if !reflect.DeepEqual(paths, c.wantPaths) {
				t.Errorf("paths: got %#v, want %#v", paths, c.wantPaths)
			}
		})
	}
}

func Test_substituteBlobs_errors(t *testing.T) {
	lr := &leafResolver{
		values:     map[string]string{"pw": "s3cr3t"},
		unresolved: map[string]error{"broken": errors.New("secret \"x\" not found")},
	}
	cases := []struct {
		name    string
		blobs   []configv1.ConfigBlob
		wantSub string // substring expected in the error
	}{
		{
			name:    "interpolation attempt (even with a resolvable var)",
			blobs:   []configv1.ConfigBlob{blob("/", `{"x":"scheme://${vars.pw}@host"}`)},
			wantSub: "exact",
		},
		{
			name:    "undefined variable",
			blobs:   []configv1.ConfigBlob{blob("/", `{"x":"${vars.ghost}"}`)},
			wantSub: "undefined",
		},
		{
			name:    "referenced but unresolved variable",
			blobs:   []configv1.ConfigBlob{blob("/", `{"x":"${vars.broken}"}`)},
			wantSub: "not found",
		},
		{
			name:    "error is path-qualified",
			blobs:   []configv1.ConfigBlob{blob("/sys", `{"auth":{"pw":"${vars.ghost}"}}`)},
			wantSub: "/sys/auth/pw",
		},
		{
			// A secret at the blob root has no addressable sensitive path.
			// Dropping the capture would fail OPEN — the dataserver would treat
			// the secret as ordinary config — so this must be an error.
			name:    "secret-derived value at blob root is rejected",
			blobs:   []configv1.ConfigBlob{blob("/", `"${vars.pw}"`)},
			wantSub: "root",
		},
		{
			name:    "malformed json",
			blobs:   []configv1.ConfigBlob{blob("/", `{not json`)},
			wantSub: "unmarshal",
		},
		{
			name:    "malformed blob path",
			blobs:   []configv1.ConfigBlob{blob("/foo[bar", `{"x":"${vars.pw}"}`)},
			wantSub: "path",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := lr.substituteBlobs(c.blobs)
			if err == nil {
				t.Fatalf("expected error")
			}
			if c.wantSub != "" && !strings.Contains(err.Error(), c.wantSub) {
				t.Errorf("error %q does not contain %q", err.Error(), c.wantSub)
			}
		})
	}
}

// Test_substituteBlobs_unusedBrokenVarPasses asserts that an unresolved variable
// which is NOT referenced in the blobs does not fail the walk — the failure
// decision is made at point of use, so a declared-but-unused var whose secret is
// missing is tolerated.
func Test_substituteBlobs_unusedBrokenVarPasses(t *testing.T) {
	lr := &leafResolver{
		values:     map[string]string{"used": "OK"},
		unresolved: map[string]error{"unused": errors.New("secret missing")},
	}
	blobs := []configv1.ConfigBlob{blob("/", `{"a":"${vars.used}","b":"plain"}`)}
	out, paths, err := lr.substituteBlobs(blobs)
	if err != nil {
		t.Fatalf("unexpected error from unused broken var: %v", err)
	}
	mustJSONEqual(t, out[0].Value.Raw, `{"a":"OK","b":"plain"}`)
	if !reflect.DeepEqual(paths, []string{"/a"}) {
		t.Errorf("paths: got %#v, want [/a]", paths)
	}
}

// ── keylessXPath ────────────────────────────────────────────────────────────────

func Test_keylessXPath(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"/", "", false},
		{"/interfaces/hash", "/interfaces/hash", false},
		{"/network-instance[name=default]/protocols", "/network-instance/protocols", false},
		{"/a[k1=v1][k2=v2]/b[k=v]/c", "/a/b/c", false},
		{"/foo[bar", "", true}, // unbalanced key predicate -> ParsePath errors
	}
	for _, c := range cases {
		got, err := keylessXPath(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("%q: expected error, got %q", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: unexpected error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
}

// ── test fixtures for reconciler-backed tests ────────────────────────────────────

const testNS = "default"

// newTestKeyRing builds a real *keyring.KeyRing from in-memory JSON. The key
// bytes do not matter for change detection (only the primary ID does), but
// they must be valid AES-256 keys for the Encrypt/Decrypt round trips.
// testHashKey is the hashKey of every test keyring, so their fingerprints
// agree.
var testHashKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))

func newTestKeyRing(t *testing.T, primary string, keyIDs ...string) *keyring.KeyRing {
	t.Helper()
	keys := make(map[string]string, len(keyIDs))
	for _, id := range keyIDs {
		k := make([]byte, 32)
		for i := range k {
			k[i] = byte(i)
		}
		keys[id] = base64.StdEncoding.EncodeToString(k)
	}
	raw, err := json.Marshal(map[string]any{"primary": primary, "keys": keys, "hashKey": testHashKey})
	if err != nil {
		t.Fatalf("marshal keyring: %v", err)
	}
	kr, err := keyring.NewFromBytes(raw)
	if err != nil {
		t.Fatalf("NewFromBytes: %v", err)
	}
	return kr
}

// newTestKeyRingWithKeyByte is a one-key ring whose key is b repeated: with a
// b other than newTestKeyRing's bytes, the same key ID has other key material.
func newTestKeyRingWithKeyByte(t *testing.T, keyID string, b byte) *keyring.KeyRing {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"primary": keyID,
		"keys":    map[string]string{keyID: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))},
		"hashKey": testHashKey,
	})
	if err != nil {
		t.Fatalf("marshal keyring: %v", err)
	}
	kr, err := keyring.NewFromBytes(raw)
	if err != nil {
		t.Fatalf("NewFromBytes: %v", err)
	}
	return kr
}

// currentPayload is a payload kr considers current: encrypted under its
// primary, so the header carries the current version and the primary's
// fingerprint. Its plaintext is irrelevant to change detection.
func currentPayload(t *testing.T, kr *keyring.KeyRing) configv1.EncryptedPayload {
	t.Helper()
	p, err := kr.Encrypt([]byte("{}"))
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	p.PlainHash = "ph"
	return p
}

func mkSecret(name string, data map[string]string) *corev1.Secret {
	d := make(map[string][]byte, len(data))
	for k, v := range data {
		d[k] = []byte(v)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name},
		Data:       d,
	}
}

func mkVar(name, secretName, key string) configv1.ConfigVar {
	return configv1.ConfigVar{
		Name: name,
		SecretRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
			Key:                  key,
		},
	}
}

func mkConfig(vars []configv1.ConfigVar, blobs ...configv1.ConfigBlob) *configv1.Config {
	return &configv1.Config{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "cfg1"},
		Spec:       configv1.ConfigSpec{Config: blobs, Vars: vars},
	}
}

// newTestReconciler wires both apiReader and client to the same fake, so
// SensitiveConfig, Config status and Secret reads all see one cluster.
func newTestReconciler(t *testing.T, kr *keyring.KeyRing, objs ...client.Object) *reconciler {
	t.Helper()
	return newTestReconcilerWithFuncs(t, kr, interceptor.Funcs{}, objs...)
}

// newTestReconcilerWithFuncs is newTestReconciler with client calls
// intercepted, to inject API errors.
func newTestReconcilerWithFuncs(t *testing.T, kr *keyring.KeyRing, funcs interceptor.Funcs, objs ...client.Object) *reconciler {
	t.Helper()
	if funcs.SubResourceApply == nil {
		funcs.SubResourceApply = applyResolverStatus
	}
	sch := runtime.NewScheme()
	if err := corev1.AddToScheme(sch); err != nil {
		t.Fatalf("add corev1 to scheme: %v", err)
	}
	if err := configv1.AddToScheme(sch); err != nil {
		t.Fatalf("add configv1 to scheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(objs...).
		WithStatusSubresource(&configv1.Config{}).
		WithIndex(&configv1.Config{}, secretRefIndex, func(o client.Object) []string {
			return referencedSecretNames(o.(*configv1.Config))
		}).
		WithInterceptorFuncs(funcs).
		Build()
	return &reconciler{keyring: kr, apiReader: c, client: c}
}

// applyResolverStatus stands in for server-side apply of Config status, which
// the fake client rejects with a conflict for these aggregated types. For the
// one condition this field manager owns it does what SSA does: the applied
// ConfigResolverReady replaces the stored one, and applying without it removes
// it. Conditions owned by other controllers are kept.
func applyResolverStatus(ctx context.Context, c client.Client, subResource string, obj runtime.ApplyConfiguration, _ ...client.SubResourceApplyOption) error {
	ac, ok := obj.(*configv1apply.ConfigApplyConfiguration)
	if !ok || subResource != "status" {
		return fmt.Errorf("unexpected status apply of %T on %q", obj, subResource)
	}
	cfg := &configv1.Config{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: *ac.GetNamespace(), Name: *ac.GetName()}, cfg); err != nil {
		return err
	}
	var conds []condv1.Condition
	for _, cond := range cfg.Status.Conditions {
		if cond.Type != string(configv1.ConditionTypeConfigResolverReady) {
			conds = append(conds, cond)
		}
	}
	if ac.Status != nil {
		conds = append(conds, ac.Status.Conditions...)
	}
	cfg.Status.Conditions = conds
	return c.Status().Update(ctx, cfg)
}

// ── secretKey / secretLoader ──────────────────────────────────────────────────

func Test_secretKey(t *testing.T) {
	sk := secretKey{secret: "creds", key: "password"}
	if sk.String() != "creds/password" {
		t.Fatalf("String = %q", sk.String())
	}
	got, err := parseSecretKey(sk.String())
	if err != nil || got != sk {
		t.Fatalf("parseSecretKey(String()) = %+v, %v", got, err)
	}
	// A key may contain "/" in principle; the first "/" is the separator.
	got, err = parseSecretKey("creds/a/b")
	if err != nil || got != (secretKey{secret: "creds", key: "a/b"}) {
		t.Fatalf("parseSecretKey(creds/a/b) = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "nokey", "/k", "s/"} {
		if _, err := parseSecretKey(bad); err == nil {
			t.Errorf("parseSecretKey(%q) accepted", bad)
		}
	}
}

func Test_secretLoaderReadsEachSecretOnce(t *testing.T) {
	ctx := context.Background()
	r := newTestReconciler(t, nil, mkSecret("s", map[string]string{"k": "v"}))
	reads := 0
	counting := readerFunc(func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		reads++
		return r.apiReader.Get(ctx, key, obj, opts...)
	})
	l := newSecretLoader(counting, testNS)

	for i := 0; i < 3; i++ {
		if _, err := l.get(ctx, "s"); err != nil {
			t.Fatal(err)
		}
		if _, err := l.get(ctx, "missing"); !apierrors.IsNotFound(err) {
			t.Fatalf("missing: err = %v, want NotFound", err)
		}
	}
	if reads != 2 {
		t.Fatalf("reads = %d, want 2 (one per Secret, hits and misses cached)", reads)
	}
}

// readerFunc adapts a Get function to client.Reader.
type readerFunc func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error

func (f readerFunc) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return f(ctx, key, obj, opts...)
}

func (f readerFunc) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("not implemented")
}

// ── buildLeafResolver ─────────────────────────────────────────────────────────

func Test_buildLeafResolver(t *testing.T) {
	ctx := context.Background()
	kr := newTestKeyRing(t, "v1", "v1")
	build := func(t *testing.T, cfg *configv1.Config, objs ...client.Object) (*leafResolver, map[string]string) {
		t.Helper()
		r := newTestReconciler(t, nil, objs...)
		lr, hashes, err := buildLeafResolver(ctx, cfg, newSecretLoader(r.apiReader, testNS), kr.Fingerprint)
		if err != nil {
			t.Fatalf("buildLeafResolver: %v", err)
		}
		return lr, hashes
	}

	t.Run("resolved var: value and hash recorded", func(t *testing.T) {
		lr, hashes := build(t, mkConfig([]configv1.ConfigVar{mkVar("pw", "mysecret", "key0")}),
			mkSecret("mysecret", map[string]string{"key0": "val0"}))
		if lr.values["pw"] != "val0" || len(lr.unresolved) != 0 {
			t.Fatalf("values = %v, unresolved = %v", lr.values, lr.unresolved)
		}
		if hashes["mysecret/key0"] != kr.Fingerprint([]byte("val0")) {
			t.Errorf("hashes = %v", hashes)
		}
	})

	t.Run("missing secret is recorded, not fatal", func(t *testing.T) {
		lr, hashes := build(t, mkConfig([]configv1.ConfigVar{mkVar("pw", "nosuch", "key0")}))
		if _, ok := lr.unresolved["pw"]; !ok || len(hashes) != 0 {
			t.Fatalf("unresolved = %v, hashes = %v", lr.unresolved, hashes)
		}
	})

	t.Run("missing key is recorded, not fatal", func(t *testing.T) {
		lr, _ := build(t, mkConfig([]configv1.ConfigVar{mkVar("pw", "mysecret", "key0")}),
			mkSecret("mysecret", map[string]string{"other": "x"}))
		if _, ok := lr.unresolved["pw"]; !ok {
			t.Fatal("pw not recorded as unresolved")
		}
	})

	t.Run("nil secretRef is recorded as unresolved", func(t *testing.T) {
		lr, _ := build(t, mkConfig([]configv1.ConfigVar{{Name: "pw"}}))
		if _, ok := lr.unresolved["pw"]; !ok {
			t.Fatal("pw not recorded as unresolved")
		}
	})

	t.Run("two vars share a secret: both keys hashed", func(t *testing.T) {
		lr, hashes := build(t, mkConfig([]configv1.ConfigVar{mkVar("a", "s", "k1"), mkVar("b", "s", "k2")}),
			mkSecret("s", map[string]string{"k1": "v1", "k2": "v2"}))
		if lr.values["a"] != "v1" || lr.values["b"] != "v2" || len(hashes) != 2 {
			t.Fatalf("values = %v, hashes = %v", lr.values, hashes)
		}
	})
}

// ── resolveConfig ─────────────────────────────────────────────────────────────

func decryptBlobs(t *testing.T, kr *keyring.KeyRing, p configv1.EncryptedPayload) []configv1.ConfigBlob {
	t.Helper()
	plain, err := kr.Decrypt(p)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if p.PlainHash != kr.Fingerprint(plain) {
		t.Fatal("PlainHash does not match the decrypted payload")
	}
	var blobs []configv1.ConfigBlob
	if err := json.Unmarshal(plain, &blobs); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return blobs
}

func Test_resolveConfig(t *testing.T) {
	ctx := context.Background()
	kr := newTestKeyRing(t, "v1", "v1")
	resolve := func(t *testing.T, cfg *configv1.Config, objs ...client.Object) (resolveOutput, error) {
		t.Helper()
		r := newTestReconciler(t, kr, objs...)
		return r.resolveConfig(ctx, cfg, newSecretLoader(r.apiReader, testNS))
	}

	t.Run("referenced var: substituted, encrypted, path and hash captured", func(t *testing.T) {
		out, err := resolve(t, mkConfig(
			[]configv1.ConfigVar{mkVar("pw", "mysecret", "key0")},
			blob("/system", `{"auth":{"admin":{"password":"${vars.pw}"}}}`),
		), mkSecret("mysecret", map[string]string{"key0": "topsecret"}))
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if !reflect.DeepEqual(out.sensitivePaths, []string{"/system/auth/admin/password"}) {
			t.Errorf("sensitivePaths = %#v", out.sensitivePaths)
		}
		if out.secretKeyHashes["mysecret/key0"] != kr.Fingerprint([]byte("topsecret")) {
			t.Errorf("secretKeyHashes = %#v", out.secretKeyHashes)
		}
		if out.secretKeyHashes["mysecret/key0"] == plainSHA256("topsecret") {
			t.Fatal("the secret value is stored as an unkeyed SHA-256")
		}
		if out.payload.KeyID != "v1" {
			t.Errorf("payload.KeyID = %q, want v1", out.payload.KeyID)
		}
		blobs := decryptBlobs(t, kr, out.payload)
		mustJSONEqual(t, blobs[0].Value.Raw, `{"auth":{"admin":{"password":"topsecret"}}}`)
	})

	// Review #583 item 2: decoding into any turned numbers into float64.
	t.Run("large integers in other leaves are kept exactly", func(t *testing.T) {
		out, err := resolve(t, mkConfig(
			[]configv1.ConfigVar{mkVar("pw", "mysecret", "key0")},
			blob("/system", `{"id":9007199254740993,"neg":-9223372036854775808,"ratio":0.1,"pw":"${vars.pw}"}`),
		), mkSecret("mysecret", map[string]string{"key0": "x"}))
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		raw := string(decryptBlobs(t, kr, out.payload)[0].Value.Raw)
		for _, want := range []string{`9007199254740993`, `-9223372036854775808`, `0.1`} {
			if !strings.Contains(raw, want) {
				t.Errorf("payload %s lost %s", raw, want)
			}
		}
	})

	t.Run("undefined referenced var fails resolution", func(t *testing.T) {
		if _, err := resolve(t, mkConfig(nil, blob("/", `{"x":"${vars.ghost}"}`))); err == nil {
			t.Fatal("expected an error for an undefined variable")
		}
	})

	t.Run("unused broken var does not block resolution", func(t *testing.T) {
		out, err := resolve(t, mkConfig(
			[]configv1.ConfigVar{mkVar("unused", "nosuch", "k")},
			blob("/system", `{"hostname":"router1"}`),
		))
		if err != nil || len(out.sensitivePaths) != 0 {
			t.Fatalf("out = %+v, err = %v", out, err)
		}
	})
}

// ── reencrypt ─────────────────────────────────────────────────────────────────

func Test_reencrypt(t *testing.T) {
	t.Run("rewraps under the new primary, keeps PlainHash, writes nothing", func(t *testing.T) {
		krOld := newTestKeyRing(t, "v1", "v1")
		payload, err := krOld.Encrypt([]byte(`[{"path":"/","value":{}}]`))
		if err != nil {
			t.Fatal(err)
		}
		payload.PlainHash = "SEEDHASH"

		krNew := newTestKeyRing(t, "v2", "v1", "v2")
		r := &reconciler{keyring: krNew} // no client: reencrypt must not write
		got, err := r.reencrypt(payload)
		if err != nil {
			t.Fatalf("reencrypt: %v", err)
		}
		if got.KeyID != "v2" || got.PlainHash != "SEEDHASH" {
			t.Errorf("payload = %+v", got)
		}
		if _, err := krNew.Decrypt(got); err != nil {
			t.Errorf("not decryptable under the new primary: %v", err)
		}
	})

	t.Run("retired key surfaces ErrUnknownKeyID", func(t *testing.T) {
		r := &reconciler{keyring: newTestKeyRing(t, "v2", "v2")}
		_, err := r.reencrypt(configv1.EncryptedPayload{KeyID: "v1", PlainHash: "h", Data: []byte("stale")})
		if !errors.Is(err, keyring.ErrUnknownKeyID) {
			t.Fatalf("err = %v, want ErrUnknownKeyID", err)
		}
	})
}

// ── decide ────────────────────────────────────────────────────────────────────

func Test_decide(t *testing.T) {
	singleEntry := mkConfig(
		[]configv1.ConfigVar{mkVar("key0", "mysecret", "key0")},
		blob("/", `{"interface":[{"name":"eth0","auth":{"hash":"${vars.key0}"}}]}`),
	)
	hashOf := func(c *configv1.Config) string {
		h, err := c.Spec.GetHash()
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	kr := newTestKeyRing(t, "v1", "v1")
	fp := func(v string) string { return kr.Fingerprint([]byte(v)) }
	current := currentPayload(t, kr)
	replaced := currentPayload(t, newTestKeyRingWithKeyByte(t, "v1", 0x7f)) // same ID, other key

	cases := []struct {
		name     string
		existing *configv1.SensitiveConfigSpec // nil: no SensitiveConfig
		secrets  []client.Object
		want     decision
	}{
		{
			name: "no SensitiveConfig -> resolve",
			want: decision{action: actionResolve, why: reasons{config: true}},
		},
		{
			name:     "nothing changed -> none",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry), SecretKeyHashes: map[string]string{"mysecret/key0": fp("val0")}, Payload: current},
			secrets:  []client.Object{mkSecret("mysecret", map[string]string{"key0": "val0"})},
			want:     decision{action: actionNone},
		},
		{
			name:     "config changed -> resolve",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: "STALE", SecretKeyHashes: map[string]string{"mysecret/key0": fp("val0")}, Payload: current},
			secrets:  []client.Object{mkSecret("mysecret", map[string]string{"key0": "val0"})},
			want:     decision{action: actionResolve, why: reasons{config: true}},
		},
		{
			name:     "secret value changed -> resolve",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry), SecretKeyHashes: map[string]string{"mysecret/key0": fp("val0")}, Payload: current},
			secrets:  []client.Object{mkSecret("mysecret", map[string]string{"key0": "NEW"})},
			want:     decision{action: actionResolve, why: reasons{secret: true}},
		},
		{
			name:     "secret deleted -> resolve",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry), SecretKeyHashes: map[string]string{"mysecret/key0": fp("val0")}, Payload: current},
			want:     decision{action: actionResolve, why: reasons{secret: true}},
		},
		{
			// Review #583 item 6: an absent key used to hash like an empty value.
			name:     "empty-valued key removed -> resolve",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry), SecretKeyHashes: map[string]string{"mysecret/key0": fp("")}, Payload: current},
			secrets:  []client.Object{mkSecret("mysecret", map[string]string{"other": "x"})},
			want:     decision{action: actionResolve, why: reasons{secret: true}},
		},
		{
			name:     "keyring rotated only -> reencrypt",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry), SecretKeyHashes: map[string]string{"mysecret/key0": fp("val0")}, Payload: configv1.EncryptedPayload{KeyID: "v0", PlainHash: "ph", Data: []byte("ct")}},
			secrets:  []client.Object{mkSecret("mysecret", map[string]string{"key0": "val0"})},
			want:     decision{action: actionReencrypt, why: reasons{keyring: true}},
		},
		{
			// #579 follow-up: the header shows the key was replaced under the primary ID.
			name:     "key replaced under the primary ID -> reencrypt",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry), SecretKeyHashes: map[string]string{"mysecret/key0": fp("val0")}, Payload: replaced},
			secrets:  []client.Object{mkSecret("mysecret", map[string]string{"key0": "val0"})},
			want:     decision{action: actionReencrypt, why: reasons{keyring: true}},
		},
		{
			name:     "config changed and keyring rotated -> resolve",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: "STALE", Payload: configv1.EncryptedPayload{KeyID: "v0", PlainHash: "ph", Data: []byte("ct")}},
			want:     decision{action: actionResolve, why: reasons{config: true}},
		},
		// Review #583 item 1: incomplete payloads used to be skipped or requeued forever.
		{
			name:     "empty payload -> resolve",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry)},
			want:     decision{action: actionResolve, why: reasons{keyring: true}},
		},
		{
			name:     "payload without key ID -> resolve",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry), Payload: configv1.EncryptedPayload{PlainHash: "ph", Data: []byte("ct")}},
			want:     decision{action: actionResolve, why: reasons{keyring: true}},
		},
		{
			name:     "payload without plain hash -> resolve",
			existing: &configv1.SensitiveConfigSpec{ConfigHash: hashOf(singleEntry), Payload: configv1.EncryptedPayload{KeyID: "v1", Data: []byte("ct")}},
			want:     decision{action: actionResolve, why: reasons{keyring: true}},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestReconciler(t, kr, tt.secrets...)
			var existing *configv1.SensitiveConfig
			if tt.existing != nil {
				existing = &configv1.SensitiveConfig{Spec: *tt.existing}
			}
			got, err := r.decide(context.Background(), singleEntry, existing, newSecretLoader(r.apiReader, testNS))
			if err != nil {
				t.Fatalf("decide: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %+v (%s), want %+v (%s)", got, got.action, tt.want, tt.want.action)
			}
		})
	}
}

func Test_decideTransientSecretError(t *testing.T) {
	kr := newTestKeyRing(t, "v1", "v1")
	cfg := mkConfig([]configv1.ConfigVar{mkVar("pw", "mysecret", "key0")}, blob("/", `{"a":"${vars.pw}"}`))
	h, err := cfg.Spec.GetHash()
	if err != nil {
		t.Fatal(err)
	}
	existing := &configv1.SensitiveConfig{Spec: configv1.SensitiveConfigSpec{
		ConfigHash:      h,
		SecretKeyHashes: map[string]string{"mysecret/key0": "h"},
		Payload:         configv1.EncryptedPayload{KeyID: "v1", PlainHash: "ph", Data: []byte("ct")},
	}}
	failing := readerFunc(func(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("apiserver unavailable")
	})
	r := &reconciler{keyring: kr}
	if _, err := r.decide(context.Background(), cfg, existing, newSecretLoader(failing, testNS)); err == nil {
		t.Fatal("a transient Secret read error was treated as a change instead of returned")
	}
}

// plainSHA256 is what an unkeyed fingerprint of v would be.
func plainSHA256(v string) string {
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])
}
