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
	"strings"
)

// Helpers shared by the resource implementations (*_resource.go), so the
// boilerplate every resource needs is written, and fixed, once.

// tableName is the Name cell of a resource's table: "<kind>.<group>/<name>",
// e.g. "config.config.sdcio.dev/intent1".
func tableName(kind, name string) string {
	return fmt.Sprintf("%s.%s/%s", strings.ToLower(kind), GroupName, name)
}
