//go:build hcpsim

package hcp

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/onsi/ginkgo/v2/types"
)

func TestScenarioLabelFilter(t *testing.T) {
	tests := []struct {
		name      string
		lane      string
		requested string
		labels    []string
		want      bool
		wantError bool
	}{
		{name: "When the runner defaults to base, it should exclude workers", labels: []string{"workers"}},
		{name: "When the base filter mentions workers, it should still exclude them", lane: "base", requested: "workers || hosted-mirrors", labels: []string{"workers", "hosted-mirrors"}},
		{name: "When the base filter matches hosted mirrors, it should retain base specs", lane: "base", requested: "workers || hosted-mirrors", labels: []string{"hosted-mirrors"}, want: true},
		{name: "When a worker filter uses OR, it should still exclude base specs", lane: "workers", requested: "hosted-mirrors || management-mirrors", labels: []string{"hosted-mirrors"}},
		{name: "When the worker spec matches the requested filter, it should run", lane: "workers", requested: "hosted-mirrors && !management-mirrors", labels: []string{"workers", "hosted-mirrors"}, want: true},
		{name: "When the runner defaults to base, it should exclude AWS Emulator specs", labels: []string{"aws-emulator"}},
		{name: "When an AWS Emulator spec also uses workers, it should stay out of the worker lane", lane: "workers", labels: []string{"aws-emulator", "workers"}},
		{name: "When the AWS filter uses OR, it should still exclude base specs", lane: "aws", requested: "aws-emulator || hosted-mirrors", labels: []string{"hosted-mirrors"}},
		{name: "When a spec requires both optional profiles, it should stay out of the standalone AWS lane", lane: "aws", labels: []string{"aws-emulator", "workers"}},
		{name: "When the AWS lane selects an AWS Emulator spec, it should run", lane: "aws", labels: []string{"aws-emulator"}, want: true},
		{name: "When the lane is unknown, it should report a configuration error", lane: "typo", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			expression, err := scenarioLabelFilter(tt.lane, tt.requested)
			if tt.wantError {
				g.Expect(err).To(MatchError(ContainSubstring("unknown HCP_SIM_LANE")))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			filter, err := types.ParseLabelFilter(expression)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(filter(tt.labels)).To(Equal(tt.want), "filter: %q", expression)
		})
	}
}
