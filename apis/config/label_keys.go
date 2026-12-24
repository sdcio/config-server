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

const (
	TargetNameKey = GroupName + "/" + "targetName"
	// EncryptionKeyIDKey is the label on every object with an encrypted
	// payload (SensitiveConfig and TargetSnapshot) naming the keyring key it
	// was encrypted with. It makes "is anything still on key X?" a label
	// selector, which is the check before retiring a key. The check must cover
	// every kind that holds a payload, not only SensitiveConfigs: the snapshot
	// of a target that is disconnected may still be on the old key after all
	// SensitiveConfigs have moved, and recovery needs it. A key can be removed
	// from the keyring only when this returns nothing:
	//
	//	kubectl get sensitiveconfigs,targetsnapshots -A -l config.sdcio.dev/keyid=<old-id>
	EncryptionKeyIDKey = GroupName + "/" + "keyid"
)

// Annotations the resolver writes on a SensitiveConfig, recording what
// triggered the last write. Informational only; nothing reads them.
const (
	AnnotationConfigChanged  = GroupName + "/" + "change-config"
	AnnotationSecretChanged  = GroupName + "/" + "change-secret"
	AnnotationKeyringChanged = GroupName + "/" + "change-keyring"
)
