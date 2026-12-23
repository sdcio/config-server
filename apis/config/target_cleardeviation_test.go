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
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sdcio/sdc-protos/sdcpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/types"
)

func TestResolveClearDeviationConfig(t *testing.T) {
	cfg := &Config{}
	cfg.Name = "intent1-srl-srl1"

	configs := map[string]*Config{cfg.Name: cfg}
	targetKey := types.NamespacedName{Namespace: "default", Name: "srl1"}

	cases := map[string]struct {
		input        string
		wantCfg      *Config
		wantErrMatch string
	}{
		"exact match by config name":     {"intent1-srl-srl1", cfg, ""},
		"match via deviation prefix":     {"config-intent1-srl-srl1", cfg, ""},
		"unknown name":                   {"missing", nil, "not found"},
		"unknown after prefix strip":     {"config-missing", nil, "not found"},
		"target-typed deviation rejects": {"target-srl1", nil, "target-scoped"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := resolveClearDeviationConfig(tc.input, configs, targetKey)
			if tc.wantErrMatch != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrMatch) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErrMatch, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantCfg {
				t.Fatalf("got %v, want %v", got, tc.wantCfg)
			}
		})
	}
}

func TestRetryClearDeviationTx(t *testing.T) {
	t.Run("succeeds without retry", func(t *testing.T) {
		calls := 0
		rsp, err := retryClearDeviationTx(context.Background(), 4, time.Millisecond, func() (*sdcpb.TransactionSetResponse, error) {
			calls++
			return &sdcpb.TransactionSetResponse{}, nil
		})
		if err != nil || rsp == nil {
			t.Fatalf("got rsp=%v err=%v, want success", rsp, err)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (no retry needed)", calls)
		}
	})

	t.Run("retries recoverable error then succeeds", func(t *testing.T) {
		calls := 0
		rsp, err := retryClearDeviationTx(context.Background(), 4, time.Millisecond, func() (*sdcpb.TransactionSetResponse, error) {
			calls++
			if calls < 3 {
				return nil, status.Error(codes.Aborted, "transaction ongoing")
			}
			return &sdcpb.TransactionSetResponse{}, nil
		})
		if err != nil || rsp == nil {
			t.Fatalf("got rsp=%v err=%v, want eventual success", rsp, err)
		}
		if calls != 3 {
			t.Errorf("calls = %d, want 3", calls)
		}
	})

	t.Run("stops immediately on non-recoverable error", func(t *testing.T) {
		calls := 0
		_, err := retryClearDeviationTx(context.Background(), 4, time.Millisecond, func() (*sdcpb.TransactionSetResponse, error) {
			calls++
			return nil, status.Error(codes.FailedPrecondition, "invalid")
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (should not retry non-recoverable error)", calls)
		}
	})

	t.Run("gives up after maxAttempts on persistent recoverable error", func(t *testing.T) {
		calls := 0
		_, err := retryClearDeviationTx(context.Background(), 3, time.Millisecond, func() (*sdcpb.TransactionSetResponse, error) {
			calls++
			return nil, status.Error(codes.Aborted, "transaction ongoing")
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if calls != 3 {
			t.Errorf("calls = %d, want 3 (maxAttempts)", calls)
		}
	})

	t.Run("aborts retries when context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		_, err := retryClearDeviationTx(ctx, 5, 50*time.Millisecond, func() (*sdcpb.TransactionSetResponse, error) {
			calls++
			if calls == 1 {
				cancel()
			}
			return nil, status.Error(codes.Aborted, "transaction ongoing")
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (should stop after context cancellation)", calls)
		}
	})
}

func nonRevertiveConfig(name string) *Config {
	revertive := false
	cfg := &Config{}
	cfg.Name, cfg.Namespace = name, "default"
	cfg.Spec.Priority = 10
	cfg.Spec.Revertive = &revertive
	return cfg
}

// A rejected entry is reported at its own index in spec.config, not at its
// position among the rejected ones; and a Config listed twice (by its name
// and by its Deviation name) is rejected.
func TestBuildClearDeviationTxRequestReportsEntryIndex(t *testing.T) {
	configs := map[string]*Config{"good": nonRevertiveConfig("good")}
	targetKey := types.NamespacedName{Namespace: "default", Name: "srl1"}
	path := []string{"/interface[name=ethernet-1/1]/description"}

	_, _, rejected := buildClearDeviationTxRequest(targetKey, &TargetClearDeviationSpec{Config: []TargetClearDeviationConfig{
		{Name: "good", Paths: path},
		{Name: "missing", Paths: path},
		{Name: "config-good", Paths: path},
	}}, configs)
	errs := validationErrorsToFieldErrors(rejected)
	if len(errs) != 2 {
		t.Fatalf("errors = %v, want two", errs)
	}
	if errs[0].Field != "spec.config[1].name" || !strings.Contains(errs[0].Detail, "not found") {
		t.Errorf("first error = %s: %s, want spec.config[1].name not found", errs[0].Field, errs[0].Detail)
	}
	if errs[1].Field != "spec.config[2].name" || !strings.Contains(errs[1].Detail, "already listed as spec.config[0]") {
		t.Errorf("second error = %s: %s, want spec.config[2].name listed twice", errs[1].Field, errs[1].Detail)
	}
}

// Clearing by Deviation name gives one result, under the name it was asked
// with.
func TestBuildClearDeviationStatusByDeviationName(t *testing.T) {
	configs := map[string]*Config{"good": nonRevertiveConfig("good")}
	targetKey := types.NamespacedName{Namespace: "default", Name: "srl1"}
	spec := &TargetClearDeviationSpec{Config: []TargetClearDeviationConfig{
		{Name: "config-good", Paths: []string{"/interface[name=ethernet-1/1]/description"}},
	}}
	req, intentKeys, rejected := buildClearDeviationTxRequest(targetKey, spec, configs)
	if len(rejected) != 0 || len(req.GetIntents()) != 1 {
		t.Fatalf("rejected %v, intents %d", rejected, len(req.GetIntents()))
	}

	status := buildClearDeviationStatus(spec.Config, intentKeys, &sdcpb.TransactionSetResponse{
		Intents: map[string]*sdcpb.TransactionSetResponseIntent{
			"default.good": {Status: sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_SUCCESS},
		},
	}, nil)
	if len(status.Results) != 1 {
		t.Fatalf("results = %+v, want one", status.Results)
	}
	if got := status.Results[0]; got.Name != "config-good" || !got.Success {
		t.Fatalf("result = %+v, want config-good, success", got)
	}
}
