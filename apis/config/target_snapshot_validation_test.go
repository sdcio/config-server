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
	"strings"
	"testing"
)

func TestValidateTargetSnapshotSpec(t *testing.T) {
	encrypted := func() TargetSnapshotEntry {
		return TargetSnapshotEntry{
			UID:            "uid-1",
			ConfigHash:     "h",
			Payload:        EncryptedPayload{KeyID: "k1", PlainHash: "p", Data: []byte{1, 2, 3}},
			SensitivePaths: []string{"/system/password"},
		}
	}
	inClear := func() TargetSnapshotEntry {
		return TargetSnapshotEntry{
			UID:        "uid-2",
			ConfigHash: "h",
			Payload:    EncryptedPayload{PlainHash: "p", Data: []byte(`[{"path":"/system","value":{}}]`)},
		}
	}
	for _, tc := range []struct {
		name   string
		key    string
		entry  func() TargetSnapshotEntry
		mutate func(*TargetSnapshotEntry)
		want   string // a substring of the error, "" for valid
	}{
		{name: "encrypted, with vars", key: "cfg1", entry: encrypted},
		{name: "encrypted, without vars", key: "cfg1", entry: encrypted, mutate: func(e *TargetSnapshotEntry) { e.SensitivePaths = nil }},
		{name: "in clear", key: "cfg2", entry: inClear},
		{name: "bad config name", key: "Not_A_Name", entry: inClear, want: "must be a Config name"},
		{name: "no uid", key: "cfg1", entry: inClear, mutate: func(e *TargetSnapshotEntry) { e.UID = "" }, want: "uid"},
		{name: "no configHash", key: "cfg1", entry: inClear, mutate: func(e *TargetSnapshotEntry) { e.ConfigHash = "" }, want: "configHash"},
		{name: "no data", key: "cfg1", entry: encrypted, mutate: func(e *TargetSnapshotEntry) { e.Payload.Data = nil }, want: "payload.data"},
		{name: "no plainHash", key: "cfg1", entry: encrypted, mutate: func(e *TargetSnapshotEntry) { e.Payload.PlainHash = "" }, want: "payload.plainHash"},
		{name: "bad keyID", key: "cfg1", entry: encrypted, mutate: func(e *TargetSnapshotEntry) { e.Payload.KeyID = "not a key/id" }, want: "payload.keyID"},
		{name: "in clear, not JSON", key: "cfg1", entry: inClear, mutate: func(e *TargetSnapshotEntry) { e.Payload.Data = []byte{0xff} }, want: "as JSON"},
		{name: "in clear, sensitive paths", key: "cfg1", entry: inClear, mutate: func(e *TargetSnapshotEntry) { e.SensitivePaths = []string{"/a"} }, want: "must be encrypted"},
		{name: "relative sensitive path", key: "cfg1", entry: encrypted, mutate: func(e *TargetSnapshotEntry) { e.SensitivePaths = []string{"system/password"} }, want: "absolute path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := tc.entry()
			if tc.mutate != nil {
				tc.mutate(&entry)
			}
			errs := ValidateTargetSnapshotSpec(&TargetSnapshotSpec{Configs: map[string]TargetSnapshotEntry{tc.key: entry}})
			if tc.want == "" {
				if len(errs) != 0 {
					t.Fatalf("want valid, got %v", errs)
				}
				return
			}
			if !strings.Contains(errs.ToAggregate().Error(), tc.want) {
				t.Fatalf("want an error with %q, got %v", tc.want, errs)
			}
		})
	}
}
