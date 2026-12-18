package karpenter

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"
	"github.com/openshift/hypershift/control-plane-pki-operator/certificates"
	"github.com/openshift/hypershift/support/awsapi"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	certificatesv1client "k8s.io/client-go/kubernetes/typed/certificates/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"
	karpenterv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

const (
	nodeBootstrapperUsername = "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper"
	nodeGroup                = "system:nodes"
	nodeUsernamePrefix       = "system:node:"
)

type MachineApproverController struct {
	client       client.Client
	certClient   certificatesv1client.CertificatesV1Interface
	getEC2Client func() (awsapi.EC2API, error)
}

func (r *MachineApproverController) SetupWithManager(mgr ctrl.Manager) error {
	certClient, err := certificatesv1client.NewForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	r.certClient = certClient
	r.client = mgr.GetClient()
	r.getEC2Client = getEC2Client

	c, err := controller.New("karpenter_machine_approver", mgr, controller.Options{
		Reconciler: r,
		// A slow call to EC2 or the approval API should not block the entire CSR queue.
		MaxConcurrentReconciles: 5,
	})
	if err != nil {
		return fmt.Errorf("failed to construct karpenter_machine_approver controller: %w", err)
	}

	csrFilterFn := func(csr *certificatesv1.CertificateSigningRequest) bool {
		// only reconcile pending CSRs (not approved and not denied).
		if !certificates.IsCertificateRequestPending(csr) {
			return false
		}

		switch csr.Spec.SignerName {
		case certificatesv1.KubeAPIServerClientKubeletSignerName:
			// only reconcile kubernetes.io/kube-apiserver-client-kubelet when it is created by the node bootstrapper
			if csr.Spec.Username != nodeBootstrapperUsername {
				mgr.GetLogger().Info("Ignoring csr because it is not from the node bootstrapper", "csr", csr.Name)
				return false
			}
		case certificatesv1.KubeletServingSignerName:
			if !slices.Contains(csr.Spec.Groups, nodeGroup) {
				mgr.GetLogger().Info("Ignoring csr because it does not have the system:nodes group", "csr", csr.Name)
				return false
			}
		default:
			return false
		}

		return true
	}

	if err := c.Watch(source.Kind(
		mgr.GetCache(),
		&certificatesv1.CertificateSigningRequest{},
		&handler.TypedEnqueueRequestForObject[*certificatesv1.CertificateSigningRequest]{},
		predicate.NewTypedPredicateFuncs(csrFilterFn),
	)); err != nil {
		return fmt.Errorf("failed to watch CertificateSigningRequest: %w", err)
	}

	// Watch NodeClaims so pending kubelet-serving CSRs that arrived before
	// Karpenter populated NodeClaim.Status.NodeName are re-enqueued once the
	// NodeClaim registers its Node.
	if err := c.Watch(source.Kind(
		mgr.GetCache(),
		&karpenterv1.NodeClaim{},
		handler.TypedEnqueueRequestsFromMapFunc(r.mapNodeClaimToCSRs),
		nodeClaimWatchPredicate(),
	)); err != nil {
		return fmt.Errorf("failed to watch NodeClaim: %w", err)
	}

	return nil
}

func isPendingServingCSRForNode(csr *certificatesv1.CertificateSigningRequest, nodeName string) bool {
	return csr != nil &&
		csr.DeletionTimestamp.IsZero() &&
		certificates.IsCertificateRequestPending(csr) &&
		csr.Spec.SignerName == certificatesv1.KubeletServingSignerName &&
		csr.Spec.Username == nodeUsernamePrefix+nodeName &&
		slices.Contains(csr.Spec.Groups, nodeGroup)
}

func nodeClaimWatchPredicate() predicate.TypedPredicate[*karpenterv1.NodeClaim] {
	return predicate.TypedFuncs[*karpenterv1.NodeClaim]{
		CreateFunc: func(e event.TypedCreateEvent[*karpenterv1.NodeClaim]) bool {
			return e.Object != nil && e.Object.Status.NodeName != ""
		},
		UpdateFunc: func(e event.TypedUpdateEvent[*karpenterv1.NodeClaim]) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			return e.ObjectNew.Status.NodeName != "" && e.ObjectOld.Status.NodeName != e.ObjectNew.Status.NodeName
		},
		DeleteFunc: func(event.TypedDeleteEvent[*karpenterv1.NodeClaim]) bool {
			return false
		},
		GenericFunc: func(event.TypedGenericEvent[*karpenterv1.NodeClaim]) bool {
			return false
		},
	}
}

func (r *MachineApproverController) mapNodeClaimToCSRs(ctx context.Context, nodeClaim *karpenterv1.NodeClaim) []ctrl.Request {
	if nodeClaim == nil || nodeClaim.Status.NodeName == "" {
		return nil
	}

	csrList := &certificatesv1.CertificateSigningRequestList{}
	if err := r.client.List(ctx, csrList); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to list CertificateSigningRequests for NodeClaim", "nodeClaim", nodeClaim.Name)
		return nil
	}

	var requests []ctrl.Request
	for i := range csrList.Items {
		csr := &csrList.Items[i]
		if isPendingServingCSRForNode(csr, nodeClaim.Status.NodeName) {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(csr)})
		}
	}

	return requests
}

func (r *MachineApproverController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.Info("Reconciling CSR", "req", req)

	csr := &certificatesv1.CertificateSigningRequest{}
	if err := r.client.Get(ctx, req.NamespacedName, csr); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get csr %s: %w", req.NamespacedName, err)
	}

	// Return early if deleted
	if !csr.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// If a CSR is approved/denied after being added to the queue,
	// but before we reconcile it, trying to approve it will result in an error and cause a loop.
	// Return early if the CSR has been approved/denied externally.
	if !certificates.IsCertificateRequestPending(csr) {
		log.Info("CSR is already processed", "csr", csr.Name)
		return ctrl.Result{}, nil
	}

	ec2ClientFn := r.getEC2Client
	if ec2ClientFn == nil {
		ec2ClientFn = getEC2Client
	}
	ec2Client, err := ec2ClientFn()
	if err != nil {
		return ctrl.Result{}, err
	}

	authorized, err := r.authorize(ctx, csr, ec2Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	if authorized {
		log.Info("Attempting to approve CSR", "csr", csr.Name)
		if err := r.approve(ctx, csr); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to approve csr %s: %w", csr.Name, err)
		}
	}

	return ctrl.Result{}, nil
}

// TODO: include a creation time window for the nodeclaim, the instance and csr triplets and also ratelimit and short circuit approval based on the number of pending CSRs
func (r *MachineApproverController) authorize(ctx context.Context, csr *certificatesv1.CertificateSigningRequest, ec2Client awsapi.EC2API) (bool, error) {
	switch csr.Spec.SignerName {
	case certificatesv1.KubeAPIServerClientKubeletSignerName:
		return r.authorizeClientCSR(ctx, csr, ec2Client)
	case certificatesv1.KubeletServingSignerName:
		return r.authorizeServingCSR(ctx, csr, ec2Client)
	}

	return false, fmt.Errorf("unrecognized signerName %s", csr.Spec.SignerName)
}

func (r *MachineApproverController) authorizeClientCSR(ctx context.Context, csr *certificatesv1.CertificateSigningRequest, ec2Client awsapi.EC2API) (bool, error) {
	x509cr, err := certificates.ParseCSR(csr.Spec.Request)
	if err != nil {
		return false, err
	}

	nodeName := strings.TrimPrefix(x509cr.Subject.CommonName, nodeUsernamePrefix)
	if len(nodeName) == 0 {
		return false, fmt.Errorf("subject common name does not have a valid node name")
	}

	nodeClaims, err := listNodeClaims(ctx, r.client)
	if err != nil {
		return false, err
	}

	filteredNodeClaims := slices.DeleteFunc(nodeClaims, func(claim karpenterv1.NodeClaim) bool {
		// skip if a node is already created for this nodeClaim.
		return claim.Status.NodeName != ""
	})

	dnsNames, err := getEC2InstancesDNSNames(ctx, filteredNodeClaims, ec2Client)
	if err != nil {
		return false, err
	}

	if slices.Contains(dnsNames, nodeName) {
		return true, nil
	}

	return false, nil
}

func (r *MachineApproverController) authorizeServingCSR(ctx context.Context, csr *certificatesv1.CertificateSigningRequest, ec2Client awsapi.EC2API) (bool, error) {
	nodeName := strings.TrimPrefix(csr.Spec.Username, nodeUsernamePrefix)
	if len(nodeName) == 0 {
		return false, fmt.Errorf("csr username does not have a valid node name")
	}

	nodeClaim, err := FindTargetNodeClaim(ctx, r.client, nodeName)
	if err != nil || nodeClaim == nil {
		return false, err
	}

	dnsNames, err := getEC2InstancesDNSNames(ctx, []karpenterv1.NodeClaim{*nodeClaim}, ec2Client)
	if err != nil {
		return false, err
	}

	if slices.Contains(dnsNames, nodeName) {
		return true, nil
	}

	return false, nil
}

func getEC2InstancesDNSNames(ctx context.Context, nodeClaims []karpenterv1.NodeClaim, ec2Client awsapi.EC2API) ([]string, error) {
	ec2InstanceIDs := make([]string, 0, len(nodeClaims))
	for _, claim := range nodeClaims {
		providerID := claim.Status.ProviderID
		instanceID := providerID[strings.LastIndex(providerID, "/")+1:]
		if instanceID == "" {
			continue
		}
		ec2InstanceIDs = append(ec2InstanceIDs, instanceID)
	}

	if len(ec2InstanceIDs) == 0 {
		return nil, nil
	}

	output, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: ec2InstanceIDs,
	})
	if err != nil {
		return nil, err
	}

	dnsNames := []string{}
	for _, reservation := range output.Reservations {
		for _, instance := range reservation.Instances {
			dnsNames = append(dnsNames, aws.ToString(instance.PrivateDnsName))
		}
	}
	return dnsNames, nil
}

func (r *MachineApproverController) approve(ctx context.Context, csr *certificatesv1.CertificateSigningRequest) error {
	csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
		Type:    certificatesv1.CertificateApproved,
		Reason:  "KarpenterCSRApprove",
		Message: "Auto approved by karpenter_machine_approver",
		Status:  corev1.ConditionTrue,
	})

	_, err := r.certClient.CertificateSigningRequests().UpdateApproval(ctx, csr.Name, csr, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("error updating approval for csr: %w", err)
	}

	return nil
}

func getEC2Client() (awsapi.EC2API, error) {
	// AWS_SHARED_CREDENTIALS_FILE and AWS_REGION envvar should be set in operator deployment
	// when reconciling an AWS hosted control plane
	if os.Getenv("AWS_SHARED_CREDENTIALS_FILE") == "" {
		return nil, fmt.Errorf("AWS credentials not set")
	}

	awsSession := awsutil.NewSession(context.Background(), "karpenter-operator", "", "", "", "")
	awsConfig := awsutil.NewConfig()
	ec2Client := ec2.NewFromConfig(*awsSession, func(o *ec2.Options) {
		o.Retryer = awsConfig()
	})
	return ec2Client, nil
}

func listNodeClaims(ctx context.Context, client client.Client) ([]karpenterv1.NodeClaim, error) {
	nodeClaimList := &karpenterv1.NodeClaimList{}
	err := client.List(ctx, nodeClaimList)
	if err != nil {
		return nil, fmt.Errorf("failed to list NodeClaims: %w", err)
	}

	return nodeClaimList.Items, nil
}

func FindTargetNodeClaim(ctx context.Context, client client.Client, nodeName string) (*karpenterv1.NodeClaim, error) {
	nodeClaimList, err := listNodeClaims(ctx, client)
	if err != nil {
		return nil, err
	}

	for _, nodeClaim := range nodeClaimList {
		if nodeClaim.Status.NodeName == nodeName {
			return &nodeClaim, nil
		}
	}
	// don't return error, this CSR could belong to a Hypershift NodePool node.
	return nil, nil
}
