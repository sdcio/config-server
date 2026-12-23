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
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	configv1 "github.com/sdcio/config-server/apis/config/v1"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// varMarker is the opening token of a variable reference. A leaf value is a
// reference only when it is EXACTLY "${vars.<name>}". A value that merely
// contains the marker is rejected (see leafResolver.resolveLeaf) rather than
// sent to the device verbatim.
const varMarker = "${vars."

// ── Change decision ───────────────────────────────────────────────────────────

// action is what a reconcile has to do to bring the SensitiveConfig up to date.
type action int

const (
	// actionNone: the SensitiveConfig matches the Config, Secrets and keyring.
	actionNone action = iota
	// actionReencrypt: only the keyring primary moved; rewrap the payload.
	actionReencrypt
	// actionResolve: fetch the Secrets and resolve the Config again.
	actionResolve
)

func (a action) String() string {
	switch a {
	case actionNone:
		return "none"
	case actionReencrypt:
		return "reencrypt"
	case actionResolve:
		return "resolve"
	}
	return fmt.Sprintf("action(%d)", int(a))
}

// reasons records what triggered a decision. It is informational only: it is
// written to the change annotations and never consulted for control flow.
type reasons struct {
	config  bool
	secret  bool
	keyring bool
}

// decision is the single outcome of change detection.
type decision struct {
	action action
	why    reasons
}

// decide works out what has to happen for cfg, given its current
// SensitiveConfig (nil when there is none). Secrets are read through secrets,
// so a following resolution reuses them.
//
// The order matters and is the whole contract: a missing or incomplete
// SensitiveConfig, a changed Config or a changed Secret key all need full
// resolution; only when none of those apply can a keyring move be handled by
// re-encrypting.
func (r *reconciler) decide(ctx context.Context, cfg *configv1.Config, existing *configv1.SensitiveConfig, secrets *secretLoader) (decision, error) {
	if existing == nil {
		return decision{action: actionResolve, why: reasons{config: true}}, nil
	}
	if !payloadComplete(existing.Spec.Payload) {
		return decision{action: actionResolve, why: reasons{keyring: true}}, nil
	}

	configHash, err := cfg.Spec.GetHash()
	if err != nil {
		return decision{}, err
	}
	if configHash != existing.Spec.ConfigHash {
		return decision{action: actionResolve, why: reasons{config: true}}, nil
	}

	secretChanged, err := secretsChanged(ctx, existing.Spec.SecretKeyHashes, secrets, r.keyring.Fingerprint)
	if err != nil {
		return decision{}, err
	}
	if secretChanged {
		return decision{action: actionResolve, why: reasons{secret: true}}, nil
	}

	if r.keyring.NeedsReencryption(existing.Spec.Payload) {
		return decision{action: actionReencrypt, why: reasons{keyring: true}}, nil
	}
	return decision{action: actionNone}, nil
}

// payloadComplete reports whether p can be decrypted and re-encrypted. A
// payload without a key ID, data or plaintext hash cannot, so it is resolved
// from scratch instead.
func payloadComplete(p configv1.EncryptedPayload) bool {
	return p.KeyID != "" && len(p.Data) > 0 && p.PlainHash != ""
}

// secretsChanged reports whether any recorded Secret key changed: the Secret
// or the key is gone, or its value fingerprints differently. A key that was
// removed counts as changed even if its value was empty. Transient read errors
// are returned, not treated as a change. fingerprint is the keyring's keyed
// fingerprint, the one the stored hashes were made with.
func secretsChanged(ctx context.Context, stored map[string]string, secrets *secretLoader, fingerprint func([]byte) string) (bool, error) {
	for ref, storedHash := range stored {
		sk, err := parseSecretKey(ref)
		if err != nil {
			return true, nil
		}
		secret, err := secrets.get(ctx, sk.secret)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		val, ok := secret.Data[sk.key]
		if !ok || fingerprint(val) != storedHash {
			return true, nil
		}
	}
	return false, nil
}

// ── Secret access ─────────────────────────────────────────────────────────────

// secretLoader reads Secrets from one namespace, each at most once per
// reconcile. Change detection and resolution share it, so a reconcile never
// reads the same Secret twice and both see the same version.
type secretLoader struct {
	reader    client.Reader
	namespace string
	found     map[string]*corev1.Secret
	missing   map[string]error
}

func newSecretLoader(reader client.Reader, namespace string) *secretLoader {
	return &secretLoader{
		reader:    reader,
		namespace: namespace,
		found:     map[string]*corev1.Secret{},
		missing:   map[string]error{},
	}
}

// get returns the named Secret. A NotFound error is remembered; other errors
// are not, so a later call retries them.
func (l *secretLoader) get(ctx context.Context, name string) (*corev1.Secret, error) {
	if s, ok := l.found[name]; ok {
		return s, nil
	}
	if err, ok := l.missing[name]; ok {
		return nil, err
	}
	s := &corev1.Secret{}
	err := l.reader.Get(ctx, types.NamespacedName{Namespace: l.namespace, Name: name}, s)
	switch {
	case err == nil:
		l.found[name] = s
		return s, nil
	case apierrors.IsNotFound(err):
		l.missing[name] = err
		return nil, err
	default:
		return nil, err
	}
}

// secretKey names one key of one Secret. Its string form is the key of
// SensitiveConfigSpec.SecretKeyHashes.
type secretKey struct {
	secret string
	key    string
}

func (k secretKey) String() string { return configv1.SecretKeyRef(k.secret, k.key) }

// parseSecretKey is the inverse of secretKey.String. Secret names cannot
// contain "/", so the first "/" separates the parts.
func parseSecretKey(s string) (secretKey, error) {
	name, key, ok := strings.Cut(s, "/")
	if !ok || name == "" || key == "" {
		return secretKey{}, fmt.Errorf("invalid secret key reference %q: want <secretName>/<key>", s)
	}
	return secretKey{secret: name, key: key}, nil
}

// ── Re-encryption ─────────────────────────────────────────────────────────────

// reencrypt rewraps p under the current primary key and returns the new
// payload; it writes nothing. The plaintext hash is carried over, since only
// the wrapping key changed. A retired key surfaces as keyring.ErrUnknownKeyID
// and a key replaced under the same ID as keyring.ErrKeyChanged; the caller
// handles both by resolving again.
func (r *reconciler) reencrypt(p configv1.EncryptedPayload) (configv1.EncryptedPayload, error) {
	plain, err := r.keyring.Decrypt(p)
	if err != nil {
		return configv1.EncryptedPayload{}, fmt.Errorf("decrypt: %w", err)
	}
	out, err := r.keyring.Encrypt(plain)
	if err != nil {
		return configv1.EncryptedPayload{}, fmt.Errorf("encrypt: %w", err)
	}
	out.PlainHash = p.PlainHash
	return out, nil
}

// ── Resolution ────────────────────────────────────────────────────────────────

// resolveOutput is everything a successful resolution produces.
type resolveOutput struct {
	payload         configv1.EncryptedPayload
	secretKeyHashes map[string]string
	sensitivePaths  []string
}

// resolveConfig substitutes every ${vars.<name>} reference in cfg's blobs,
// captures the keyless sensitive paths, and encrypts the result.
func (r *reconciler) resolveConfig(ctx context.Context, cfg *configv1.Config, secrets *secretLoader) (resolveOutput, error) {
	lr, secretKeyHashes, err := buildLeafResolver(ctx, cfg, secrets, r.keyring.Fingerprint)
	if err != nil {
		return resolveOutput{}, err
	}
	resolvedBlobs, sensitivePaths, err := lr.substituteBlobs(cfg.Spec.Config)
	if err != nil {
		return resolveOutput{}, err
	}
	data, err := json.Marshal(resolvedBlobs)
	if err != nil {
		return resolveOutput{}, err
	}
	payload, err := r.keyring.Encrypt(data)
	if err != nil {
		return resolveOutput{}, err
	}
	payload.PlainHash = r.keyring.Fingerprint(data)
	return resolveOutput{payload: payload, secretKeyHashes: secretKeyHashes, sensitivePaths: sensitivePaths}, nil
}

// buildLeafResolver reads the Secret key behind every declared variable and
// returns a leafResolver plus the fingerprint of each key it read.
//
// A missing Secret or key is recorded per variable rather than failing here:
// an unresolved variable only fails resolution if a leaf references it. Other
// read errors are transient and returned.
func buildLeafResolver(ctx context.Context, cfg *configv1.Config, secrets *secretLoader, fingerprint func([]byte) string) (*leafResolver, map[string]string, error) {
	lr := &leafResolver{values: map[string]string{}, unresolved: map[string]error{}}
	secretKeyHashes := map[string]string{}

	for i := range cfg.Spec.Vars {
		v := cfg.Spec.Vars[i]
		if v.SecretRef == nil {
			lr.unresolved[v.Name] = fmt.Errorf("variable has no secretRef")
			continue
		}
		sk := secretKey{secret: v.SecretRef.Name, key: v.SecretRef.Key}

		secret, err := secrets.get(ctx, sk.secret)
		if apierrors.IsNotFound(err) {
			lr.unresolved[v.Name] = fmt.Errorf("secret %q not found in namespace %q", sk.secret, cfg.Namespace)
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("variable %q: get secret %q: %w", v.Name, sk.secret, err)
		}

		val, ok := secret.Data[sk.key]
		if !ok {
			lr.unresolved[v.Name] = fmt.Errorf("secret %q has no key %q", sk.secret, sk.key)
			continue
		}
		lr.values[v.Name] = string(val)
		secretKeyHashes[sk.String()] = fingerprint(val)
	}
	return lr, secretKeyHashes, nil
}

// leafResolver decides, for a single string leaf, its resolved value and
// whether it is secret-derived. It is the seam between the exact-match engine
// and the tree walk: replacing resolveLeaf (and exactVarName) with an
// expression evaluator later leaves the walk and path capture untouched.
type leafResolver struct {
	values     map[string]string // varName → resolved value
	unresolved map[string]error  // varName → why it could not be resolved
}

// resolveLeaf returns the resolved value, whether it is secret-derived (and so
// a sensitive path), and an error for an unresolved or invalid reference.
//
// Exact-match contract: a leaf is a reference only when it is EXACTLY
// "${vars.<name>}". A value that merely contains the marker (interpolation,
// multiple placeholders, malformed) is rejected rather than sent verbatim.
func (lr *leafResolver) resolveLeaf(s string) (string, bool, error) {
	name := exactVarName(s)
	if name == "" {
		if strings.Contains(s, varMarker) {
			return "", false, fmt.Errorf(
				"value %q: only an exact %s<name>} reference is supported "+
					"(interpolation and expressions are not yet available)", s, varMarker)
		}
		return s, false, nil
	}
	if val, ok := lr.values[name]; ok {
		return val, true, nil
	}
	if reason, ok := lr.unresolved[name]; ok {
		return "", false, fmt.Errorf("variable %q: %w", name, reason)
	}
	return "", false, fmt.Errorf("undefined variable %s%s}", varMarker, name)
}

// exactVarName returns the variable name when s is exactly "${vars.<name>}",
// else "".
func exactVarName(s string) string {
	if !strings.HasPrefix(s, varMarker) || !strings.HasSuffix(s, "}") {
		return ""
	}
	name := s[len(varMarker) : len(s)-1]
	if name == "" || !isValidVarName(name) {
		return ""
	}
	return name
}

// isValidVarName matches the ConfigVar.Name pattern ^[a-zA-Z0-9_.-]+$. Because
// it rejects '}' and '$', "${vars.a}${vars.b}" is not mistaken for a single
// reference and falls through to the interpolation guard.
func isValidVarName(name string) bool {
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_' || c == '.' || c == '-':
		default:
			return false
		}
	}
	return true
}

// substituteBlobs walks each blob once, substituting references and capturing
// the unique, sorted, keyless sensitive paths.
//
// Numbers are decoded as json.Number, so every leaf that is not a reference is
// re-encoded exactly as written: integers beyond 2^53 (counters, 64-bit IDs)
// would otherwise be rounded through float64.
func (lr *leafResolver) substituteBlobs(blobs []configv1.ConfigBlob) ([]configv1.ConfigBlob, []string, error) {
	out := make([]configv1.ConfigBlob, len(blobs))
	seen := map[string]struct{}{}
	var sensitivePaths []string

	for i, blob := range blobs {
		prefix, err := keylessXPath(blob.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("blob[%d] path %q: %w", i, blob.Path, err)
		}
		tree, err := decodeJSON(blob.Value.Raw)
		if err != nil {
			return nil, nil, fmt.Errorf("blob[%d] unmarshal: %w", i, err)
		}

		var paths []string
		newTree, err := substituteAndCapture(tree, prefix, lr, &paths)
		if err != nil {
			return nil, nil, fmt.Errorf("blob[%d]: %w", i, err)
		}
		for _, p := range paths {
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				sensitivePaths = append(sensitivePaths, p)
			}
		}

		raw, err := json.Marshal(newTree)
		if err != nil {
			return nil, nil, fmt.Errorf("blob[%d] marshal: %w", i, err)
		}
		out[i] = configv1.ConfigBlob{Path: blob.Path, Value: runtime.RawExtension{Raw: raw}}
	}

	sort.Strings(sensitivePaths)
	return out, sensitivePaths, nil
}

// decodeJSON decodes raw with numbers kept as json.Number, and rejects
// trailing data after the value.
func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("unexpected data after the JSON value")
	}
	return v, nil
}

// substituteAndCapture substitutes every string leaf via resolveLeaf and
// records the keyless path of each secret-derived leaf, in one pass. Array
// levels add nothing to the path: list and leaf-list keys are wildcarded,
// which is the keyless form the data-server expects. A secret at the blob root
// has no addressable path and is rejected rather than sent unmarked.
func substituteAndCapture(node any, path string, lr *leafResolver, paths *[]string) (any, error) {
	switch v := node.(type) {
	case string:
		newVal, sensitive, err := lr.resolveLeaf(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", pathLabel(path), err)
		}
		if sensitive {
			if path == "" {
				return nil, fmt.Errorf(
					"secret-derived value at the blob root has no addressable path; " +
						"nest it under a container, or give the blob a non-root path")
			}
			*paths = append(*paths, path)
		}
		return newVal, nil
	case map[string]any:
		for k, child := range v {
			nv, err := substituteAndCapture(child, path+"/"+k, lr, paths)
			if err != nil {
				return nil, err
			}
			v[k] = nv
		}
		return v, nil
	case []any:
		for i, child := range v {
			nv, err := substituteAndCapture(child, path, lr, paths)
			if err != nil {
				return nil, err
			}
			v[i] = nv
		}
		return v, nil
	default:
		return node, nil
	}
}

func pathLabel(p string) string {
	if p == "" {
		return "(root)"
	}
	return p
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// referencedSecretNames returns the unique Secret names the Config's variables
// refer to. It backs the field index used by the Secret watch.
func referencedSecretNames(cfg *configv1.Config) []string {
	var names []string
	seen := map[string]struct{}{}
	for i := range cfg.Spec.Vars {
		ref := cfg.Spec.Vars[i].SecretRef
		if ref == nil || ref.Name == "" {
			continue
		}
		if _, ok := seen[ref.Name]; ok {
			continue
		}
		seen[ref.Name] = struct{}{}
		names = append(names, ref.Name)
	}
	return names
}

// keylessXPath parses an xpath and renders it without key predicates:
// "/network-instance[name=default]/protocols" → "/network-instance/protocols".
// An empty or root path is "", so leaf paths stay rooted at the blob.
func keylessXPath(p string) (string, error) {
	if p == "" || p == "/" {
		return "", nil
	}
	parsed, err := sdcpb.ParsePath(p)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, e := range parsed.GetElem() {
		b.WriteString("/")
		b.WriteString(e.GetName())
	}
	return b.String(), nil
}