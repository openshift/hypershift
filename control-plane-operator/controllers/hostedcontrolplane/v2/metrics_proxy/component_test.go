package metricsproxy

import (
	"testing"

	. "github.com/onsi/gomega"
)

func TestNewComponent(t *testing.T) {
	t.Parallel()

	g := NewWithT(t)

	c := NewComponent("example.com")
	g.Expect(c).ToNot(BeNil())
	g.Expect(c.Name()).To(Equal(ComponentName))
}
