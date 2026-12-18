package karpenter

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"net"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/awsapi"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	karpenterv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"go.uber.org/mock/gomock"
)

func TestAuthorize(t *testing.T) {
	const nodeName = "ip-10-0-1-2.custom.example.internal"

	testCases := map[string]struct {
		signerName string
	}{
		"When a client CSR node name has the DHCP domain, it should be authorized": {
			signerName: certificatesv1.KubeAPIServerClientKubeletSignerName,
		},
		"When a serving CSR node name has the DHCP domain, it should be authorized": {
			signerName: certificatesv1.KubeletServingSignerName,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			// A NodeClaim only has a node name once the node has registered, which happens before its serving CSR.
			nodeClaim := &karpenterv1.NodeClaim{Status: karpenterv1.NodeClaimStatus{ProviderID: "aws:///fakeproviderID"}}
			if tc.signerName == certificatesv1.KubeletServingSignerName {
				nodeClaim.Status.NodeName = nodeName
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme()).
				WithObjects(nodeClaim).
				Build()

			r := &MachineApproverController{client: fakeClient}

			mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))
			mockEC2.EXPECT().DescribeInstances(gomock.Any(), gomock.Any()).Return(
				&ec2.DescribeInstancesOutput{
					Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{
						{PrivateDnsName: aws.String("ip-10-0-1-2.eu-central-1.compute.internal"), VpcId: aws.String("vpc-1")},
					}}},
				}, nil,
			)
			expectDHCPDomainName("custom.example.internal")(mockEC2)

			csr := &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Request:    createCSR("system:node:" + nodeName),
					Username:   "system:node:" + nodeName,
					SignerName: tc.signerName,
				},
			}

			authorized, err := r.authorize(t.Context(), csr, mockEC2)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(authorized).To(BeTrue())
		})
	}
}

func TestAuthorizeClientCSR(t *testing.T) {
	fakeNodeClaim := &karpenterv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "nodeclaim-launched"},
		Status: karpenterv1.NodeClaimStatus{
			ProviderID: testProviderID,
		},
	}
	unlaunchedNodeClaim := &karpenterv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "nodeclaim-launching"},
	}

	testCases := []struct {
		name              string
		instances         []ec2types.Instance
		x509csr           []byte
		objects           []client.Object
		wantErr           string
		wantInstanceIDs   []string
		expectNoEC2Lookup bool
		authorize         bool
	}{
		{
			name:              "When CSR request is invalid, it should error",
			x509csr:           []byte("-----BEGIN??\n"),
			wantErr:           "PEM block type must be CERTIFICATE REQUEST",
			expectNoEC2Lookup: true,
			authorize:         false,
		},
		{
			name:              "When CSR common name is invalid node name, it should error",
			x509csr:           createCSR("system:node:"),
			wantErr:           "subject common name does not have a valid node name",
			expectNoEC2Lookup: true,
			authorize:         false,
		},
		{
			name:              "When there are no nodeClaims, it should not be authorized",
			x509csr:           createCSR("system:node:test1"),
			expectNoEC2Lookup: true,
			authorize:         false,
		},
		{
			name:              "When only unlaunched nodeClaims without ProviderID exist, it should skip EC2 lookup and not authorize",
			x509csr:           createCSR("system:node:ip-10-0-131-148.ec2.internal"),
			objects:           []client.Object{unlaunchedNodeClaim},
			expectNoEC2Lookup: true,
			authorize:         false,
		},
		{
			name:            "When there are no EC2 instances, it should not be authorized",
			x509csr:         createCSR("system:node:test1"),
			objects:         []client.Object{fakeNodeClaim},
			wantInstanceIDs: []string{"i-0b459494d5595aba2"},
			authorize:       false,
		},
		{
			name: "When CSR common name does NOT match any EC2 instance PrivateDnsName, it should not be authorized",
			instances: []ec2types.Instance{
				{
					PrivateDnsName: aws.String("test2"),
				},
			},
			x509csr:         createCSR("system:node:test1"),
			objects:         []client.Object{fakeNodeClaim},
			wantInstanceIDs: []string{"i-0b459494d5595aba2"},
			authorize:       false,
		},
		{
			name: "When CSR common name matches an EC2 instance PrivateDnsName, it should be authorized",
			instances: []ec2types.Instance{
				{
					PrivateDnsName: aws.String("test1"),
				},
			},
			x509csr:         createCSR("system:node:test1"),
			objects:         []client.Object{fakeNodeClaim},
			wantInstanceIDs: []string{"i-0b459494d5595aba2"},
			authorize:       true,
		},
		{
			name: "When an unlaunched nodeClaim without ProviderID coexists with a launched nodeClaim, it should query only launched instance IDs and authorize",
			instances: []ec2types.Instance{
				{
					PrivateDnsName: aws.String("ip-10-0-131-148.ec2.internal"),
				},
			},
			x509csr:         createCSR("system:node:ip-10-0-131-148.ec2.internal"),
			objects:         []client.Object{unlaunchedNodeClaim, fakeNodeClaim},
			wantInstanceIDs: []string{"i-0b459494d5595aba2"},
			authorize:       true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme()).
				WithObjects(tc.objects...).
				Build()

			r := &MachineApproverController{client: fakeClient}

			mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))
			if !tc.expectNoEC2Lookup {
				mockEC2.EXPECT().DescribeInstances(gomock.Any(), &ec2.DescribeInstancesInput{
					InstanceIds: tc.wantInstanceIDs,
				}).Return(
					&ec2.DescribeInstancesOutput{
						Reservations: []ec2types.Reservation{{Instances: tc.instances}},
					}, nil,
				).Times(1)
			}

			csr := &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Request:    tc.x509csr,
					SignerName: certificatesv1.KubeAPIServerClientKubeletSignerName,
				},
			}

			authorized, err := r.authorize(t.Context(), csr, mockEC2)
			if tc.wantErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.wantErr))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(authorized).To(Equal(tc.authorize))
			}

		})
	}
}

func TestAuthorizeServingCSR(t *testing.T) {
	nodeClaimWithNodeName := func(nodeName string) *karpenterv1.NodeClaim {
		return &karpenterv1.NodeClaim{
			Status: karpenterv1.NodeClaimStatus{
				ProviderID: "aws:///fakeproviderID",
				NodeName:   nodeName,
			},
		}
	}

	testCases := []struct {
		name        string
		csrUserName string
		instances   []ec2types.Instance
		objects     []client.Object
		wantErr     string
		authorize   bool
	}{
		{
			name:        "When CSR username is invalid node name, it should error",
			csrUserName: "system:node:",
			wantErr:     "csr username does not have a valid node name",
			authorize:   false,
		},
		{
			name:        "When there are no nodeClaims it should not be authorized",
			csrUserName: "system:node:test1",
			authorize:   false,
		},
		{
			name:        "When there are no nodeClaims that matches the CSR nodeName it should not be authorized",
			csrUserName: "system:node:test1",
			objects:     []client.Object{nodeClaimWithNodeName("test2")},
			authorize:   false,
		},
		{
			name:        "When there are no EC2 instances it should not be authorized",
			csrUserName: "system:node:test1",
			objects:     []client.Object{nodeClaimWithNodeName("test1")},
			authorize:   false,
		},
		{
			name:        "When CSR username does NOT match any EC2 instance PrivateDnsName it should not be authorized",
			csrUserName: "system:node:test1",
			objects:     []client.Object{nodeClaimWithNodeName("test1")},
			instances: []ec2types.Instance{
				{
					PrivateDnsName: aws.String("test2"),
				},
			},
			authorize: false,
		},
		{
			name:        "When CSR username matches an EC2 instance PrivateDnsName it should be authorized",
			csrUserName: "system:node:test1",
			objects:     []client.Object{nodeClaimWithNodeName("test1")},
			instances: []ec2types.Instance{
				{
					PrivateDnsName: aws.String("test1"),
				},
			},
			authorize: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme()).
				WithObjects(tc.objects...).
				Build()

			r := &MachineApproverController{client: fakeClient}

			mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))
			mockEC2.EXPECT().DescribeInstances(gomock.Any(), gomock.Any()).Return(
				&ec2.DescribeInstancesOutput{
					Reservations: []ec2types.Reservation{{Instances: tc.instances}},
				}, nil,
			).AnyTimes()

			csr := &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username:   tc.csrUserName,
					SignerName: certificatesv1.KubeletServingSignerName,
				},
			}

			authorized, err := r.authorize(t.Context(), csr, mockEC2)
			if tc.wantErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.wantErr))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(authorized).To(Equal(tc.authorize))
			}

		})
	}
}

const (
	testNodeName   = "ip-10-0-131-148.ec2.internal"
	testInstanceID = "i-0b459494d5595aba2"
	testProviderID = "aws:///us-east-1a/" + testInstanceID
)

func TestIsPendingServingCSRForNode(t *testing.T) {
	now := metav1.Now()

	approvedCSR := newTestServingCSR("csr-approved", testNodeName, nodeGroup)
	approvedCSR.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{
		{Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue},
	}

	deniedCSR := newTestServingCSR("csr-denied", testNodeName, nodeGroup)
	deniedCSR.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{
		{Type: certificatesv1.CertificateDenied, Status: corev1.ConditionTrue},
	}

	deletingCSR := newTestServingCSR("csr-deleting", testNodeName, nodeGroup)
	deletingCSR.DeletionTimestamp = &now

	testCases := []struct {
		name     string
		csr      *certificatesv1.CertificateSigningRequest
		expected bool
	}{
		{
			name:     "When CSR is nil, it should return false",
			csr:      nil,
			expected: false,
		},
		{
			name:     "When CSR is being deleted, it should return false",
			csr:      deletingCSR,
			expected: false,
		},
		{
			name:     "When CSR is already approved, it should return false",
			csr:      approvedCSR,
			expected: false,
		},
		{
			name:     "When CSR is already denied, it should return false",
			csr:      deniedCSR,
			expected: false,
		},
		{
			name:     "When pending serving CSR matches node and has system:nodes group, it should return true",
			csr:      newTestServingCSR("csr-serving", testNodeName, nodeGroup, "system:authenticated"),
			expected: true,
		},
		{
			name:     "When pending serving CSR belongs to a different node, it should return false",
			csr:      newTestServingCSR("csr-other-node", "ip-10-0-192-6.ec2.internal", nodeGroup),
			expected: false,
		},
		{
			name:     "When pending serving CSR lacks system:nodes group, it should return false",
			csr:      newTestServingCSR("csr-wrong-group", testNodeName, "system:authenticated"),
			expected: false,
		},
		{
			name:     "When pending CSR is a kubelet client bootstrapper CSR, it should return false",
			csr:      newTestClientCSR("csr-client", nodeBootstrapperUsername),
			expected: false,
		},
		{
			name: "When pending CSR has an unrelated signerName, it should return false",
			csr: &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					SignerName: certificatesv1.KubeAPIServerClientSignerName,
					Username:   nodeUsernamePrefix + testNodeName,
					Groups:     []string{nodeGroup},
				},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(isPendingServingCSRForNode(tc.csr, testNodeName)).To(Equal(tc.expected))
		})
	}
}

func TestNodeClaimWatchPredicate(t *testing.T) {
	pred := nodeClaimWatchPredicate()
	annotatedNC := newTestNodeClaim("nc-1", testProviderID, testNodeName)
	annotatedNC.Annotations = map[string]string{"karpenter.sh/do-not-disrupt": "true"}

	testCases := []struct {
		name     string
		run      func() bool
		expected bool
	}{
		{
			name: "When NodeClaim is created without NodeName, it should not trigger",
			run: func() bool {
				return pred.Create(event.TypedCreateEvent[*karpenterv1.NodeClaim]{
					Object: newTestNodeClaim("nc-1", testProviderID, ""),
				})
			},
			expected: false,
		},
		{
			name: "When NodeClaim is created with NodeName already set, it should trigger",
			run: func() bool {
				return pred.Create(event.TypedCreateEvent[*karpenterv1.NodeClaim]{
					Object: newTestNodeClaim("nc-1", testProviderID, testNodeName),
				})
			},
			expected: true,
		},
		{
			name: "When NodeClaim Status.NodeName transitions from empty to populated, it should trigger",
			run: func() bool {
				return pred.Update(event.TypedUpdateEvent[*karpenterv1.NodeClaim]{
					ObjectOld: newTestNodeClaim("nc-1", testProviderID, ""),
					ObjectNew: newTestNodeClaim("nc-1", testProviderID, testNodeName),
				})
			},
			expected: true,
		},
		{
			name: "When NodeClaim Status.ProviderID is populated while NodeName remains empty, it should not trigger",
			run: func() bool {
				return pred.Update(event.TypedUpdateEvent[*karpenterv1.NodeClaim]{
					ObjectOld: newTestNodeClaim("nc-1", "", ""),
					ObjectNew: newTestNodeClaim("nc-1", testProviderID, ""),
				})
			},
			expected: false,
		},
		{
			name: "When NodeClaim is updated without changing NodeName, it should not trigger",
			run: func() bool {
				return pred.Update(event.TypedUpdateEvent[*karpenterv1.NodeClaim]{
					ObjectOld: newTestNodeClaim("nc-1", testProviderID, testNodeName),
					ObjectNew: annotatedNC,
				})
			},
			expected: false,
		},
		{
			name: "When NodeClaim is deleted, it should not trigger",
			run: func() bool {
				return pred.Delete(event.TypedDeleteEvent[*karpenterv1.NodeClaim]{
					Object: newTestNodeClaim("nc-1", testProviderID, testNodeName),
				})
			},
			expected: false,
		},
		{
			name: "When generic event is received for NodeClaim, it should not trigger",
			run: func() bool {
				return pred.Generic(event.TypedGenericEvent[*karpenterv1.NodeClaim]{
					Object: newTestNodeClaim("nc-1", testProviderID, testNodeName),
				})
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(tc.run()).To(Equal(tc.expected))
		})
	}
}

func TestMachineApproverController_MapNodeClaimToCSRs(t *testing.T) {
	now := metav1.Now()

	approvedServingCSR := newTestServingCSR("csr-matching-approved", testNodeName, nodeGroup)
	approvedServingCSR.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{
		{Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue},
	}

	deletingServingCSR := newTestServingCSR("csr-deleting", testNodeName, nodeGroup)
	deletingServingCSR.DeletionTimestamp = &now
	deletingServingCSR.Finalizers = []string{"karpenter.sh/termination"}

	testCases := []struct {
		name      string
		nodeClaim *karpenterv1.NodeClaim
		csrs      []client.Object
		expected  []ctrl.Request
	}{
		{
			name:      "When NodeClaim has NodeName set, it should enqueue only pending serving CSRs for that node",
			nodeClaim: newTestNodeClaim("nc-1", testProviderID, testNodeName),
			csrs: []client.Object{
				newTestServingCSR("csr-matching-pending", testNodeName, nodeGroup),
				approvedServingCSR,
				newTestServingCSR("csr-matching-wrong-group", testNodeName, "system:authenticated"),
				newTestServingCSR("csr-other-nodepool-node", "ip-10-0-192-6.ec2.internal", nodeGroup),
				newTestClientCSR("csr-client-bootstrapper", nodeBootstrapperUsername),
				&certificatesv1.CertificateSigningRequest{
					ObjectMeta: metav1.ObjectMeta{Name: "csr-other-signer"},
					Spec: certificatesv1.CertificateSigningRequestSpec{
						SignerName: certificatesv1.KubeAPIServerClientSignerName,
						Username:   nodeUsernamePrefix + testNodeName,
						Groups:     []string{nodeGroup},
					},
				},
			},
			expected: []ctrl.Request{
				{NamespacedName: types.NamespacedName{Name: "csr-matching-pending"}},
			},
		},
		{
			name:      "When pending serving CSR is being deleted, it should not enqueue it",
			nodeClaim: newTestNodeClaim("nc-1", testProviderID, testNodeName),
			csrs:      []client.Object{deletingServingCSR},
			expected:  nil,
		},
		{
			name:      "When NodeClaim has empty NodeName, it should return no requests",
			nodeClaim: newTestNodeClaim("nc-1", testProviderID, ""),
			csrs: []client.Object{
				newTestServingCSR("csr-matching-pending", testNodeName, nodeGroup),
				newTestClientCSR("csr-client-bootstrapper", nodeBootstrapperUsername),
			},
			expected: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme()).
				WithObjects(tc.csrs...).
				Build()

			r := &MachineApproverController{client: fakeClient}
			reqs := r.mapNodeClaimToCSRs(t.Context(), tc.nodeClaim)
			g.Expect(reqs).To(Equal(tc.expected))
		})
	}
}

func TestMachineApproverController_Reconcile(t *testing.T) {
	t.Run("When serving CSR arrives before NodeClaim.Status.NodeName is populated and NodeClaim later registers, it should approve the CSR after NodeClaim update", func(t *testing.T) {
		g := NewWithT(t)

		const csrName = "csr-897zd"
		csr := newTestServingCSR(csrName, testNodeName, nodeGroup, "system:authenticated")
		// NodeName intentionally empty: simulates kubelet creating serving CSR before CCM + Karpenter finish registration.
		nodeClaim := newTestNodeClaim("default-abcde", testProviderID, "")

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme()).
			WithObjects(csr, nodeClaim).
			Build()
		fakeKubeClient := kubefake.NewSimpleClientset(csr.DeepCopy())

		mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))
		mockEC2.EXPECT().DescribeInstances(gomock.Any(), &ec2.DescribeInstancesInput{
			InstanceIds: []string{testInstanceID},
		}).Return(&ec2.DescribeInstancesOutput{
			Reservations: []ec2types.Reservation{{
				Instances: []ec2types.Instance{{
					InstanceId:     aws.String(testInstanceID),
					PrivateDnsName: aws.String(testNodeName),
				}},
			}},
		}, nil).Times(1)

		r := &MachineApproverController{
			client:       fakeClient,
			certClient:   fakeKubeClient.CertificatesV1(),
			getEC2Client: func() (awsapi.EC2API, error) { return mockEC2, nil },
		}

		// Step 1: Initial CSR reconcile before NodeClaim.Status.NodeName is set.
		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: csrName}})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))

		storedCSR, err := fakeKubeClient.CertificatesV1().CertificateSigningRequests().Get(t.Context(), csrName, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(storedCSR.Status.Conditions).To(BeEmpty())

		// Step 2: Karpenter updates NodeClaim.Status.NodeName once the Node is registered.
		updatedNodeClaim := nodeClaim.DeepCopy()
		updatedNodeClaim.Status.NodeName = testNodeName
		g.Expect(fakeClient.Update(t.Context(), updatedNodeClaim)).To(Succeed())

		g.Expect(nodeClaimWatchPredicate().Update(event.TypedUpdateEvent[*karpenterv1.NodeClaim]{
			ObjectOld: nodeClaim,
			ObjectNew: updatedNodeClaim,
		})).To(BeTrue())

		reqs := r.mapNodeClaimToCSRs(t.Context(), updatedNodeClaim)
		g.Expect(reqs).To(Equal([]ctrl.Request{{NamespacedName: types.NamespacedName{Name: csrName}}}))

		// Step 3: Reconcile triggered by the NodeClaim watch approves the pending serving CSR.
		res, err = r.Reconcile(t.Context(), reqs[0])
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))

		storedCSR, err = fakeKubeClient.CertificatesV1().CertificateSigningRequests().Get(t.Context(), csrName, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(storedCSR.Status.Conditions).To(HaveLen(1))
		g.Expect(storedCSR.Status.Conditions[0].Type).To(Equal(certificatesv1.CertificateApproved))
		g.Expect(storedCSR.Status.Conditions[0].Reason).To(Equal("KarpenterCSRApprove"))
		g.Expect(storedCSR.Status.Conditions[0].Status).To(Equal(corev1.ConditionTrue))
	})

	t.Run("When serving CSR belongs to a NodePool-provisioned node without a matching NodeClaim, it should ignore it without error or approval", func(t *testing.T) {
		g := NewWithT(t)

		csr := newTestServingCSR("csr-nodepool-serving", "ip-10-0-192-6.ec2.internal", nodeGroup)
		unrelatedNodeClaim := newTestNodeClaim("default-other", testProviderID, testNodeName)

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme()).
			WithObjects(csr, unrelatedNodeClaim).
			Build()
		fakeKubeClient := kubefake.NewSimpleClientset(csr.DeepCopy())
		mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))

		r := &MachineApproverController{
			client:       fakeClient,
			certClient:   fakeKubeClient.CertificatesV1(),
			getEC2Client: func() (awsapi.EC2API, error) { return mockEC2, nil },
		}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))

		storedCSR, err := fakeKubeClient.CertificatesV1().CertificateSigningRequests().Get(t.Context(), csr.Name, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(storedCSR.Status.Conditions).To(BeEmpty())

		// Unrelated NodeClaim registration must not enqueue the NodePool node's CSR.
		g.Expect(r.mapNodeClaimToCSRs(t.Context(), unrelatedNodeClaim)).To(BeEmpty())
	})

	t.Run("When client CSR belongs to a NodePool-provisioned node, it should ignore it without error or approval", func(t *testing.T) {
		g := NewWithT(t)

		csr := newTestClientCSR("csr-nodepool-client", nodeBootstrapperUsername)
		csr.Spec.Request = createCSR(nodeUsernamePrefix + "ip-10-0-192-6.ec2.internal")
		registeredNodeClaim := newTestNodeClaim("default-other", testProviderID, testNodeName)

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme()).
			WithObjects(csr, registeredNodeClaim).
			Build()
		fakeKubeClient := kubefake.NewSimpleClientset(csr.DeepCopy())
		mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))

		r := &MachineApproverController{
			client:       fakeClient,
			certClient:   fakeKubeClient.CertificatesV1(),
			getEC2Client: func() (awsapi.EC2API, error) { return mockEC2, nil },
		}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))

		storedCSR, err := fakeKubeClient.CertificatesV1().CertificateSigningRequests().Get(t.Context(), csr.Name, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(storedCSR.Status.Conditions).To(BeEmpty())

		// NodeClaim updates must never enqueue client CSRs.
		g.Expect(r.mapNodeClaimToCSRs(t.Context(), registeredNodeClaim)).To(BeEmpty())
	})

	t.Run("When CSR is already approved, it should return early without calling EC2", func(t *testing.T) {
		g := NewWithT(t)

		csr := newTestServingCSR("csr-approved", testNodeName, nodeGroup)
		csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{
			{Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue},
		}

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme()).
			WithObjects(csr).
			Build()

		ec2Called := false
		r := &MachineApproverController{
			client: fakeClient,
			getEC2Client: func() (awsapi.EC2API, error) {
				ec2Called = true
				return nil, errors.New("should not be called")
			},
		}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(ec2Called).To(BeFalse())
	})

	t.Run("When CSR does not exist, it should return without error", func(t *testing.T) {
		g := NewWithT(t)

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme()).
			Build()

		r := &MachineApproverController{
			client: fakeClient,
			getEC2Client: func() (awsapi.EC2API, error) {
				return nil, errors.New("should not be called")
			},
		}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "csr-missing"}})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
	})

	t.Run("When EC2 DescribeInstances fails, it should return an error", func(t *testing.T) {
		g := NewWithT(t)

		csr := newTestServingCSR("csr-ec2-err", testNodeName, nodeGroup)
		nodeClaim := newTestNodeClaim("default-abcde", testProviderID, testNodeName)

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme()).
			WithObjects(csr, nodeClaim).
			Build()

		mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))
		mockEC2.EXPECT().DescribeInstances(gomock.Any(), gomock.Any()).Return(nil, errors.New("throttling error")).Times(1)

		r := &MachineApproverController{
			client:       fakeClient,
			getEC2Client: func() (awsapi.EC2API, error) { return mockEC2, nil },
		}

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
		g.Expect(err).To(MatchError(ContainSubstring("throttling error")))
	})
}

func newTestNodeClaim(name, providerID, nodeName string) *karpenterv1.NodeClaim {
	return &karpenterv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: karpenterv1.NodeClaimStatus{
			ProviderID: providerID,
			NodeName:   nodeName,
		},
	}
}

func newTestServingCSR(name, nodeName string, groups ...string) *certificatesv1.CertificateSigningRequest {
	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			SignerName: certificatesv1.KubeletServingSignerName,
			Username:   nodeUsernamePrefix + nodeName,
			Groups:     groups,
		},
	}
}

func newTestClientCSR(name, username string) *certificatesv1.CertificateSigningRequest {
	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			SignerName: certificatesv1.KubeAPIServerClientKubeletSignerName,
			Username:   username,
		},
	}
}

func scheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = hyperv1.AddToScheme(scheme)

	// Register the NodeClaim GVK in the scheme
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group:   "karpenter.sh",
		Version: "v1",
		Kind:    "NodeClaim",
	}, &karpenterv1.NodeClaim{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group:   "karpenter.sh",
		Version: "v1",
		Kind:    "NodeClaimList",
	}, &karpenterv1.NodeClaimList{})

	return scheme
}

func createCSR(commonName string) []byte {
	keyBytes, _ := rsa.GenerateKey(rand.Reader, 2048)
	subj := pkix.Name{
		Organization: []string{"system:nodes"},
		CommonName:   commonName,
	}

	template := x509.CertificateRequest{
		Subject:            subj,
		SignatureAlgorithm: x509.SHA256WithRSA,
		IPAddresses:        []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:           []string{"node1", "node1.local"},
	}
	csrOut := new(bytes.Buffer)

	csrBytes, _ := x509.CreateCertificateRequest(rand.Reader, &template, keyBytes)
	_ = pem.Encode(csrOut, &pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrBytes})
	return csrOut.Bytes()
}
