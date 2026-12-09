package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/config"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	guestAdminKubeconfigName = "service-network-admin-kubeconfig"
	guestServiceAccountNS    = "kube-system"
	guestTokenKey            = "token"
	guestOwnerAnnotation     = "hypershift.openshift.io/diagnostics-hosted-control-plane-uid"
	guestTokenRenewAfter     = "hypershift.openshift.io/diagnostics-token-renew-after"
	// guestTokenLifetime is the TTL of the minted guest token. The controller
	// re-mints at 4/5 of the remaining lifetime (recorded in guestTokenRenewAfter)
	// and the reconciler requeues at most every maxMaintenanceInterval. That cap
	// must stay below the renewal point so the refreshed token is written to the
	// mounted Secret, and picked up after kubelet Secret-sync latency, before the
	// previous token expires.
	guestTokenLifetime    = 15 * time.Minute
	guestBootstrapTimeout = 20 * time.Second
	guestRequestTimeout   = 3 * time.Second
)

func reconcileGuestCredentials(ctx context.Context, mc client.Client, hcp *hyperv1.HostedControlPlane) (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, guestBootstrapTimeout)
	defer cancel()

	adminConfig, err := guestAdminConfig(ctx, mc, hcp)
	if err != nil {
		return "", 0, err
	}
	kubeconfig, err := observerKubeconfig(adminConfig)
	if err != nil {
		return "", 0, fmt.Errorf("encode diagnostics guest kubeconfig: %w", err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(kubeconfig))

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: guestKubeconfigName}}
	err = mc.Get(ctx, client.ObjectKeyFromObject(secret), secret)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return "", 0, fmt.Errorf("read diagnostics guest credential Secret: %w", err)
	}
	ownerRef := metav1.NewControllerRef(hcp, hyperv1.SchemeGroupVersion.WithKind("HostedControlPlane"))
	ownerRef.BlockOwnerDeletion = ptr.To(false)
	if exists {
		if !isGuestCredentialOwnedBy(secret, hcp) {
			return "", 0, fmt.Errorf("diagnostics guest credential Secret belongs to a different owner")
		}
		renewAt, _ := time.Parse(time.RFC3339Nano, secret.Annotations[guestTokenRenewAfter])
		if remaining := time.Until(renewAt); remaining > 0 && bytes.Equal(secret.Data[guestKubeconfigKey], kubeconfig) && len(secret.Data[guestTokenKey]) > 0 {
			return digest, remaining, nil
		}
	}

	httpClient, guest, err := guestCredentialClients(adminConfig)
	if err != nil {
		return "", 0, err
	}
	if err := ensureGuestCredentialRBAC(ctx, guest, hcp); err != nil {
		return "", 0, err
	}
	clientset, err := kubernetes.NewForConfigAndClient(adminConfig, httpClient)
	if err != nil {
		return "", 0, fmt.Errorf("create guest token client: %w", err)
	}
	// The guest API server defaults the audience to its configured API audience.
	request := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
		ExpirationSeconds: ptr.To(int64(guestTokenLifetime / time.Second)),
	}}
	issued, err := clientset.CoreV1().ServiceAccounts(guestServiceAccountNS).CreateToken(ctx, guestCredentialResourceName(hcp), request, metav1.CreateOptions{})
	if err != nil {
		return "", 0, fmt.Errorf("mint diagnostics guest token: %w", err)
	}
	now := time.Now()
	remaining := issued.Status.ExpirationTimestamp.Sub(now)
	if issued.Status.Token == "" || remaining <= 0 {
		return "", 0, fmt.Errorf("guest API returned an empty or expired diagnostics token")
	}
	renewAt := now.Add(remaining * 4 / 5)

	before := secret.DeepCopy()
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Annotations[guestTokenRenewAfter] = renewAt.Format(time.RFC3339Nano)
	secret.Type = corev1.SecretTypeOpaque
	secret.Data = map[string][]byte{guestKubeconfigKey: kubeconfig, guestTokenKey: []byte(issued.Status.Token)}
	if exists {
		err = mc.Patch(ctx, secret, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	} else {
		secret.OwnerReferences = []metav1.OwnerReference{*ownerRef}
		err = mc.Create(ctx, secret)
	}
	if err != nil {
		return "", 0, fmt.Errorf("store diagnostics guest credential in the control plane namespace: %s", apierrors.ReasonForError(err))
	}
	return digest, time.Until(renewAt), nil
}

func removeGuestCredentials(ctx context.Context, mc client.Client, hcp *hyperv1.HostedControlPlane) error {
	ctx, cancel := context.WithTimeout(ctx, guestBootstrapTimeout)
	defer cancel()
	adminConfig, err := guestAdminConfig(ctx, mc, hcp)
	if err != nil {
		return err
	}
	_, guest, err := guestCredentialClients(adminConfig)
	if err != nil {
		return err
	}
	var cleanupErrs []error
	name := guestCredentialResourceName(hcp)
	for _, object := range []client.Object{
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: guestServiceAccountNS, Name: name}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
	} {
		key := client.ObjectKeyFromObject(object)
		if err := guest.Get(ctx, key, object); err != nil {
			if !apierrors.IsNotFound(err) {
				cleanupErrs = append(cleanupErrs, fmt.Errorf("read guest credential resource %T %s for cleanup: %w", object, key, err))
			}
			continue
		}
		if object.GetAnnotations()[guestOwnerAnnotation] != string(hcp.UID) {
			continue
		}
		preconditions := client.Preconditions{UID: ptr.To(object.GetUID()), ResourceVersion: ptr.To(object.GetResourceVersion())}
		if err := guest.Delete(ctx, object, preconditions); err != nil && !apierrors.IsNotFound(err) {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("delete guest credential resource %T %s: %w", object, key, err))
		}
	}
	return errors.Join(cleanupErrs...)
}

// Use the existing administrator credential only in the trusted management
// controller. Construct the address from the current HCP identity and use only
// the embedded TLS material from the fixed source Secret.
func guestAdminConfig(ctx context.Context, mc client.Client, hcp *hyperv1.HostedControlPlane) (*rest.Config, error) {
	if hcp.UID == "" || hcp.Namespace == "" || len(validation.IsDNS1123Label(hcp.Namespace)) != 0 {
		return nil, fmt.Errorf("diagnostics guest authentication requires a live hosted control plane in a valid namespace")
	}
	source := &corev1.Secret{}
	if err := mc.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: guestAdminKubeconfigName}, source); err != nil {
		return nil, fmt.Errorf("read guest API bootstrap credential: %w", err)
	}
	if !isGuestCredentialOwnedBy(source, hcp) {
		return nil, fmt.Errorf("guest API bootstrap credential belongs to a different owner")
	}
	loaded, err := clientcmd.Load(source.Data[config.KubeconfigKey])
	if err != nil {
		return nil, fmt.Errorf("invalid guest API bootstrap kubeconfig")
	}
	activeContext := loaded.Contexts[loaded.CurrentContext]
	if activeContext == nil {
		return nil, fmt.Errorf("guest API bootstrap kubeconfig has no current context")
	}
	cluster := loaded.Clusters[activeContext.Cluster]
	identity := loaded.AuthInfos[activeContext.AuthInfo]
	if cluster == nil || identity == nil || cluster.InsecureSkipTLSVerify || !x509.NewCertPool().AppendCertsFromPEM(cluster.CertificateAuthorityData) || len(identity.ClientCertificateData) == 0 || len(identity.ClientKeyData) == 0 {
		return nil, fmt.Errorf("guest API bootstrap kubeconfig requires embedded CA and client certificate credentials")
	}
	port := config.KASSVCPort
	if hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
		port = config.KASSVCIBMCloudPort
	}
	return &rest.Config{
		Host: "https://" + net.JoinHostPort(cpomanifests.KubeAPIServerServiceName+"."+hcp.Namespace+".svc", strconv.Itoa(port)),
		TLSClientConfig: rest.TLSClientConfig{
			CAData:   cluster.CertificateAuthorityData,
			CertData: identity.ClientCertificateData,
			KeyData:  identity.ClientKeyData,
		},
		Proxy:     func(*http.Request) (*url.URL, error) { return nil, nil },
		Timeout:   guestRequestTimeout,
		UserAgent: resourceName,
	}, nil
}

func isGuestCredentialOwnedBy(object metav1.Object, hcp *hyperv1.HostedControlPlane) bool {
	owner := metav1.GetControllerOf(object)
	return owner != nil && owner.UID == hcp.UID && owner.Kind == "HostedControlPlane" && owner.Name == hcp.Name
}

func guestCredentialClients(config *rest.Config) (*http.Client, client.Client, error) {
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, nil, fmt.Errorf("initialize guest API bootstrap TLS client")
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	guest, err := client.New(config, client.Options{HTTPClient: httpClient, Scheme: kubescheme.Scheme})
	if err != nil {
		return nil, nil, fmt.Errorf("create guest credential bootstrap client: %w", err)
	}
	return httpClient, guest, nil
}

func observerKubeconfig(adminConfig *rest.Config) ([]byte, error) {
	kubeconfig := clientcmdapi.NewConfig()
	kubeconfig.Clusters[resourceName] = &clientcmdapi.Cluster{Server: adminConfig.Host, CertificateAuthorityData: adminConfig.CAData}
	kubeconfig.AuthInfos[resourceName] = &clientcmdapi.AuthInfo{TokenFile: path.Join(guestKubeconfigDir, guestTokenKey)}
	kubeconfig.Contexts[resourceName] = &clientcmdapi.Context{Cluster: resourceName, AuthInfo: resourceName}
	kubeconfig.CurrentContext = resourceName
	return clientcmd.Write(*kubeconfig)
}

func ensureGuestCredentialRBAC(ctx context.Context, guest client.Client, hcp *hyperv1.HostedControlPlane) error {
	name := guestCredentialResourceName(hcp)
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: guestServiceAccountNS, Name: name}}
	if err := ensureGuestCredentialObject(ctx, guest, hcp, account, func() {
		account.AutomountServiceAccountToken = ptr.To(false)
	}); err != nil {
		return err
	}
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := ensureGuestCredentialObject(ctx, guest, hcp, role, func() {
		role.AggregationRule = nil
		role.Rules = []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"nodes", "pods"}, Verbs: []string{"list"}},
			{APIGroups: []string{"policy"}, Resources: []string{"poddisruptionbudgets"}, Verbs: []string{"list"}},
		}
	}); err != nil {
		return err
	}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	return ensureGuestCredentialObject(ctx, guest, hcp, binding, func() {
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}
		binding.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: guestServiceAccountNS, Name: name}}
	})
}

func guestCredentialResourceName(hcp *hyperv1.HostedControlPlane) string {
	// A restored guest can still contain RBAC from an older hosted control
	// plane. The new instance provisions its own identity in that guest.
	uidHash := sha256.Sum256([]byte(hcp.UID))
	return fmt.Sprintf("%s-%x", resourceName, uidHash[:6])
}

func ensureGuestCredentialObject(ctx context.Context, guest client.Client, hcp *hyperv1.HostedControlPlane, object client.Object, mutate func()) error {
	_, err := controllerutil.CreateOrUpdate(ctx, guest, object, func() error {
		annotations := object.GetAnnotations()
		if object.GetResourceVersion() != "" && annotations[guestOwnerAnnotation] != string(hcp.UID) {
			return fmt.Errorf("resource belongs to a different owner")
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[guestOwnerAnnotation] = string(hcp.UID)
		object.SetAnnotations(annotations)
		mutate()
		return nil
	})
	if err != nil {
		return fmt.Errorf("reconcile guest credential resource %T %s: %w", object, client.ObjectKeyFromObject(object), err)
	}
	return nil
}
