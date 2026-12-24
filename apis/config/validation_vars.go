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

import (
	"fmt"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// The aggregated apiserver serves these types without CRDs, so kubebuilder
// validation markers on the Go types are never enforced. The rules below are
// what admission actually checks.

// varNameRegexp is the ConfigVar.Name format. It excludes "}" and "$", so a
// ${vars.<name>} reference has exactly one parse.
var varNameRegexp = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// maxVarNameLength bounds ConfigVar.Name.
const maxVarNameLength = 253

// ValidateConfigVars checks spec.vars: every variable has a well-formed, unique
// name and exactly one value source (secretRef, the only one today) with a
// valid Secret name and key. secretRef.optional: true is rejected: what a
// missing Secret should mean for device config (an empty value, no leaf, a
// failure) is not decided, and allowing it later is easier than taking it back.
func ValidateConfigVars(vars []ConfigVar, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	seen := make(map[string]struct{}, len(vars))

	for i := range vars {
		v := vars[i]
		idxPath := fldPath.Index(i)

		namePath := idxPath.Child("name")
		switch {
		case v.Name == "":
			allErrs = append(allErrs, field.Required(namePath, ""))
		case len(v.Name) > maxVarNameLength:
			allErrs = append(allErrs, field.TooLong(namePath, "", maxVarNameLength))
		case !varNameRegexp.MatchString(v.Name):
			allErrs = append(allErrs, field.Invalid(namePath, v.Name,
				"must consist of alphanumeric characters, '_', '.' or '-'"))
		}
		if v.Name != "" {
			if _, dup := seen[v.Name]; dup {
				allErrs = append(allErrs, field.Duplicate(namePath, v.Name))
			}
			seen[v.Name] = struct{}{}
		}

		refPath := idxPath.Child("secretRef")
		if v.SecretRef == nil {
			allErrs = append(allErrs, field.Required(refPath, "a value source is required"))
			continue
		}
		if v.SecretRef.Name == "" {
			allErrs = append(allErrs, field.Required(refPath.Child("name"), ""))
		} else {
			for _, msg := range validation.IsDNS1123Subdomain(v.SecretRef.Name) {
				allErrs = append(allErrs, field.Invalid(refPath.Child("name"), v.SecretRef.Name, msg))
			}
		}
		if v.SecretRef.Optional != nil && *v.SecretRef.Optional {
			allErrs = append(allErrs, field.Forbidden(refPath.Child("optional"),
				"optional secret references are not supported yet: a missing Secret fails resolution"))
		}
		if v.SecretRef.Key == "" {
			allErrs = append(allErrs, field.Required(refPath.Child("key"), ""))
		} else {
			for _, msg := range validation.IsConfigMapKey(v.SecretRef.Key) {
				allErrs = append(allErrs, field.Invalid(refPath.Child("key"), v.SecretRef.Key, msg))
			}
		}
	}
	return allErrs
}

// ValidateSensitiveConfig checks what the resolver must produce: a
// SensitiveConfig controlled by the Config of the same name, with a complete
// encrypted payload. It does not apply the user-facing Config rules.
func ValidateSensitiveConfig(sc *SensitiveConfig) field.ErrorList {
	allErrs := validateSensitiveConfigOwner(sc)

	specPath := field.NewPath("spec")
	if sc.Spec.ConfigHash == "" {
		allErrs = append(allErrs, field.Required(specPath.Child("configHash"), ""))
	}

	allErrs = append(allErrs, validatePayload(sc.Spec.Payload, specPath.Child("payload"), true)...)

	for ref := range sc.Spec.SecretKeyHashes {
		if name, key, ok := strings.Cut(ref, "/"); !ok || name == "" || key == "" {
			allErrs = append(allErrs, field.Invalid(specPath.Child("secretKeyHashes").Key(ref), ref,
				"must be <secretName>/<key>"))
		}
	}
	allErrs = append(allErrs, validateSensitivePaths(sc.Spec.SensitivePaths, specPath.Child("sensitivePaths"))...)
	return allErrs
}

// validatePayload checks a payload is complete: data and plainHash, and a
// well-formed keyID. encrypted requires the keyID; without it the payload is
// in clear, which only a TargetSnapshot entry may be.
func validatePayload(p EncryptedPayload, fldPath *field.Path, encrypted bool) field.ErrorList {
	var allErrs field.ErrorList
	switch {
	case p.KeyID != "":
		for _, msg := range validation.IsValidLabelValue(p.KeyID) {
			allErrs = append(allErrs, field.Invalid(fldPath.Child("keyID"), p.KeyID, msg))
		}
	case encrypted:
		allErrs = append(allErrs, field.Required(fldPath.Child("keyID"), ""))
	}
	if p.PlainHash == "" {
		allErrs = append(allErrs, field.Required(fldPath.Child("plainHash"), ""))
	}
	if len(p.Data) == 0 {
		allErrs = append(allErrs, field.Required(fldPath.Child("data"), ""))
	}
	return allErrs
}

// validateSensitivePaths requires absolute paths.
func validateSensitivePaths(paths []string, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	for i, p := range paths {
		if !strings.HasPrefix(p, "/") {
			allErrs = append(allErrs, field.Invalid(fldPath.Index(i), p, "must be an absolute path starting with '/'"))
		}
	}
	return allErrs
}

// validateSensitiveConfigOwner requires exactly one controller reference, to
// the Config with the same name (in the same namespace, as owner references
// always are).
func validateSensitiveConfigOwner(sc *SensitiveConfig) field.ErrorList {
	ownerPath := field.NewPath("metadata", "ownerReferences")
	owner := metav1.GetControllerOfNoCopy(sc)
	if owner == nil {
		return field.ErrorList{field.Required(ownerPath,
			fmt.Sprintf("a SensitiveConfig must be controlled by the Config %q", sc.Name))}
	}
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	if err != nil || gv.Group != GroupName || owner.Kind != ConfigKind || owner.Name != sc.Name {
		return field.ErrorList{field.Invalid(ownerPath, fmt.Sprintf("%s %s/%s", owner.APIVersion, owner.Kind, owner.Name),
			fmt.Sprintf("the controller must be the Config %q (%s)", sc.Name, GroupName))}
	}
	return nil
}
