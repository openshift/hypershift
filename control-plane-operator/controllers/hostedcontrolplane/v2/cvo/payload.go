package cvo

import (
	"strings"

	"github.com/openshift/hypershift/support/podspec"

	corev1 "k8s.io/api/core/v1"
)

const preparePayloadPrefix = "set -e\n"

// PayloadFilter is a shell fragment that filters the local copy used by both
// bootstrap and CVO.
type PayloadFilter string

func (f PayloadFilter) apply(script string) string {
	if f == "" {
		return script
	}
	return preparePayloadPrefix + script + f.suffix()
}

func (f PayloadFilter) suffix() string {
	return "\n" + string(f)
}

// Matches verifies the script that an existing revision runs rather than a
// separate marker. Callers must explicitly accept any older compatible filter.
func (f PayloadFilter) Matches(spec *corev1.PodSpec) bool {
	if f == "" {
		return false
	}
	prepare := podspec.FindContainer("prepare-payload", spec.InitContainers)
	return prepare != nil && len(prepare.Args) == 2 && prepare.Args[0] == "-c" &&
		strings.HasPrefix(prepare.Args[1], preparePayloadPrefix) &&
		strings.HasSuffix(prepare.Args[1], f.suffix())
}
