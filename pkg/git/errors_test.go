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

package git

import (
	"context"
	"errors"
	"fmt"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	sdcerrors "github.com/sdcio/config-server/pkg/errors"
	"github.com/sdcio/config-server/pkg/git/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var errNetwork = errors.New("dial tcp 10.0.0.1:443: connect: connection refused")

func isUnrecoverable(err error) bool {
	var u *sdcerrors.UnrecoverableError
	return errors.As(err, &u)
}

func TestIsAuthError(t *testing.T) {
	tests := map[string]struct {
		err  error
		want bool
	}{
		"nil":                     {err: nil, want: false},
		"authentication required": {err: transport.ErrAuthenticationRequired, want: true},
		"authorization failed":    {err: transport.ErrAuthorizationFailed, want: true},
		"wrapped auth error":      {err: fmt.Errorf("clone: %w", transport.ErrAuthenticationRequired), want: true},
		"network error":           {err: errNetwork, want: false},
		"repository not found":    {err: transport.ErrRepositoryNotFound, want: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, isAuthError(tc.err))
		})
	}
}

func TestClassifyGitError(t *testing.T) {
	tests := map[string]struct {
		err             error
		wantNil         bool
		wantUnrecovered bool
	}{
		"nil stays nil": {
			err:     nil,
			wantNil: true,
		},
		"network error stays retryable": {
			err: errNetwork,
		},
		"already up to date is passed through for the caller": {
			err: gogit.NoErrAlreadyUpToDate,
		},
		"repository not found is unrecoverable": {
			err:             transport.ErrRepositoryNotFound,
			wantUnrecovered: true,
		},
		"wrapped repository not found is unrecoverable": {
			err:             fmt.Errorf("list remote: %w", transport.ErrRepositoryNotFound),
			wantUnrecovered: true,
		},
		"empty remote repository is unrecoverable": {
			err:             transport.ErrEmptyRemoteRepository,
			wantUnrecovered: true,
		},
		"reference not found is unrecoverable": {
			err:             plumbing.ErrReferenceNotFound,
			wantUnrecovered: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := classifyGitError(tc.err)
			if tc.wantNil {
				assert.NoError(t, got)
				return
			}
			require.Error(t, got)
			assert.Equal(t, tc.wantUnrecovered, isUnrecoverable(got))
			// the original error must stay reachable for errors.Is checks by
			// callers (e.g. NoErrAlreadyUpToDate)
			assert.ErrorIs(t, got, tc.err)
		})
	}
}

func TestGitOpError(t *testing.T) {
	t.Run("retryable error stays retryable", func(t *testing.T) {
		got := gitOpError("cannot perform fetch", errNetwork)
		require.Error(t, got)
		assert.False(t, isUnrecoverable(got))
		assert.ErrorIs(t, got, errNetwork)
		assert.Contains(t, got.Error(), "cannot perform fetch")
	})

	t.Run("unrecoverable error stays unrecoverable", func(t *testing.T) {
		in := classifyGitError(transport.ErrRepositoryNotFound)
		got := gitOpError("cannot get default branch", in)
		require.Error(t, got)
		assert.True(t, isUnrecoverable(got))
		assert.ErrorIs(t, got, transport.ErrRepositoryNotFound)
		assert.Contains(t, got.Error(), "cannot get default branch")
	})
}

// fakeResolver returns the queued results in order and counts the calls.
type fakeResolver struct {
	results []resolveResult
	calls   int
}

type resolveResult struct {
	cred auth.Credential
	err  error
}

func (f *fakeResolver) ResolveCredential(_ context.Context, _ types.NamespacedName) (auth.Credential, error) {
	i := f.calls
	f.calls++
	if i >= len(f.results) {
		i = len(f.results) - 1
	}
	return f.results[i].cred, f.results[i].err
}

type fakeCredential struct{}

func (fakeCredential) Valid() bool { return true }
func (fakeCredential) ToAuthMethod() transport.AuthMethod {
	return &githttp.BasicAuth{Username: "user", Password: "pass"}
}

var testSecret = types.NamespacedName{Namespace: "default", Name: "git-cred"}

func secretNotFound() error {
	// same shape as secretResolver.ResolveCredential returns
	return fmt.Errorf("cannot resolve credentials in a secret %s: %w", testSecret.String(),
		k8serrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, testSecret.Name))
}

func TestDoGitWithAuth(t *testing.T) {
	ok := resolveResult{cred: fakeCredential{}}

	tests := map[string]struct {
		resolver        *fakeResolver
		opErrs          []error // error returned by the n-th op call
		wantErr         bool
		wantUnrecovered bool
		wantOpCalls     int
		wantResolves    int
	}{
		"success": {
			resolver:     &fakeResolver{results: []resolveResult{ok}},
			opErrs:       []error{nil},
			wantOpCalls:  1,
			wantResolves: 1,
		},
		"missing secret is retryable and op is not called": {
			resolver:     &fakeResolver{results: []resolveResult{{err: secretNotFound()}}},
			wantErr:      true,
			wantOpCalls:  0,
			wantResolves: 1,
		},
		"other resolver error is unrecoverable": {
			resolver:        &fakeResolver{results: []resolveResult{{err: errors.New("no resolver for secret with type Opaque")}}},
			wantErr:         true,
			wantUnrecovered: true,
			wantOpCalls:     0,
			wantResolves:    1,
		},
		"network error is retryable without refreshing credentials": {
			resolver:     &fakeResolver{results: []resolveResult{ok}},
			opErrs:       []error{errNetwork},
			wantErr:      true,
			wantOpCalls:  1,
			wantResolves: 1,
		},
		"auth failure refreshes credentials and succeeds": {
			resolver:     &fakeResolver{results: []resolveResult{ok, ok}},
			opErrs:       []error{transport.ErrAuthenticationRequired, nil},
			wantOpCalls:  2,
			wantResolves: 2,
		},
		"auth failure twice is unrecoverable": {
			resolver:        &fakeResolver{results: []resolveResult{ok, ok}},
			opErrs:          []error{transport.ErrAuthorizationFailed, transport.ErrAuthorizationFailed},
			wantErr:         true,
			wantUnrecovered: true,
			wantOpCalls:     2,
			wantResolves:    2,
		},
		"auth failure then network error stays retryable": {
			resolver:     &fakeResolver{results: []resolveResult{ok, ok}},
			opErrs:       []error{transport.ErrAuthenticationRequired, errNetwork},
			wantErr:      true,
			wantOpCalls:  2,
			wantResolves: 2,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewGoGit(nil, testSecret, tc.resolver)
			opCalls := 0
			err := g.doGitWithAuth(context.Background(), func(_ transport.AuthMethod) error {
				i := opCalls
				opCalls++
				return tc.opErrs[i]
			})
			if tc.wantErr {
				require.Error(t, err)
				assert.Equal(t, tc.wantUnrecovered, isUnrecoverable(err))
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantOpCalls, opCalls, "op calls")
			assert.Equal(t, tc.wantResolves, tc.resolver.calls, "credential resolves")
		})
	}
}

func TestDoGitWithAuthNoSecret(t *testing.T) {
	// no credentials configured: op runs with nil auth and the resolver is not used
	resolver := &fakeResolver{results: []resolveResult{{err: errors.New("must not be called")}}}
	g := NewGoGit(nil, types.NamespacedName{Namespace: "default"}, resolver)
	err := g.doGitWithAuth(context.Background(), func(a transport.AuthMethod) error {
		assert.Nil(t, a)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 0, resolver.calls)
}
