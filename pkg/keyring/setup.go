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
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
// It returns (nil, nil) when nothing is mounted there: the file is missing and
// its directory is missing or empty. That is also what kubelet mounts for the
// optional volume when the Secret does not exist (it may add its own hidden
// ..data entries, which are ignored). Absence is not an error here, because
// whether it matters depends on which reconcilers are enabled; they assert the
// keyring when they set up.
//
// Everything else IS an error: a keyring that is unreadable or malformed, and a
// directory that holds files but not this one, which is what a Secret whose
// entry is named differently (keyring, keyring.yaml) mounts. Treating those as
// "not mounted" would turn a typo in the Secret into a silent no-op for every
// sensitive-data path, the failure mode most worth avoiding.
//
// Load does not watch the file. Register a FileWatcher for that, and the
// rotation handling with KeyRing.OnRotate.
func Load(path string) (*KeyRing, error) {
	kr, err := NewFromFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if others := visibleEntries(filepath.Dir(path)); len(others) > 0 {
			return nil, fmt.Errorf(
				"keyring %q not found, but its directory holds %s: the keyring Secret must store the keyring under the key %q",
				path, strings.Join(others, ", "), filepath.Base(path),
			)
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return kr, nil
}

// visibleEntries lists the names in dir that do not start with a dot. Kubelet
// keeps its own bookkeeping (..data and timestamped directories) as dot
// entries in every Secret volume; the Secret's keys are the rest. A directory
// that cannot be read yields nothing.
func visibleEntries(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	return names
}
