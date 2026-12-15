#!/usr/bin/env bash
# Copyright 2026 Nokia.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Prints a config-keyring Secret with a freshly generated AES-256 key.
#
#   hack/keyring-secret.sh [key-id] [namespace] | kubectl apply -f -
#
# The controller mounts this Secret at /etc/sdc/keyring (optional mount), and
# pkg/keyring loads keyring.json from it. No key is checked into the repo: each
# install generates its own.
#
# Key IDs are written onto encrypted objects as the config.sdcio.dev/keyid
# label, so they must be valid label values.
#
# Rotation (edit the existing Secret, do not regenerate it):
#   1. Generate a key:  head -c 32 /dev/urandom | base64
#   2. Add it under "keys" with a new ID and set "primary" to that ID.
#   3. Keep the old entry until nothing references it:
#        kubectl get sensitiveconfigs -A -l config.sdcio.dev/keyid=<old-id>
#   4. Remove the old entry.
set -euo pipefail

key_id="${1:-key-$(date -u +%Y%m%d)}"
namespace="${2:-sdc-system}"

if ! [[ "${key_id}" =~ ^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$ ]]; then
  echo "invalid key id '${key_id}': must be a valid Kubernetes label value" >&2
  exit 1
fi

key="$(head -c 32 /dev/urandom | base64 | tr -d '\n')"

cat <<EOF
apiVersion: v1
kind: Secret
type: Opaque
metadata:
  name: config-keyring
  namespace: ${namespace}
  labels:
    config.sdcio.dev/keyring: "true"
stringData:
  keyring.json: |
    {"primary":"${key_id}","keys":{"${key_id}":"${key}"}}
EOF