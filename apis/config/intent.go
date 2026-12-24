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
	"fmt"

	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
)

// Every TransactionIntent config-server sends for a Config is built by
// BuildIntent: the transaction, recovery, dry-run and clearing deviations.
// What a Config asks for (IntentSource) is kept apart from the kind of
// intent, so a field added to the intent lands in every kind at once.

// IntentKind is the kind of intent built for a Config.
type IntentKind int

const (
	// IntentApply sends what a Config asks for: a transaction or a dry-run.
	IntentApply IntentKind = iota
	// IntentReplay replays what was applied to a recreated datastore, on
	// recovery: an apply marked as previously applied.
	IntentReplay
	// IntentRevert sends what a Config asks for and reverts paths of the
	// device to it: clearing deviations.
	IntentRevert
	// IntentDelete removes the intent of a Config. It carries no config, so
	// no priority, revertive setting or sensitive paths.
	IntentDelete
)

// IntentSource is what a Config asks the data-server for.
type IntentSource struct {
	// Name is the intent name: GetGVKNSN of the Config.
	Name      string
	Priority  int32
	Revertive bool
	// Orphan keeps the configuration on the device when the intent is
	// deleted (IntentDelete).
	Orphan bool
	// Blobs are the config: from the spec, or the resolved one of a Config
	// with vars.
	Blobs []ConfigBlob
	// SensitivePaths are the keyless paths of the leaves that came from a
	// variable; the data-server redacts them northbound.
	SensitivePaths []string
	// RevertPaths are the device paths to revert (IntentRevert).
	RevertPaths []*sdcpb.Path
}

// SpecIntentSource is what cfg asks for from its spec. A Config with vars is
// sent from its SensitiveConfig instead, whose blobs and sensitive paths
// replace these.
func SpecIntentSource(cfg *Config) IntentSource {
	return IntentSource{
		Name:      GetGVKNSN(cfg),
		Priority:  cfg.Spec.Priority,
		Revertive: cfg.IsRevertive(),
		Orphan:    cfg.Orphan(),
		Blobs:     cfg.Spec.Config,
	}
}

// BuildIntent builds the intent of kind for src.
func BuildIntent(kind IntentKind, src IntentSource) (*sdcpb.TransactionIntent, error) {
	intent := &sdcpb.TransactionIntent{Intent: src.Name}
	if kind == IntentDelete {
		intent.Delete = true
		// a Config that never reached the datastore is still deleted
		intent.DeleteIgnoreNoExist = true
		intent.Orphan = src.Orphan
		return intent, nil
	}

	update, err := intentUpdates(src.Blobs)
	if err != nil {
		return nil, fmt.Errorf("intent %s: %w", src.Name, err)
	}
	paths, err := parsePaths(src.SensitivePaths)
	if err != nil {
		return nil, fmt.Errorf("intent %s: %w", src.Name, err)
	}
	intent.Priority = src.Priority
	intent.Update = update
	intent.NonRevertive = !src.Revertive
	intent.SensitivePaths = paths
	switch kind {
	case IntentReplay:
		intent.PreviouslyApplied = true
	case IntentRevert:
		intent.RevertPaths = src.RevertPaths
	}
	return intent, nil
}

// intentUpdates turns blobs into the updates of an intent.
func intentUpdates(blobs []ConfigBlob) ([]*sdcpb.Update, error) {
	update := make([]*sdcpb.Update, 0, len(blobs))
	for _, blob := range blobs {
		path, err := sdcpb.ParsePath(blob.Path)
		if err != nil {
			return nil, fmt.Errorf("path %q: %w", blob.Path, err)
		}
		update = append(update, &sdcpb.Update{
			Path:  path,
			Value: &sdcpb.TypedValue{Value: &sdcpb.TypedValue_JsonVal{JsonVal: blob.Value.Raw}},
		})
	}
	return update, nil
}

// parsePaths parses keyless sensitive paths.
func parsePaths(paths []string) ([]*sdcpb.Path, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out := make([]*sdcpb.Path, 0, len(paths))
	for _, p := range paths {
		path, err := sdcpb.ParsePath(p)
		if err != nil {
			return nil, fmt.Errorf("sensitive path %q: %w", p, err)
		}
		out = append(out, path)
	}
	return out, nil
}
