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
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/henderiw/logger/log"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"
)

// processTransactionResponse returns the warnings as a string and aggregates the errors in a single error and classifies them
// as recoverable or non recoverable.
func processTransactionResponse(ctx context.Context, rsp *sdcpb.TransactionSetResponse, rsperr error) (string, error) {
	log := log.FromContext(ctx)
	var errs error
	var collectedWarnings []string
	var recoverable bool
	if rsperr != nil {
		errs = errors.Join(errs, fmt.Errorf("error: %s", rsperr.Error()))
		recoverable = isRecoverableTransactionError(rsperr)
	}
	if rsp != nil {
		for _, warning := range rsp.Warnings {
			collectedWarnings = append(collectedWarnings, fmt.Sprintf("global warning: %q", warning))
		}
		for key, intent := range rsp.Intents {
			for _, intentError := range intent.Errors {
				errs = errors.Join(errs, fmt.Errorf("intent %q error: %q", key, intentError))
			}
			for _, intentWarning := range intent.Warnings {
				collectedWarnings = append(collectedWarnings, fmt.Sprintf("intent %q warning: %q", key, intentWarning))
			}
		}
	}
	var err error
	var msg string
	if errs != nil {
		err = NewTransactionError(errs, recoverable)
	}
	if len(collectedWarnings) > 0 {
		msg = strings.Join(collectedWarnings, "; ")
	}
	log.Debug("transaction response", "rsp", prototext.Format(rsp), "msg", msg, "error", err)
	return msg, err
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