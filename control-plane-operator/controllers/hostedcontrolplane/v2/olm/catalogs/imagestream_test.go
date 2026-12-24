package catalogs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"

	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testCatalogsNamespace = "hcp-namespace"
	redhatOperatorsTag    = "redhat-operators"
	communityOperatorsTag = "community-operators"
	certifiedOperatorsTag = "certified-operators"
)

var catalogIndexRepositories = map[string]string{
	redhatOperatorsTag:    "registry.redhat.io/redhat/redhat-operator-index",
	communityOperatorsTag: "registry.redhat.io/redhat/community-operator-index",
	certifiedOperatorsTag: "registry.redhat.io/redhat/certified-operator-index",
}

// testTagEvent returns the n-th imported image of a catalog tag.
func testTagEvent(tag string, n int) imagev1.TagEvent {
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(fmt.Appendf(nil, "%s-%d", tag, n)))
	return imagev1.TagEvent{
		Created:              metav1.NewTime(time.Date(2026, time.December, 1, 0, 0, n, 0, time.UTC)),
		DockerImageReference: catalogIndexRepositories[tag] + "@" + digest,
		Image:                digest,
		Generation:           int64(n),
	}
}

// testTagHistory returns a newest-first history of count imports for tag, as the API server keeps it.
func testTagHistory(tag string, count int, conditions ...imagev1.TagEventCondition) imagev1.NamedTagEventList {
	items := make([]imagev1.TagEvent, 0, count)
	for n := count; n > 0; n-- {
		items = append(items, testTagEvent(tag, n))
	}
	return imagev1.NamedTagEventList{Tag: tag, Items: items, Conditions: conditions}
}

func testImportFailedCondition() imagev1.TagEventCondition {
	return imagev1.TagEventCondition{
		Type:               imagev1.ImportSuccess,
		Status:             corev1.ConditionFalse,
		LastTransitionTime: metav1.NewTime(time.Date(2026, time.December, 2, 0, 0, 0, 0, time.UTC)),
		Reason:             "NotFound",
		Message:            "synthetic import failure",
		Generation:         2,
	}
}

func testCatalogsImageStream(tags ...imagev1.NamedTagEventList) *imagev1.ImageStream {
	imageStream := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Name:        catalogsImageStreamName,
			Namespace:   testCatalogsNamespace,
			Labels:      map[string]string{"hypershift.openshift.io/managed-by": "control-plane-operator"},
			Annotations: map[string]string{"hypershift.openshift.io/desired-state-hash": "0123abcd"},
		},
		Spec: imagev1.ImageStreamSpec{
			LookupPolicy: imagev1.ImageLookupPolicy{Local: true},
		},
	}
	for _, tag := range tags {
		imageStream.Spec.Tags = append(imageStream.Spec.Tags, imagev1.TagReference{
			Name:            tag.Tag,
			From:            &corev1.ObjectReference{Kind: "DockerImage", Name: catalogIndexRepositories[tag.Tag] + ":v4.21"},
			ReferencePolicy: imagev1.TagReferencePolicy{Type: imagev1.LocalTagReferencePolicy},
			ImportPolicy:    imagev1.TagImportPolicy{Scheduled: true, ImportMode: imagev1.ImportModePreserveOriginal},
		})
		imageStream.Status.Tags = append(imageStream.Status.Tags, tag)
	}
	return imageStream
}

func testCatalogsHCP(mutate func(*hyperv1.HostedControlPlane)) *hyperv1.HostedControlPlane {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: testCatalogsNamespace},
		Spec:       hyperv1.HostedControlPlaneSpec{OLMCatalogPlacement: hyperv1.ManagementOLMCatalogPlacement},
	}
	if mutate != nil {
		mutate(hcp)
	}
	return hcp
}

// imageStreamCalls records the ImageStream requests made through a testImageStreamClient.
type imageStreamCalls struct {
	sequence      []string
	gets          int
	statusWrites  int
	objectWrites  int
	statusPatches []recordedPatch
}

type recordedPatch struct {
	patchType types.PatchType
	data      []byte
}

// testImageStreamClient returns a fake client holding objs, and an intercepted client over it that
// records ImageStream requests, optionally failing them with getErr or patchErr. beforePatch runs
// before each ImageStream status patch reaches the fake client.
func testImageStreamClient(calls *imageStreamCalls, getErr, patchErr error, beforePatch func(ctx context.Context, c client.Client), objs ...client.Object) (client.WithWatch, client.WithWatch) {
	base := fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(&imagev1.ImageStream{}).WithObjects(objs...).Build()
	intercepted := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*imagev1.ImageStream); ok {
				calls.sequence = append(calls.sequence, "get")
				calls.gets++
				if getErr != nil {
					return getErr
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*imagev1.ImageStream); ok {
				calls.objectWrites++
			}
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*imagev1.ImageStream); ok {
				calls.objectWrites++
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*imagev1.ImageStream); ok {
				calls.sequence = append(calls.sequence, subResourceName+" update")
				calls.statusWrites++
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*imagev1.ImageStream); ok {
				calls.sequence = append(calls.sequence, subResourceName+" patch")
				calls.statusWrites++
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				calls.statusPatches = append(calls.statusPatches, recordedPatch{patchType: patch.Type(), data: data})
				if patchErr != nil {
					return patchErr
				}
				if beforePatch != nil {
					beforePatch(ctx, base)
				}
			}
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	})
	return base, intercepted
}

// expectBoundedHistory asserts that the stored ImageStream keeps its spec, metadata, tag order and
// conditions, and that each tag keeps the newest expectedItemCounts[tag] entries of original.
func expectBoundedHistory(g Gomega, stored, original *imagev1.ImageStream, expectedItemCounts map[string]int) {
	g.Expect(stored.Spec).To(BeComparableTo(original.Spec))
	g.Expect(stored.Labels).To(Equal(original.Labels))
	g.Expect(stored.Annotations).To(Equal(original.Annotations))
	g.Expect(stored.Status.Tags).To(HaveLen(len(original.Status.Tags)))
	for i, tag := range stored.Status.Tags {
		want := original.Status.Tags[i]
		g.Expect(tag.Tag).To(Equal(want.Tag))
		g.Expect(tag.Conditions).To(BeComparableTo(want.Conditions))
		g.Expect(expectedItemCounts).To(HaveKey(want.Tag))
		g.Expect(tag.Items).To(BeComparableTo(want.Items[:expectedItemCounts[want.Tag]]))
	}
}

// expectNarrowStatusPatch asserts that every recorded status patch is a strategic merge patch with a
// resourceVersion precondition that sends only the items of expectedTags, leaving other tags and all
// tag conditions to the server.
func expectNarrowStatusPatch(g Gomega, patches []recordedPatch, expectedTags []string) {
	g.Expect(patches).ToNot(BeEmpty())
	for _, p := range patches {
		g.Expect(p.patchType).To(Equal(types.StrategicMergePatchType))
		var body struct {
			Metadata map[string]any `json:"metadata"`
			Status   struct {
				Tags []map[string]any `json:"tags"`
			} `json:"status"`
		}
		g.Expect(json.Unmarshal(p.data, &body)).To(Succeed())
		g.Expect(body.Metadata).To(HaveKeyWithValue("resourceVersion", Not(BeEmpty())))
		var patchedTags []string
		for _, tag := range body.Status.Tags {
			g.Expect(tag).To(HaveLen(2), "a patched tag must only carry its name and items: %v", tag)
			g.Expect(tag).To(HaveKey("items"))
			g.Expect(tag).To(HaveKey("tag"))
			patchedTags = append(patchedTags, tag["tag"].(string))
		}
		g.Expect(patchedTags).To(Equal(expectedTags))
	}
}

func TestBoundImageStreamTagHistory(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                  string
		imageStream           *imagev1.ImageStream
		expectedTruncatedTags []string
		expectedItemCounts    map[string]int
	}{
		{
			name:                  "When a tag history exceeds the limit, it should keep the newest entries in order",
			imageStream:           testCatalogsImageStream(testTagHistory(redhatOperatorsTag, 7)),
			expectedTruncatedTags: []string{redhatOperatorsTag},
			expectedItemCounts:    map[string]int{redhatOperatorsTag: 5},
		},
		{
			name:               "When a tag history is at the limit, it should report no change",
			imageStream:        testCatalogsImageStream(testTagHistory(redhatOperatorsTag, 5)),
			expectedItemCounts: map[string]int{redhatOperatorsTag: 5},
		},
		{
			name:               "When tag histories are below the limit or empty, it should report no change",
			imageStream:        testCatalogsImageStream(testTagHistory(certifiedOperatorsTag, 0), testTagHistory(redhatOperatorsTag, 2)),
			expectedItemCounts: map[string]int{certifiedOperatorsTag: 0, redhatOperatorsTag: 2},
		},
		{
			name:               "When the status has no tags, it should report no change",
			imageStream:        testCatalogsImageStream(),
			expectedItemCounts: map[string]int{},
		},
		{
			name: "When several tags exist, it should bound only the tags over the limit and keep every tag condition",
			imageStream: testCatalogsImageStream(
				testTagHistory(certifiedOperatorsTag, 0, testImportFailedCondition()),
				testTagHistory(communityOperatorsTag, 8, testImportFailedCondition()),
				testTagHistory(redhatOperatorsTag, 3),
			),
			expectedTruncatedTags: []string{communityOperatorsTag},
			expectedItemCounts:    map[string]int{certifiedOperatorsTag: 0, communityOperatorsTag: 5, redhatOperatorsTag: 3},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			original := tc.imageStream.DeepCopy()
			g.Expect(boundImageStreamTagHistory(tc.imageStream)).To(Equal(tc.expectedTruncatedTags))
			expectBoundedHistory(g, tc.imageStream, original, tc.expectedItemCounts)
		})
	}
}

func TestCatalogOptions_ReconcileImageStreamTagHistory(t *testing.T) {
	t.Parallel()

	errSynthetic := errors.New("synthetic API failure")
	overLimit := func() *imagev1.ImageStream {
		return testCatalogsImageStream(testTagHistory(redhatOperatorsTag, 7))
	}
	beingDeleted := overLimit()
	beingDeleted.DeletionTimestamp = &metav1.Time{Time: time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)}
	beingDeleted.Finalizers = []string{"hypershift.openshift.io/test-finalizer"}

	testCases := []struct {
		name                     string
		disableImageStreamAccess bool
		mutateHCP                func(*hyperv1.HostedControlPlane)
		skipPredicate            bool
		imageStream              *imagev1.ImageStream
		getErr                   error
		patchErr                 error
		expectedErr              error
		expectGet                bool
		expectStatusWrite        bool
		expectedPatchedTags      []string
		expectedItemCounts       map[string]int
	}{
		{
			name:                "When a tag history exceeds the limit, it should patch status to keep the newest entries",
			imageStream:         overLimit(),
			expectGet:           true,
			expectStatusWrite:   true,
			expectedPatchedTags: []string{redhatOperatorsTag},
			expectedItemCounts:  map[string]int{redhatOperatorsTag: 5},
		},
		{
			name: "When several tags exist, it should bound only the tags over the limit and keep tag conditions",
			imageStream: testCatalogsImageStream(
				testTagHistory(certifiedOperatorsTag, 0, testImportFailedCondition()),
				testTagHistory(communityOperatorsTag, 8, testImportFailedCondition()),
				testTagHistory(redhatOperatorsTag, 3),
			),
			expectGet:           true,
			expectStatusWrite:   true,
			expectedPatchedTags: []string{communityOperatorsTag},
			expectedItemCounts:  map[string]int{certifiedOperatorsTag: 0, communityOperatorsTag: 5, redhatOperatorsTag: 3},
		},
		{
			name:               "When every tag history is at the limit, it should not write status",
			imageStream:        testCatalogsImageStream(testTagHistory(communityOperatorsTag, 5), testTagHistory(redhatOperatorsTag, 5)),
			expectGet:          true,
			expectedItemCounts: map[string]int{communityOperatorsTag: 5, redhatOperatorsTag: 5},
		},
		{
			name:               "When tag histories are below the limit, it should not write status",
			imageStream:        testCatalogsImageStream(testTagHistory(certifiedOperatorsTag, 0), testTagHistory(redhatOperatorsTag, 2)),
			expectGet:          true,
			expectedItemCounts: map[string]int{certifiedOperatorsTag: 0, redhatOperatorsTag: 2},
		},
		{
			name:      "When the ImageStream does not exist, it should return no error without writing",
			expectGet: true,
		},
		{
			name:               "When the ImageStream is being deleted, it should not write status",
			imageStream:        beingDeleted,
			expectGet:          true,
			expectedItemCounts: map[string]int{redhatOperatorsTag: 7},
		},
		{
			name:               "When reading the ImageStream fails, it should return the error",
			imageStream:        overLimit(),
			getErr:             errSynthetic,
			expectedErr:        errSynthetic,
			expectGet:          true,
			expectedItemCounts: map[string]int{redhatOperatorsTag: 7},
		},
		{
			name:                "When patching the ImageStream status fails, it should return the error",
			imageStream:         overLimit(),
			patchErr:            errSynthetic,
			expectedErr:         errSynthetic,
			expectGet:           true,
			expectStatusWrite:   true,
			expectedPatchedTags: []string{redhatOperatorsTag},
			expectedItemCounts:  map[string]int{redhatOperatorsTag: 7},
		},
		{
			name:               "When OLM catalogs are placed in the guest cluster, it should not access the ImageStream",
			mutateHCP:          func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.OLMCatalogPlacement = hyperv1.GuestOLMCatalogPlacement },
			imageStream:        overLimit(),
			expectedItemCounts: map[string]int{redhatOperatorsTag: 7},
		},
		{
			name: "When all default catalog sources are disabled, it should not access the ImageStream",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Configuration = &hyperv1.ClusterConfiguration{OperatorHub: &configv1.OperatorHubSpec{DisableAllDefaultSources: true}}
			},
			imageStream:        overLimit(),
			expectedItemCounts: map[string]int{redhatOperatorsTag: 7},
		},
		{
			name:                     "When the management cluster has no ImageStream capability, it should not access the ImageStream",
			disableImageStreamAccess: true,
			imageStream:              overLimit(),
			expectedItemCounts:       map[string]int{redhatOperatorsTag: 7},
		},
		{
			name: "When catalog images are overridden, it should not access the ImageStream",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Annotations = map[string]string{hyperv1.RedHatOperatorsCatalogImageAnnotation: catalogIndexRepositories[redhatOperatorsTag] + "@sha256:0123"}
			},
			imageStream:        overLimit(),
			expectedItemCounts: map[string]int{redhatOperatorsTag: 7},
		},
		{
			name:                "When SkipPredicate is set for a guest placement, it should still bound the history",
			mutateHCP:           func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.OLMCatalogPlacement = hyperv1.GuestOLMCatalogPlacement },
			skipPredicate:       true,
			imageStream:         overLimit(),
			expectGet:           true,
			expectStatusWrite:   true,
			expectedPatchedTags: []string{redhatOperatorsTag},
			expectedItemCounts:  map[string]int{redhatOperatorsTag: 5},
		},
		{
			name:          "When SkipPredicate is set and catalog images are overridden, it should not access the ImageStream",
			skipPredicate: true,
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Annotations = map[string]string{hyperv1.RedHatOperatorsCatalogImageAnnotation: catalogIndexRepositories[redhatOperatorsTag] + "@sha256:0123"}
			},
			imageStream:        overLimit(),
			expectedItemCounts: map[string]int{redhatOperatorsTag: 7},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			var objs []client.Object
			if tc.imageStream != nil {
				objs = append(objs, tc.imageStream.DeepCopy())
			}
			calls := &imageStreamCalls{}
			base, intercepted := testImageStreamClient(calls, tc.getErr, tc.patchErr, nil, objs...)
			cpContext := component.ControlPlaneContext{
				Context:       t.Context(),
				Client:        intercepted,
				HCP:           testCatalogsHCP(tc.mutateHCP),
				SkipPredicate: tc.skipPredicate,
			}
			options := &catalogOptions{capabilityImageStream: !tc.disableImageStreamAccess}

			err := options.reconcileImageStreamTagHistory(cpContext)
			if tc.expectedErr != nil {
				g.Expect(err).To(MatchError(tc.expectedErr))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			g.Expect(calls.gets > 0).To(Equal(tc.expectGet), "ImageStream read")
			g.Expect(calls.statusWrites > 0).To(Equal(tc.expectStatusWrite), "ImageStream status write")
			g.Expect(calls.sequence).ToNot(ContainElement("status update"), "status must be patched, not updated")
			g.Expect(calls.objectWrites).To(BeZero(), "only the status subresource may be written")
			if tc.expectStatusWrite {
				expectNarrowStatusPatch(g, calls.statusPatches, tc.expectedPatchedTags)
			}

			if tc.imageStream != nil {
				stored := &imagev1.ImageStream{}
				g.Expect(base.Get(t.Context(), client.ObjectKeyFromObject(tc.imageStream), stored)).To(Succeed())
				expectBoundedHistory(g, stored, tc.imageStream, tc.expectedItemCounts)
			}
		})
	}

	t.Run("When reading the ImageStream, it should use the name defined by the catalog asset", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		manifest, _, err := assets.LoadManifest(redhatOperatorsCatalogComponentName, "imagestream.yaml")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(manifest.GetName()).To(Equal(catalogsImageStreamName))
	})

	t.Run("When an import lands between the read and the status patch, it should return a conflict and keep the import", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		original := overLimit()
		newImport := testTagEvent(redhatOperatorsTag, 8)
		imported := false
		importConcurrently := func(ctx context.Context, c client.Client) {
			if imported {
				return
			}
			imported = true
			current := &imagev1.ImageStream{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(original), current)).To(Succeed())
			current.Status.Tags[0].Items = append([]imagev1.TagEvent{newImport}, current.Status.Tags[0].Items...)
			g.Expect(c.Status().Update(ctx, current)).To(Succeed())
		}
		calls := &imageStreamCalls{}
		base, intercepted := testImageStreamClient(calls, nil, nil, importConcurrently, original.DeepCopy())
		options := &catalogOptions{capabilityImageStream: true}
		cpContext := component.ControlPlaneContext{Context: t.Context(), Client: intercepted, HCP: testCatalogsHCP(nil)}

		err := options.reconcileImageStreamTagHistory(cpContext)
		g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected a conflict, got %v", err)

		stored := &imagev1.ImageStream{}
		g.Expect(base.Get(t.Context(), client.ObjectKeyFromObject(original), stored)).To(Succeed())
		g.Expect(stored.Status.Tags).To(HaveLen(1))
		g.Expect(stored.Status.Tags[0].Items).To(BeComparableTo(append([]imagev1.TagEvent{newImport}, original.Status.Tags[0].Items...)))

		// The next reconcile starts from fresh state and keeps the new import as the current image.
		g.Expect(options.reconcileImageStreamTagHistory(cpContext)).To(Succeed())
		g.Expect(base.Get(t.Context(), client.ObjectKeyFromObject(original), stored)).To(Succeed())
		g.Expect(stored.Spec).To(BeComparableTo(original.Spec))
		g.Expect(stored.Status.Tags).To(HaveLen(1))
		g.Expect(stored.Status.Tags[0].Items).To(BeComparableTo(append([]imagev1.TagEvent{newImport}, original.Status.Tags[0].Items[:4]...)))
		g.Expect(calls.objectWrites).To(BeZero(), "only the status subresource may be written")
	})
}
