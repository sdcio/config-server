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
	"errors"
	"io/fs"
	"os"
)

// DefaultPath is the projected Secret volume location. The DIRECTORY is the
// mount point — see FileWatcher for why subPath breaks rotation.
const DefaultPath = "/etc/sdc/keyring/" + DataKey

// PathEnvVar overrides DefaultPath.
const PathEnvVar = "SDC_KEYRING_PATH"

// Path returns the keyring file path: PathEnvVar when it is set to a non-empty
// value, DefaultPath otherwise. An empty value counts as unset, because
// templating tools (Helm, Kustomize) routinely render unset values as "".
func Path() string {
	if p := os.Getenv(PathEnvVar); p != "" {
		return p
	}
	return DefaultPath
}

// Load reads the keyring at path.
//
// It returns (nil, nil) when nothing is mounted there. Absence is not an error
// here, because whether it matters depends on which reconcilers are enabled;
// they assert the keyring when they set up.
//
// A keyring that is present but unreadable or malformed IS an error. Treating
// that the same as "not mounted" would turn a typo in the Secret into a silent
// no-op for every sensitive-data path — the failure mode most worth avoiding.
//
// Load does not watch the file. Register a FileWatcher for that, and the
// rotation handling with KeyRing.OnRotate.
func Load(path string) (*KeyRing, error) {
	kr, err := NewFromFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return kr, nil
}