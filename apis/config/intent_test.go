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
	"testing"

	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"k8s.io/apimachinery/pkg/runtime"
)

func testIntentSource() IntentSource {
	return IntentSource{
		Name:      "default.cfg1",
		Priority:  10,
		Revertive: false,
		Orphan:    true,
		Blobs: []ConfigBlob{{
			Path:  "/system",
			Value: runtime.RawExtension{Raw: []byte(`{"password":"s3cret"}`)},
		}},
		SensitivePaths: []string{"/system/password"},
		RevertPaths:    []*sdcpb.Path{{Elem: []*sdcpb.PathElem{{Name: "interface"}}}},
	}
}

// Every kind gets the fields it needs from the same source, and no others.
func TestBuildIntent(t *testing.T) {
	for _, tc := range []struct {
		kind                         IntentKind
		update, previously, reverted bool
	}{
		{kind: IntentApply, update: true},
		{kind: IntentReplay, update: true, previously: true},
		{kind: IntentRevert, update: true, reverted: true},
		{kind: IntentDelete},
	} {
		intent, err := BuildIntent(tc.kind, testIntentSource())
		if err != nil {
			t.Fatalf("kind %d: %v", tc.kind, err)
		}
		if intent.GetIntent() != "default.cfg1" {
			t.Errorf("kind %d: intent = %q", tc.kind, intent.GetIntent())
		}
		if got := len(intent.GetUpdate()) == 1; got != tc.update {
			t.Errorf("kind %d: has update = %v, want %v", tc.kind, got, tc.update)
		}
		if tc.update {
			if intent.GetPriority() != 10 || !intent.GetNonRevertive() || len(intent.GetSensitivePaths()) != 1 {
				t.Errorf("kind %d: priority %d, nonRevertive %v, sensitive paths %d; want 10, true, 1",
					tc.kind, intent.GetPriority(), intent.GetNonRevertive(), len(intent.GetSensitivePaths()))
			}
			if string(intent.GetUpdate()[0].GetValue().GetJsonVal()) != `{"password":"s3cret"}` {
				t.Errorf("kind %d: value = %s", tc.kind, intent.GetUpdate()[0].GetValue().GetJsonVal())
			}
			if intent.GetDelete() || intent.GetOrphan() {
				t.Errorf("kind %d: delete %v, orphan %v; want neither", tc.kind, intent.GetDelete(), intent.GetOrphan())
			}
		}
		if intent.GetPreviouslyApplied() != tc.previously {
			t.Errorf("kind %d: previouslyApplied = %v", tc.kind, intent.GetPreviouslyApplied())
		}
		if got := len(intent.GetRevertPaths()) == 1; got != tc.reverted {
			t.Errorf("kind %d: has revert paths = %v, want %v", tc.kind, got, tc.reverted)
		}
	}

	del, err := BuildIntent(IntentDelete, testIntentSource())
	if err != nil {
		t.Fatal(err)
	}
	if !del.GetDelete() || !del.GetDeleteIgnoreNoExist() || !del.GetOrphan() {
		t.Errorf("delete: delete %v, ignoreNoExist %v, orphan %v; want all", del.GetDelete(), del.GetDeleteIgnoreNoExist(), del.GetOrphan())
	}
	if del.GetPriority() != 0 || del.GetNonRevertive() || len(del.GetSensitivePaths()) != 0 {
		t.Errorf("delete carries config settings: %v", del)
	}
}

// The dry-run of a Config builds the same intent as its transaction: with
// the non-revertive setting, and the orphan setting on a delete.
func TestSpecIntentSource(t *testing.T) {
	revertive := false
	cfg := &Config{}
	cfg.Name, cfg.Namespace = "cfg1", "default"
	cfg.Spec.Priority = 10
	cfg.Spec.Revertive = &revertive
	cfg.Spec.Lifecycle = &Lifecycle{DeletionPolicy: DeletionOrphan}
	cfg.Spec.Config = testIntentSource().Blobs

	src := SpecIntentSource(cfg)
	if src.Name != GetGVKNSN(cfg) || src.Priority != 10 || src.Revertive || !src.Orphan || len(src.Blobs) != 1 {
		t.Fatalf("source = %+v", src)
	}
	apply, err := BuildIntent(IntentApply, src)
	if err != nil || !apply.GetNonRevertive() {
		t.Fatalf("apply: nonRevertive %v, err %v; want true", apply.GetNonRevertive(), err)
	}
}

func TestBuildIntentBadPath(t *testing.T) {
	src := testIntentSource()
	src.SensitivePaths = []string{"/a]b"}
	if _, err := BuildIntent(IntentApply, src); err == nil {
		t.Fatal("want an error for a bad sensitive path")
	}
	src = testIntentSource()
	src.Blobs[0].Path = "/a]b"
	if _, err := BuildIntent(IntentApply, src); err == nil {
		t.Fatal("want an error for a bad blob path")
	}
}