package attest

import (
	"context"
	"errors"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/k8sutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCAPIMachineMatcher_Match(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := capiv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register CAPI scheme: %v", err)
	}

	now := metav1.NewTime(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))

	awsMachine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "np-aws-abcde",
			Namespace: "clusters-test",
			UID:       types.UID("uid-aws-1"),
			Annotations: map[string]string{
				k8sutil.NodePoolAnnotation: "clusters/np-aws",
			},
		},
		Spec: capiv1.MachineSpec{
			ClusterName: "test",
			ProviderID:  "aws:///us-east-1a/i-0a1b2c3d4e5f67890",
		},
		Status: capiv1.MachineStatus{
			Phase: string(capiv1.MachinePhaseProvisioned),
			Addresses: capiv1.MachineAddresses{
				{Type: capiv1.MachineInternalDNS, Address: "ip-10-0-128-42.ec2.internal"},
				{Type: capiv1.MachineInternalIP, Address: "10.0.128.42"},
			},
		},
	}

	awsEarlyBootMachine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "np-aws-early",
			Namespace: "clusters-test",
			UID:       types.UID("uid-aws-early"),
		},
		Spec: capiv1.MachineSpec{
			ClusterName: "test",
			ProviderID:  "aws:///us-east-1a/i-0earlyboot1234567",
		},
		Status: capiv1.MachineStatus{
			Phase: string(capiv1.MachinePhaseProvisioning),
		},
	}

	gcpMachine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-gcp-us-central1-a-0",
			Namespace: "clusters-test",
			UID:       types.UID("uid-gcp-1"),
		},
		Spec: capiv1.MachineSpec{
			ClusterName: "test",
			ProviderID:  "gce://my-gcp-project/us-central1-a/worker-gcp-us-central1-a-0",
		},
		Status: capiv1.MachineStatus{
			Phase: string(capiv1.MachinePhaseProvisioned),
			Addresses: capiv1.MachineAddresses{
				{Type: capiv1.MachineInternalDNS, Address: "worker-gcp-us-central1-a-0.c.my-gcp-project.internal"},
				{Type: capiv1.MachineHostName, Address: "worker-gcp-us-central1-a-0"},
			},
		},
	}

	deletingMachine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "np-aws-deleting",
			Namespace:         "clusters-test",
			UID:               types.UID("uid-deleting"),
			DeletionTimestamp: &now,
			Finalizers:        []string{"machine.cluster.x-k8s.io"},
		},
		Spec: capiv1.MachineSpec{
			ClusterName: "test",
			ProviderID:  "aws:///us-east-1a/i-0deleting00000000",
		},
	}

	otherNamespaceMachine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "np-other-ns",
			Namespace: "clusters-other",
			UID:       types.UID("uid-other-ns"),
		},
		Spec: capiv1.MachineSpec{
			ClusterName: "other",
			ProviderID:  "aws:///us-east-1a/i-0otherns000000000",
		},
	}

	conflictingProviderMachine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "i-0conflict00000000",
			Namespace: "clusters-test",
			UID:       types.UID("uid-conflict"),
			Annotations: map[string]string{
				k8sutil.NodePoolAnnotation: "clusters/np-aws",
			},
		},
		Spec: capiv1.MachineSpec{
			ClusterName: "test",
			ProviderID:  "aws:///us-west-2a/i-0differentinstance",
		},
		Status: capiv1.MachineStatus{
			Phase: string(capiv1.MachinePhaseProvisioned),
			Addresses: capiv1.MachineAddresses{
				{Type: capiv1.MachineHostName, Address: "worker-conflict"},
			},
		},
	}

	gcpEarlyBootZoneAMachine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-gcp-zonal-0",
			Namespace: "clusters-test",
			UID:       types.UID("uid-gcp-zonal-a"),
			Annotations: map[string]string{
				k8sutil.NodePoolAnnotation: "clusters/np-gcp",
			},
		},
		Spec: capiv1.MachineSpec{
			ClusterName:   "test",
			FailureDomain: "us-central1-a",
		},
		Status: capiv1.MachineStatus{
			Phase: string(capiv1.MachinePhaseProvisioning),
		},
	}

	gcpEarlyBootNoZoneMachine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-gcp-nozone-0",
			Namespace: "clusters-test",
			UID:       types.UID("uid-gcp-nozone"),
			Annotations: map[string]string{
				k8sutil.NodePoolAnnotation: "clusters/np-gcp",
			},
		},
		Spec: capiv1.MachineSpec{
			ClusterName: "test",
		},
		Status: capiv1.MachineStatus{
			Phase: string(capiv1.MachinePhaseProvisioning),
		},
	}

	tests := []struct {
		name            string
		identity        *VerifiedIdentity
		claimedNodeName string
		expectErr       error
		verify          func(g Gomega, matched *MatchedMachine)
	}{
		{
			name: "When AWS verified identity matches a CAPI Machine by ProviderID and InternalDNS, it should return the matched machine",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.AWSPlatform,
				InstanceID:           "i-0a1b2c3d4e5f67890",
				Zone:                 "us-east-1a",
				EarlyBootHostname:    "ip-10-0-128-42",
				AllowedFQDNSuffixes:  []string{".ec2.internal", ".us-east-1.compute.internal"},
				ProviderIDCandidates: []string{"aws:///us-east-1a/i-0a1b2c3d4e5f67890"},
			},
			claimedNodeName: "ip-10-0-128-42.ec2.internal",
			verify: func(g Gomega, matched *MatchedMachine) {
				g.Expect(matched.Name).To(Equal("np-aws-abcde"))
				g.Expect(matched.UID).To(Equal("uid-aws-1"))
				g.Expect(matched.NodeName).To(Equal("ip-10-0-128-42.ec2.internal"))
				g.Expect(matched.NodePoolName).To(Equal("clusters/np-aws"))
			},
		},
		{
			name: "When AWS worker boots early before CAPI populates Status.Addresses, it should validate claimed hostname against EarlyBootHostname and AllowedFQDNSuffixes",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.AWSPlatform,
				InstanceID:           "i-0earlyboot1234567",
				Region:               "us-east-1",
				Zone:                 "us-east-1a",
				EarlyBootHostname:    "ip-10-0-99-7",
				AllowedFQDNSuffixes:  []string{".ec2.internal", ".us-east-1.compute.internal"},
				ProviderIDCandidates: []string{"aws:///us-east-1a/i-0earlyboot1234567"},
			},
			claimedNodeName: "ip-10-0-99-7.ec2.internal",
			verify: func(g Gomega, matched *MatchedMachine) {
				g.Expect(matched.Name).To(Equal("np-aws-early"))
				g.Expect(matched.UID).To(Equal("uid-aws-early"))
				g.Expect(matched.NodeName).To(Equal("ip-10-0-99-7.ec2.internal"))
			},
		},
		{
			name: "When AWS worker claims another node's hostname, it should reject with ErrNodeNameMismatch",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.AWSPlatform,
				InstanceID:           "i-0a1b2c3d4e5f67890",
				Zone:                 "us-east-1a",
				EarlyBootHostname:    "ip-10-0-128-42",
				AllowedFQDNSuffixes:  []string{".ec2.internal", ".us-east-1.compute.internal"},
				ProviderIDCandidates: []string{"aws:///us-east-1a/i-0a1b2c3d4e5f67890"},
			},
			claimedNodeName: "ip-10-0-128-99.ec2.internal",
			expectErr:       ErrNodeNameMismatch,
		},
		{
			name: "When GCP verified identity matches by ProviderID, it should accept the machine hostname",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.GCPPlatform,
				InstanceID:           "worker-gcp-us-central1-a-0",
				Hostname:             "worker-gcp-us-central1-a-0",
				AllowedFQDNSuffixes:  []string{".c.my-gcp-project.internal", ".us-central1-a.c.my-gcp-project.internal"},
				ProviderIDCandidates: []string{"gce://my-gcp-project/us-central1-a/worker-gcp-us-central1-a-0"},
			},
			claimedNodeName: "worker-gcp-us-central1-a-0.c.my-gcp-project.internal",
			verify: func(g Gomega, matched *MatchedMachine) {
				g.Expect(matched.UID).To(Equal("uid-gcp-1"))
				g.Expect(matched.NodeName).To(Equal("worker-gcp-us-central1-a-0.c.my-gcp-project.internal"))
			},
		},
		{
			name: "When matched CAPI Machine has a deletion timestamp, it should reject with ErrMachineDeleting",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.AWSPlatform,
				InstanceID:           "i-0deleting00000000",
				ProviderIDCandidates: []string{"aws:///us-east-1a/i-0deleting00000000"},
			},
			claimedNodeName: "ip-10-0-1-1.ec2.internal",
			expectErr:       ErrMachineDeleting,
		},
		{
			name: "When AWS worker claims an arbitrary forged external domain suffix, it should reject with ErrNodeNameMismatch",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.AWSPlatform,
				InstanceID:           "i-0earlyboot1234567",
				Region:               "us-east-1",
				Zone:                 "us-east-1a",
				EarlyBootHostname:    "ip-10-0-99-7",
				AllowedFQDNSuffixes:  []string{".ec2.internal", ".us-east-1.compute.internal"},
				ProviderIDCandidates: []string{"aws:///us-east-1a/i-0earlyboot1234567"},
			},
			claimedNodeName: "ip-10-0-99-7.evil.example.com",
			expectErr:       ErrNodeNameMismatch,
		},
		{
			name: "When machine has a populated conflicting ProviderID, it should reject with ErrMachineNotFound rather than falling back to name matching",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.AWSPlatform,
				InstanceID:           "i-0conflict00000000",
				ProviderIDCandidates: []string{"aws:///us-east-1a/i-0conflict00000000"},
			},
			claimedNodeName: "worker-conflict",
			expectErr:       ErrMachineNotFound,
		},
		{
			name: "When claimed node name uses Unicode case-folding homoglyph (Kelvin sign), it should reject with ErrNodeNameMismatch",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.GCPPlatform,
				InstanceID:           "worker-gcp-us-central1-a-0",
				Hostname:             "worker-gcp-us-central1-a-0",
				ProviderIDCandidates: []string{"gce://my-gcp-project/us-central1-a/worker-gcp-us-central1-a-0"},
			},
			claimedNodeName: "wor\u212aer-gcp-us-central1-a-0",
			expectErr:       ErrNodeNameMismatch,
		},
		{
			name: "When GCP early-boot machine has empty ProviderID and matching FailureDomain, it should match in the same zone",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.GCPPlatform,
				InstanceID:           "worker-gcp-zonal-0",
				Zone:                 "us-central1-a",
				Hostname:             "worker-gcp-zonal-0",
				ProviderIDCandidates: []string{"gce://my-gcp-project/us-central1-a/worker-gcp-zonal-0"},
			},
			claimedNodeName: "worker-gcp-zonal-0",
			verify: func(g Gomega, matched *MatchedMachine) {
				g.Expect(matched.UID).To(Equal("uid-gcp-zonal-a"))
				g.Expect(matched.NodeName).To(Equal("worker-gcp-zonal-0"))
			},
		},
		{
			name: "When GCP early-boot machine has empty ProviderID and different FailureDomain, it should reject cross-zone name-only match",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.GCPPlatform,
				InstanceID:           "worker-gcp-zonal-0",
				Zone:                 "us-central1-b",
				Hostname:             "worker-gcp-zonal-0",
				ProviderIDCandidates: []string{"gce://my-gcp-project/us-central1-b/worker-gcp-zonal-0"},
			},
			claimedNodeName: "worker-gcp-zonal-0",
			expectErr:       ErrMachineNotFound,
		},
		{
			name: "When GCP early-boot machine has empty ProviderID and empty FailureDomain, it should reject name-only match when identity carries a zone",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.GCPPlatform,
				InstanceID:           "worker-gcp-nozone-0",
				Zone:                 "us-central1-a",
				Hostname:             "worker-gcp-nozone-0",
				ProviderIDCandidates: []string{"gce://my-gcp-project/us-central1-a/worker-gcp-nozone-0"},
			},
			claimedNodeName: "worker-gcp-nozone-0",
			expectErr:       ErrMachineNotFound,
		},
		{
			name: "When AWS early-boot request omits claimedNodeName and Machine has no NodeRef or DNS addresses, it should reject with ErrNodeNameMismatch rather than guessing machine.Name",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.AWSPlatform,
				InstanceID:           "i-0earlyboot1234567",
				Region:               "us-east-1",
				Zone:                 "us-east-1a",
				EarlyBootHostname:    "ip-10-0-99-7",
				AllowedFQDNSuffixes:  []string{".ec2.internal", ".us-east-1.compute.internal"},
				ProviderIDCandidates: []string{"aws:///us-east-1a/i-0earlyboot1234567"},
			},
			claimedNodeName: "",
			expectErr:       ErrNodeNameMismatch,
		},
		{
			name: "When machine only exists in another HCP namespace, it should reject with ErrMachineNotFound",
			identity: &VerifiedIdentity{
				Platform:             hyperv1.AWSPlatform,
				InstanceID:           "i-0otherns000000000",
				ProviderIDCandidates: []string{"aws:///us-east-1a/i-0otherns000000000"},
			},
			claimedNodeName: "ip-10-0-2-2.ec2.internal",
			expectErr:       ErrMachineNotFound,
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		awsMachine,
		awsEarlyBootMachine,
		gcpMachine,
		deletingMachine,
		otherNamespaceMachine,
		conflictingProviderMachine,
		gcpEarlyBootZoneAMachine,
		gcpEarlyBootNoZoneMachine,
	).Build()

	matcher := NewCAPIMachineMatcher(c, "clusters-test")

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			matched, err := matcher.Match(context.Background(), tc.identity, tc.claimedNodeName)
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				g.Expect(errors.Is(err, tc.expectErr)).To(BeTrue(), "expected %v, got %v", tc.expectErr, err)
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			tc.verify(g, matched)
		})
	}

	t.Run("When cached Machine is active but API reader sees DeletionTimestamp set, it should reject with ErrMachineDeleting", func(t *testing.T) {
		g := NewWithT(t)
		deletedCopy := awsMachine.DeepCopy()
		deletedCopy.DeletionTimestamp = &now
		deletedCopy.Finalizers = []string{"machine.cluster.x-k8s.io"}
		liveClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deletedCopy).Build()

		staleMatcher := NewCAPIMachineMatcher(c, "clusters-test").WithAPIReader(liveClient)
		_, err := staleMatcher.Match(context.Background(), &VerifiedIdentity{
			Platform:             hyperv1.AWSPlatform,
			InstanceID:           "i-0a1b2c3d4e5f67890",
			ProviderIDCandidates: []string{"aws:///us-east-1a/i-0a1b2c3d4e5f67890"},
		}, "ip-10-0-128-42.ec2.internal")
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrMachineDeleting)).To(BeTrue(), "expected ErrMachineDeleting, got %v", err)
	})

	t.Run("When cached list has one matching Machine but uncached API reader sees a duplicate matching Machine, it should reject with ErrMachineNotFound", func(t *testing.T) {
		g := NewWithT(t)
		duplicateCopy := awsMachine.DeepCopy()
		duplicateCopy.Name = "np-aws-duplicate"
		duplicateCopy.UID = types.UID("uid-aws-duplicate")
		liveClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(awsMachine.DeepCopy(), duplicateCopy).Build()

		staleMatcher := NewCAPIMachineMatcher(c, "clusters-test").WithAPIReader(liveClient)
		_, err := staleMatcher.Match(context.Background(), &VerifiedIdentity{
			Platform:             hyperv1.AWSPlatform,
			InstanceID:           "i-0a1b2c3d4e5f67890",
			ProviderIDCandidates: []string{"aws:///us-east-1a/i-0a1b2c3d4e5f67890"},
		}, "ip-10-0-128-42.ec2.internal")
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrMachineNotFound)).To(BeTrue(), "expected ErrMachineNotFound, got %v", err)
		g.Expect(err.Error()).To(ContainSubstring("multiple machines"))
	})

	t.Run("When GCP proof iat predates a recreated Machine CreationTimestamp, it should reject with ErrExpiredProof and accept when iat post-dates it", func(t *testing.T) {
		g := NewWithT(t)
		recreated := gcpMachine.DeepCopy()
		recreated.UID = "uid-gcp-recreated"
		recreated.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
		liveClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(recreated).Build()
		m := NewCAPIMachineMatcher(liveClient, "clusters-test")

		staleID := &VerifiedIdentity{
			Platform:             hyperv1.GCPPlatform,
			InstanceID:           "worker-gcp-us-central1-a-0",
			Hostname:             "worker-gcp-us-central1-a-0",
			AllowedFQDNSuffixes:  []string{".c.my-gcp-project.internal"},
			ProviderIDCandidates: []string{"gce://my-gcp-project/us-central1-a/worker-gcp-us-central1-a-0"},
			IssuedAt:             time.Date(2026, 12, 8, 11, 59, 30, 0, time.UTC),
		}
		_, err := m.Match(context.Background(), staleID, "worker-gcp-us-central1-a-0")
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrExpiredProof)).To(BeTrue(), "expected ErrExpiredProof, got %v", err)

		freshID := *staleID
		freshID.IssuedAt = time.Date(2026, 12, 8, 12, 1, 0, 0, time.UTC)
		matched, err := m.Match(context.Background(), &freshID, "worker-gcp-us-central1-a-0")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(matched.UID).To(Equal("uid-gcp-recreated"))
	})
}
