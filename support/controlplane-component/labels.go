package controlplanecomponent

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// ConditionMessageMaxLength is the metav1.Condition.Message
	// +kubebuilder:validation:MaxLength limit enforced by the API server on
	// status writes.
	ConditionMessageMaxLength = 32768
	// EventMessageMaxLength is the corev1.Event.Message limit (k8s:maxBytes=1024).
	// The event recorder path truncates to this value, so diagnostics written to
	// events must already fit.
	EventMessageMaxLength = 1024

	invalidUserLabelsMessagePrefix = "Ignoring invalid spec.labels: "
	invalidUserLabelsOmittedFormat = "; ... and %d more"
	invalidUserLabelsEllipsis      = "..."
)

var reservedControlPlaneLabelKeys = map[string]struct{}{
	"app":               {},
	"control-plane":     {},
	"name":              {},
	"k8s-app":           {},
	"olm.catalogSource": {},
	"infrastructure.openshift.io/cloud-controller-manager": {},
	"kubernetes.azure.com/pod-network-instance":            {},
	"hypershift.openshift.io/need-management-kas-access":   {},
	"hypershift.openshift.io/need-metrics-server-access":   {},
	"hypershift.openshift.io/control-plane-component":      {},
	"hypershift.openshift.io/request-serving-component":    {},
	"hypershift.openshift.io/hosted-control-plane":         {},
	"hypershift.openshift.io/managed-by":                   {},
}

func isReservedLabelKey(key string) bool {
	_, reserved := reservedControlPlaneLabelKeys[key]
	return reserved
}

// FilterUserLabels removes labels that cannot be safely propagated to control-plane workloads.
// Reserved keys are operator-owned, and invalid keys or values would prevent the target Pod from being created.
func FilterUserLabels(labels map[string]string) (map[string]string, []string) {
	if labels == nil {
		return nil, nil
	}

	filtered := make(map[string]string, len(labels))
	var warnings []string
	for key, value := range labels {
		switch {
		case isReservedLabelKey(key):
			warnings = append(warnings, fmt.Sprintf("label %q is reserved for HyperShift control-plane use", key))
		case len(validation.IsQualifiedName(key)) > 0:
			warnings = append(warnings, fmt.Sprintf("label %q has an invalid key: %s", key, strings.Join(validation.IsQualifiedName(key), ", ")))
		case len(validation.IsValidLabelValue(value)) > 0:
			warnings = append(warnings, fmt.Sprintf("label %q has an invalid value: %s", key, strings.Join(validation.IsValidLabelValue(value), ", ")))
		default:
			filtered[key] = value
		}
	}
	sort.Strings(warnings)
	return filtered, warnings
}

// InvalidUserLabelsMessage renders FilterUserLabels warnings into a diagnostic
// that never exceeds maxLen bytes, so writing it to a length-limited field
// (metav1.Condition.Message or a corev1.Event message) cannot be rejected by
// the API server and stall reconciliation.
//
// Warnings that do not fit are dropped as whole entries and replaced with a
// count; when a single warning cannot fit even alone, it is truncated so the
// offending label key is still visible. FilterUserLabels quotes keys and values
// with %q, so the input is ASCII and byte slicing cannot split a multi-byte
// character.
func InvalidUserLabelsMessage(warnings []string, maxLen int) string {
	if len(warnings) == 0 {
		return ""
	}

	if maxLen <= len(invalidUserLabelsMessagePrefix) {
		return truncateASCII(invalidUserLabelsMessagePrefix, maxLen)
	}

	// Fast path: the complete diagnostic fits.
	prefix := invalidUserLabelsMessagePrefix
	full := prefix + strings.Join(warnings, "; ")
	if len(full) <= maxLen {
		return full
	}

	// Reserve space for the longest possible omission suffix before selecting
	// entries, so the final message cannot exceed maxLen.
	maxSuffix := fmt.Sprintf(invalidUserLabelsOmittedFormat, len(warnings))
	bodyBudget := maxLen - len(prefix) - len(maxSuffix)
	if bodyBudget > 0 {
		var body strings.Builder
		included := 0
		for _, warning := range warnings {
			separator := ""
			if included > 0 {
				separator = "; "
			}
			if body.Len()+len(separator)+len(warning) > bodyBudget {
				break
			}
			body.WriteString(separator)
			body.WriteString(warning)
			included++
		}
		if included > 0 {
			// The actual suffix is shorter than or equal to the reserved maximum.
			return prefix + body.String() + fmt.Sprintf(invalidUserLabelsOmittedFormat, len(warnings)-included)
		}
	}

	// No whole entry fits: keep the start of the first warning so the diagnostic
	// still identifies the offending label.
	return prefix + truncateASCII(strings.Join(warnings, "; "), maxLen-len(prefix))
}

// truncateASCII returns at most maxLen bytes of s, marking truncation with an
// ellipsis. Callers pass ASCII input, so slicing cannot split a multi-byte
// character.
func truncateASCII(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= len(invalidUserLabelsEllipsis) {
		return s[:maxLen]
	}
	return s[:maxLen-len(invalidUserLabelsEllipsis)] + invalidUserLabelsEllipsis
}
