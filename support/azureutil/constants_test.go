package azureutil

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

func TestPollUntilDoneOptions(t *testing.T) {
	t.Parallel()

	t.Run("When PollUntilDoneOptions is called, it should configure the 5s PollFrequency", func(t *testing.T) {
		t.Parallel()
		g := NewGomegaWithT(t)

		g.Expect(PollFrequency).To(Equal(5 * time.Second))

		opts := PollUntilDoneOptions()
		g.Expect(opts).ToNot(BeNil())
		g.Expect(opts.Frequency).To(Equal(PollFrequency))
	})
}
