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

package targetmanager

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// transactionWarnings joins the global warnings and the warnings of every
// intent of rsp, named after their intent, into one message.
func transactionWarnings(rsp *sdcpb.TransactionSetResponse) string {
	var warnings []string
	for _, warning := range rsp.GetWarnings() {
		warnings = append(warnings, fmt.Sprintf("global warning: %q", warning))
	}
	for _, name := range slices.Sorted(maps.Keys(rsp.GetIntents())) {
		for _, warning := range rsp.GetIntents()[name].GetWarnings() {
			warnings = append(warnings, fmt.Sprintf("intent %q warning: %q", name, warning))
		}
	}
	return strings.Join(warnings, "; ")
}

// requestError is the TransactionError of a TransactionSet that answered
// with an error instead of a response: nothing was attempted, and it is
// recoverable when its gRPC code is transient.
func requestError(err error) error {
	return NewTransactionError(fmt.Errorf("transaction error: %w", err), isRecoverableTransactionError(err))
}

// ErrTargetNotConnected: the dataserver rejected the transaction because it
// needs the device, which is not connected. The transaction is all or
// nothing, so none of it was committed. Not a failure of the configs: the
// transaction is sent again once the device is connected.
var ErrTargetNotConnected = errors.New("target not connected")

// isTargetNotConnectedError reports whether a data-server transaction error
// is the dataserver's ErrNotConnected, which it sends as codes.Unavailable
// with "not connected" in the message. The message is checked as well: a
// dataserver that is itself unreachable is also Unavailable, and that one
// stays a regular recoverable error.
//
// TODO: matching the message couples this to the wording of the
// dataserver's ErrNotConnected; switch to a structured error detail once the
// dataserver sends one.
func isTargetNotConnectedError(err error) bool {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.Unavailable {
		return false
	}
	return strings.Contains(strings.ToLower(st.Message()), "not connected")
}

// targetNotConnectedError wraps the dataserver's not connected error as
// ErrTargetNotConnected, keeping its message (which carries the connection
// details) without the gRPC status prefix.
func targetNotConnectedError(err error) error {
	return fmt.Errorf("%w: %s", ErrTargetNotConnected, status.Convert(err).Message())
}

// isRecoverableTransactionError reports whether a data-server transaction error
// is transient and worth retrying, based on its gRPC status code.
func isRecoverableTransactionError(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.Aborted, codes.ResourceExhausted, codes.Unavailable, codes.DeadlineExceeded:
		return true
	default:
		return false
	}
}