package reconcilers

import (
	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
)

// RecordEvent records a literal message, truncating it to the Event note's
// limit (condv1.MaxEventMessageBytes). Condition messages may be longer.
func RecordEvent(recorder events.EventRecorder, regarding runtime.Object, eventType, reason, message string) {
	message = condv1.TruncateMessage(message, condv1.MaxEventMessageBytes)
	recorder.Eventf(regarding, nil, eventType, reason, "Reconcile", "%s", message)
}
