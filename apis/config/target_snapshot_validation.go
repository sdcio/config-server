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
	"encoding/json"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// ValidateTargetSnapshotSpec checks every entry when a snapshot is written.
// The snapshot is the one record of what was applied: a bad entry would only
// show at recovery, when there is nothing to fall back on. Entries of Configs
// with and without vars are checked alike:
//   - the key is a valid Config name;
//   - uid and configHash are set;
//   - the payload is complete: data and plainHash, and a well-formed keyID
//     when it is encrypted;
//   - an entry in clear (no keyID) holds JSON and has no sensitivePaths: only
//     a Config with vars has those, and it is always encrypted;
//   - sensitivePaths are absolute.
//
// secretKeyHashes are not part of an entry, and sensitivePaths are optional:
// a Config without vars has none.
func ValidateTargetSnapshotSpec(spec *TargetSnapshotSpec) field.ErrorList {
	var allErrs field.ErrorList
	configsPath := field.NewPath("spec", "configs")
	for name, entry := range spec.Configs {
		entryPath := configsPath.Key(name)
		for _, msg := range validation.IsDNS1123Subdomain(name) {
			allErrs = append(allErrs, field.Invalid(entryPath, name, "must be a Config name: "+msg))
		}
		if entry.UID == "" {
			allErrs = append(allErrs, field.Required(entryPath.Child("uid"), ""))
		}
		if entry.ConfigHash == "" {
			allErrs = append(allErrs, field.Required(entryPath.Child("configHash"), ""))
		}
		payloadPath := entryPath.Child("payload")
		allErrs = append(allErrs, validatePayload(entry.Payload, payloadPath, false)...)
		if entry.Payload.KeyID == "" {
			if len(entry.Payload.Data) > 0 && !json.Valid(entry.Payload.Data) {
				allErrs = append(allErrs, field.Invalid(payloadPath.Child("data"), "",
					"an entry in clear (no keyID) must hold the config as JSON"))
			}
			if len(entry.SensitivePaths) > 0 {
				allErrs = append(allErrs, field.Forbidden(entryPath.Child("sensitivePaths"),
					"an entry with sensitive paths must be encrypted (payload.keyID)"))
			}
		}
		allErrs = append(allErrs, validateSensitivePaths(entry.SensitivePaths, entryPath.Child("sensitivePaths"))...)
	}
	return allErrs
}
