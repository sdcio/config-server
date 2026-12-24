/*
Copyright 2024 Nokia.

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
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// MinPriority is the lowest priority a Config or ConfigSet can have; the
// lower ones are not for users.
const MinPriority = 2

// ValidatePriority rejects a priority below MinPriority. Config and ConfigSet
// call it on create and on update alike, so a value refused on create cannot
// be set by an update.
func ValidatePriority(priority int32, fldPath *field.Path) field.ErrorList {
	if priority < MinPriority {
		return field.ErrorList{field.Invalid(fldPath, priority, "must be 2 or more")}
	}
	return nil
}
