package globalconfig

import (
	"context"
	"testing"

	"github.com/openshift/hypershift/support/api"

	configv1 "github.com/openshift/api/config/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReadObservedConfig(t *testing.T) {
	tests := []struct {
		name          string
		includeImages bool
	}{
		{name: "when all observed configs are present", includeImages: true},
		{name: "when image observed config is absent", includeImages: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			namespace := "test-namespace"
			build := BuildConfig()
			project := ProjectConfig()
			image := ImageConfig()
			image.Status.ImageStreamImportMode = configv1.ImportModePreserveOriginal

			observedBuild := ObservedBuildConfig(namespace)
			if err := ReconcileObservedConfig(observedBuild, build); err != nil {
				t.Fatal(err)
			}
			observedProject := ObservedProjectConfig(namespace)
			if err := ReconcileObservedConfig(observedProject, project); err != nil {
				t.Fatal(err)
			}
			objects := []client.Object{observedBuild, observedProject}
			if test.includeImages {
				observedImage := ObservedImageConfig(namespace)
				if err := ReconcileObservedConfig(observedImage, image); err != nil {
					t.Fatal(err)
				}
				objects = append(objects, observedImage)
			}

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).Build()
			observedConfig := &ObservedConfig{}
			if err := ReadObservedConfig(context.Background(), fakeClient, observedConfig, namespace); err != nil {
				t.Fatal(err)
			}
			if observedConfig.Build == nil || observedConfig.Project == nil || observedConfig.Image == nil {
				t.Fatalf("observed config pointers must not be nil: %#v", observedConfig)
			}
			expectedMode := configv1.ImportModePreserveOriginal
			if !test.includeImages {
				expectedMode = ""
			}
			if observedConfig.Image.Status.ImageStreamImportMode != expectedMode {
				t.Fatalf("image import mode = %q, want %q", observedConfig.Image.Status.ImageStreamImportMode, expectedMode)
			}
		})
	}
}
