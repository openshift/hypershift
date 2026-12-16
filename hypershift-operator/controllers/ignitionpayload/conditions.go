package ignitionpayload

import (
	"context"
	"errors"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/statuspatching"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func setPayloadGenerated(cr *hyperv1.IgnitionPayload, observedGen int64) {
	apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type: hyperv1.IgnitionPayloadPayloadGeneratedCondition, Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason,
		Message: "payload generated for the current config", ObservedGeneration: observedGen,
	})
}

// generationError is a failure to generate the payload for the processed spec, recorded as
// PayloadGenerated=False with reason.
type generationError struct {
	reason string
	err    error
}

func (e *generationError) Error() string { return e.err.Error() }
func (e *generationError) Unwrap() error { return e.err }

func generationFailure(reason string, err error) *generationError {
	return &generationError{reason: reason, err: err}
}

// invalidConfigFailure is a validation failure of the referenced config. Unlike every other
// generation failure it returns no error, so it does not trigger a retry: retrying the same invalid
// input cannot succeed. The fix (a spec change, or an edit to a referenced ConfigMap) triggers its
// own reconcile.
func invalidConfigFailure(err error) *generationError {
	return generationFailure(hyperv1.IgnitionPayloadInvalidConfigReason, err)
}

// recordGenerationFailure records PayloadGenerated=False for the processed spec generation (see
// "Observed generation" in the package doc) and returns the error to retry, if any. status.current
// is left untouched and stays servable.
func (r *Reconciler) recordGenerationFailure(ctx context.Context, rec *generatorReconcile, failure *generationError) error {
	patchErr := statuspatching.PatchStatusCondition(ctx, r.Client, rec.cr, &rec.cr.Status.Conditions, metav1.Condition{
		Type:               hyperv1.IgnitionPayloadPayloadGeneratedCondition,
		Status:             metav1.ConditionFalse,
		Reason:             failure.reason,
		Message:            truncatedConditionMessage(failure),
		ObservedGeneration: rec.observedGen,
	})
	switch {
	case failure.reason == hyperv1.IgnitionPayloadInvalidConfigReason:
		return patchErr
	case patchErr != nil:
		return errors.Join(failure.err, patchErr)
	default:
		return failure.err
	}
}

// maxConditionMessageLength bounds a PayloadGenerated failure message, well below the API's 32768
// character limit for a condition message: a render failure can carry a subprocess's full output,
// and a message over the limit would make the API reject the patch, leaving the failure — and the
// spec generation it was processed for — unacknowledged.
const maxConditionMessageLength = 4096

// truncatedConditionMessage returns err's text bounded to maxConditionMessageLength characters. The
// reconcile still returns the full error, so the controller logs it in full.
func truncatedConditionMessage(err error) string {
	const suffix = "... (truncated; see the ignition-payload-controller logs for the full error)"
	msg := []rune(err.Error())
	if len(msg) <= maxConditionMessageLength {
		return string(msg)
	}
	return string(msg[:maxConditionMessageLength-len([]rune(suffix))]) + suffix
}
