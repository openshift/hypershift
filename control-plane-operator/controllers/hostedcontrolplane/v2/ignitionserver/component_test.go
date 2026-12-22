package ignitionserver

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/support/releaseinfo"

	"go.uber.org/mock/gomock"
)

func TestNewComponent(t *testing.T) {
	t.Parallel()

	g := NewWithT(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockRelease := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(ctrl)
	c := NewComponent(mockRelease, "example.com")

	g.Expect(c).ToNot(BeNil())
	g.Expect(c.Name()).To(Equal(ComponentName))
}

func TestNewServerComponent(t *testing.T) {
	t.Parallel()

	g := NewWithT(t)

	c := NewServerComponent("test-image:latest", "example.com")

	g.Expect(c).ToNot(BeNil())
	g.Expect(c.Name()).To(Equal(ComponentName))
}

func TestNewGeneratorComponent(t *testing.T) {
	t.Parallel()

	g := NewWithT(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockRelease := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(ctrl)
	c := NewGeneratorComponent("test-image:latest", mockRelease)

	g.Expect(c).ToNot(BeNil())
	g.Expect(c.Name()).To(Equal(GeneratorComponentName))
}
