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
	// EncryptionKeyIDKey is the label on objects with an encrypted payload
	// (SensitiveConfig, TargetSnapshot) naming the keyring key it was encrypted
	// with. It makes "is anything still on key X?" a label selector, which is
	// the check before retiring a key:
	//
	//	kubectl get sensitiveconfigs -A -l config.sdcio.dev/keyid=<old-id>
	EncryptionKeyIDKey = GroupName + "/" + "keyid"
)
