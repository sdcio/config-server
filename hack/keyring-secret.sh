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
#   hack/keyring-secret.sh [key-id] [namespace] | kubectl create -f -
#
# Use kubectl create (or kubectl apply --server-side), never a plain
# kubectl apply: client-side apply copies the whole object, keyring.json
# included, into the kubectl.kubernetes.io/last-applied-configuration
# annotation, so the plaintext key would end up in the Secret's metadata, which
# far more clients can read than its data.
#
# The controller mounts this Secret at /etc/sdc/keyring (optional mount), and
# pkg/keyring loads keyring.json from it. The entry must be named keyring.json:
# a Secret with only other entries makes the controller exit. No key is checked
# into the repo: each install generates its own.
#
# Key IDs are written onto encrypted objects as the config.sdcio.dev/keyid
# label, so they must be valid label values.
#
# Rotation (edit the existing Secret with kubectl edit, do not regenerate it):
#   1. Generate a key:  head -c 32 /dev/urandom | base64
#   2. Add it under "keys" with a NEW ID and set "primary" to that ID. Never
#      put a different key under an existing ID: the controller rejects that
#      reload and keeps the previous keys.
#   3. Keep the old entry until nothing references it. Both kinds hold
#      encrypted payloads, so check both:
#        kubectl get sensitiveconfigs,targetsnapshots -A -l config.sdcio.dev/keyid=<old-id>
#   4. Remove the old entry.
#
# "hashKey" is not part of rotation. It keys the fingerprints stored next to
# the encrypted payloads (so they cannot be used to test guessed values) and
# must stay the same: the controller refuses a reload that changes it, and
# changing it on a restart re-resolves and re-applies every Config once.
set -euo pipefail

key_id="${1:-key-$(date -u +%Y%m%d)}"
namespace="${2:-sdc-system}"

if ! [[ "${key_id}" =~ ^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$ ]]; then
  echo "invalid key id '${key_id}': must be a valid Kubernetes label value" >&2
  exit 1
fi

key="$(head -c 32 /dev/urandom | base64 | tr -d '\n')"
hash_key="$(head -c 32 /dev/urandom | base64 | tr -d '\n')"

cat <<EOF
apiVersion: v1
kind: Secret
type: Opaque
metadata:
  name: config-keyring
  namespace: ${namespace}
stringData:
  keyring.json: |
    {"primary":"${key_id}","keys":{"${key_id}":"${key}"},"hashKey":"${hash_key}"}
EOF