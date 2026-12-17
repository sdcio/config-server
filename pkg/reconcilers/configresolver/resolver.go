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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/config-server/pkg/reconcilers/resource"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// varMarker is the opening token of a variable reference. A leaf value is a
// reference only when it is EXACTLY "${vars.<name>}". A value that merely
// contains the marker is rejected (see leafResolver.resolveLeaf) rather than
// sent to the device verbatim.
const varMarker = "${vars."

// ── Change detection ──────────────────────────────────────────────────────────

// changeResult holds the outcome of detectChange.
//
// configChanged and keyringChanged are always evaluated. secretChanged is only
// evaluated when the config is unchanged: a config change forces full
// resolution anyway, and the stored per-key hashes may refer to secretRefs that
// no longer exist. So secretChanged=false next to configChanged=true means
// "not checked", not "verified unchanged".
type changeResult struct {
	configChanged  bool
	secretChanged  bool
	keyringChanged bool
}

// needsResolution reports whether secrets must be fetched and substituted.
func (cr changeResult) needsResolution() bool {
	return cr.configChanged || cr.secretChanged
}

// needsReencryptionOnly reports whether only the keyring changed, so the
// existing payload can be re-encrypted without fetching any secrets.
func (cr changeResult) needsReencryptionOnly() bool {
	return cr.keyringChanged && !cr.needsResolution()
}

// noChange reports whether nothing requires action.
func (cr changeResult) noChange() bool {
	return !cr.configChanged && !cr.secretChanged && !cr.keyringChanged
}

// detectChange evaluates what changed since the last resolution. It also
// returns the Secrets it fetched, so resolveConfig does not fetch them again.
func (r *reconciler) detectChange(
	ctx context.Context,
	cfg *configv1.Config,
	existing *configv1.SensitiveConfig,
	hasExisting bool,
) (changeResult, map[string]*corev1.Secret, error) {
	fetched := make(map[string]*corev1.Secret)
	if !hasExisting {
		// First resolution, or the SensitiveConfig was deleted externally.
		return changeResult{configChanged: true}, fetched, nil
	}

	result := changeResult{}

	// 1. Keyring: no API call needed.
	result.keyringChanged = r.keyring.NeedsReencryption(existing.Spec.Payload)

	// 2. Config hash: any change to blobs, paths, plain values or vars.
	currentConfigHash, err := cfg.Spec.GetHash()
	if err != nil {
		return result, nil, fmt.Errorf("hash config: %w", err)
	}
	result.configChanged = currentConfigHash != existing.Spec.ConfigHash

	// 3. Secret key hashes, only when the config is unchanged (see changeResult).
	if !result.configChanged {
		for refKey, storedHash := range existing.Spec.SecretKeyHashes {
			secretName, keyName, err := splitRefKey(refKey)
			if err != nil {
				continue
			}
			secret, ok := fetched[secretName]
			if !ok {
				secret = &corev1.Secret{}
				if err := r.apiReader.Get(ctx,
					types.NamespacedName{Name: secretName, Namespace: cfg.Namespace}, secret); err != nil {
					// Deleted or unavailable: treat as changed and keep walking so
					// the change annotations are accurate.
					result.secretChanged = true
					continue
				}
				fetched[secretName] = secret
			}
			if sha256hex(secret.Data[keyName]) != storedHash {
				result.secretChanged = true
			}
		}
	}

	return result, fetched, nil
}

// ── Re-encryption ─────────────────────────────────────────────────────────────

// reencrypt rewraps an existing payload under the current primary key without
// re-resolving. It is an optimization: the caller falls back to full
// resolution when the old key is gone (keyring.ErrUnknownKeyID).
func (r *reconciler) reencrypt(ctx context.Context, sc *configv1.SensitiveConfig) error {
	if len(sc.Spec.Payload.Data) == 0 {
		return nil
	}
	plain, err := r.keyring.Decrypt(sc.Spec.Payload)
	if err != nil {
		// %w so ErrUnknownKeyID survives to the caller's errors.Is.
		return fmt.Errorf("decrypt: %w", err)
	}
	newPayload, err := r.keyring.Encrypt(plain)
	if err != nil {
		return fmt.Errorf("encrypt: %w", err)
	}
	// Only the wrapping key changed, not the content or its layout.
	newPayload.PlainHash = sc.Spec.Payload.PlainHash
	sc.Spec.Payload = newPayload

	// The keyid label makes "is anything still on key-1?" a label selector
	// rather than a decrypt-everything sweep.
	metav1.SetMetaDataLabel(&sc.ObjectMeta, config.EncryptionKeyIDKey, newPayload.KeyID)
	metav1.SetMetaDataAnnotation(&sc.ObjectMeta, config.AnnotationConfigChanged, "false")
	metav1.SetMetaDataAnnotation(&sc.ObjectMeta, config.AnnotationSecretChanged, "false")
	metav1.SetMetaDataAnnotation(&sc.ObjectMeta, config.AnnotationKeyringChanged, "true")
	return r.client.Update(ctx, sc)
}

// ── Resolution (fetch + single walk) ──────────────────────────────────────────

// resolveOutput is everything a successful resolution produces.
type resolveOutput struct {
	payload         configv1.EncryptedPayload
	secretKeyHashes map[string]string // "secretName/keyName" → hash, for change detection
	sensitivePaths  []string          // keyless leaf paths handed to the data-server
}

// resolveConfig fetches the Secrets behind the declared variables, walks the
// blobs once to substitute ${vars.<name>} and capture the keyless sensitive
// paths, then encrypts the result. Secrets in fetched are reused.
func (r *reconciler) resolveConfig(
	ctx context.Context,
	cfg *configv1.Config,
	fetched map[string]*corev1.Secret,
) (resolveOutput, error) {
	lr, secretKeyHashes, err := r.buildLeafResolver(ctx, cfg, fetched)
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
	payload.PlainHash = sha256hex(data)

	return resolveOutput{
		payload:         payload,
		secretKeyHashes: secretKeyHashes,
		sensitivePaths:  sensitivePaths,
	}, nil
}

// buildLeafResolver fetches the Secret behind every declared variable and
// returns a leafResolver plus per-key hashes for change detection.
//
// A missing Secret or key is recorded per variable rather than failing here:
// an unresolved variable only fails resolution if a leaf actually references
// it. A non-NotFound API error is returned, since it is transient.
func (r *reconciler) buildLeafResolver(
	ctx context.Context,
	cfg *configv1.Config,
	fetched map[string]*corev1.Secret,
) (*leafResolver, map[string]string, error) {
	if fetched == nil {
		fetched = make(map[string]*corev1.Secret)
	}
	lr := &leafResolver{
		values:     map[string]string{},
		unresolved: map[string]error{},
	}
	secretKeyHashes := map[string]string{}

	for i := range cfg.Spec.Vars {
		v := cfg.Spec.Vars[i]
		if v.SecretRef == nil {
			lr.unresolved[v.Name] = fmt.Errorf("variable has no secretRef")
			continue
		}
		sName, sKey := v.SecretRef.Name, v.SecretRef.Key

		secret, ok := fetched[sName]
		if !ok {
			secret = &corev1.Secret{}
			if err := r.apiReader.Get(ctx,
				types.NamespacedName{Name: sName, Namespace: cfg.Namespace}, secret); err != nil {
				if resource.IgnoreNotFound(err) == nil {
					lr.unresolved[v.Name] = fmt.Errorf(
						"secret %q not found in namespace %q", sName, cfg.Namespace)
					continue
				}
				return nil, nil, fmt.Errorf("variable %q: get secret %q: %w", v.Name, sName, err)
			}
			fetched[sName] = secret
		}

		val, ok := secret.Data[sKey]
		if !ok {
			lr.unresolved[v.Name] = fmt.Errorf("secret %q has no key %q", sName, sKey)
			continue
		}
		lr.values[v.Name] = string(val)
		secretKeyHashes[sName+"/"+sKey] = sha256hex(val)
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
func (lr *leafResolver) substituteBlobs(blobs []configv1.ConfigBlob) ([]configv1.ConfigBlob, []string, error) {
	out := make([]configv1.ConfigBlob, len(blobs))
	seen := map[string]struct{}{}
	var sensitivePaths []string

	for i, blob := range blobs {
		prefix, err := keylessXPath(blob.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("blob[%d] path %q: %w", i, blob.Path, err)
		}
		var tree any
		if err := json.Unmarshal(blob.Value.Raw, &tree); err != nil {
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

// substituteAndCapture substitutes every string leaf via resolveLeaf and
// records the keyless path of each secret-derived leaf, in one pass. Array
// levels add nothing to the path: list and leaf-list keys are wildcarded,
// which is the keyless form the data-server expects.
func substituteAndCapture(node any, path string, lr *leafResolver, paths *[]string) (any, error) {
	switch v := node.(type) {
	case string:
		newVal, sensitive, err := lr.resolveLeaf(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", pathLabel(path), err)
		}
		if sensitive {
			if path == "" {
				// A secret at the blob root has no expressible path. Skipping it
				// would fail open: the data-server would treat the secret as
				// ordinary config.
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

// splitRefKey splits a "secretName/keyName" key back into its parts.
func splitRefKey(refKey string) (secretName, keyName string, err error) {
	parts := strings.SplitN(refKey, "/", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid refKey %q: expected secretName/keyName", refKey)
	}
	return parts[0], parts[1], nil
}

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

func sha256hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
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
