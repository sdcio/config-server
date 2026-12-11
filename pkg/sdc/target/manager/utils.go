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

	dsclient "github.com/sdcio/config-server/pkg/sdc/dataserver/client"
)

// transactionWarnings joins the global warnings and the warnings of every
// intent of res, named after their intent, into one message.
func transactionWarnings(res dsclient.TransactionResult) string {
	var warnings []string
	for _, warning := range res.Warnings {
		warnings = append(warnings, fmt.Sprintf("global warning: %q", warning))
	}
	for _, name := range slices.Sorted(maps.Keys(res.Intents)) {
		for _, warning := range res.Intents[name].Warnings {
			warnings = append(warnings, fmt.Sprintf("intent %q warning: %q", name, warning))
		}
	}
	return strings.Join(warnings, "; ")
}

// requestError is the TransactionError of a TransactionSet that answered
// with an error instead of a response: nothing was attempted.
func requestError(err error, recoverable bool) error {
	return NewTransactionError(fmt.Errorf("transaction error: %w", err), recoverable)
}

// ErrTargetNotConnected: the dataserver rejected the transaction because it
// needs the device, which is not connected. The transaction is all or
// nothing, so none of it was committed. Not a failure of the configs: the
// transaction is sent again once the device is connected.
var ErrTargetNotConnected = errors.New("target not connected")

// targetNotConnectedError wraps the dataserver's not connected details as
// ErrTargetNotConnected.
func targetNotConnectedError(details string) error {
	return fmt.Errorf("%w: %s", ErrTargetNotConnected, details)
}
