package tokenminter

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/openshift/hypershift/support/supportedversion"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/spf13/cobra"
)

type options struct {
	serviceAccountNamespace            string
	serviceAccountName                 string
	tokenAudience                      string
	tokenFile                          string
	kubeconfigPath                     string
	kubeconfigSecretName               string
	kubeconfigSecretNamespace          string
	oneshot                            bool
	bootstrapSigningKeySecretName      string
	bootstrapSigningKeySecretNamespace string
	bootstrapIssuerURL                 string
}

const (
	ErrorRetryPeriod           = 10 * time.Second
	BootstrapRetryPeriod       = 2 * time.Second
	defaultBootstrapTokenTTL   = time.Hour
	serviceSignerPrivateKeyKey = "service-account.key"
)

func NewStartCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token-minter",
		Short: "Mint ServiceAccount tokens to the filesystem for ServiceAccounts in a tenant cluster.",
		Long: `Components running on the service cluster with connectivity to tenant clusters need to run
with a ServiceAccount in the tenant cluster to follow security best practices. However, due
to the service/tenant cluster split, Pods in the service cluster can't simply annotate their
specs with serviceAccountName like they would normally. Instead, a sidecar container running
this tool is added to Pods in the service cluster to provide the necessary tokens.

This tool will reach out to the tenant cluster identified with --kubeconfig or with
--kubeconfig-secret-name{,space}, creating tokens for the ServiceAccount identified with
--service-account-name{,space} and writing them to disk. We have to request the creation
of tokens ourselves as, by default, Kubernetes will no longer do this for ServiceAccounts.
This tool must run in a side-car to the Pod it is providing tokens to as it will continually
refresh the token as it expires.`,
	}
	var opts options

	cmd.Flags().StringVar(&opts.serviceAccountNamespace, "service-account-namespace", "kube-system", "namespace of the service account for which to mint a token")
	cmd.Flags().StringVar(&opts.serviceAccountName, "service-account-name", "", "name of the service account for which to mint a token")
	cmd.Flags().StringVar(&opts.tokenAudience, "token-audience", "openshift", "audience for the token")
	cmd.Flags().StringVar(&opts.tokenFile, "token-file", "/var/run/secrets/openshift/serviceaccount/token", "path to the file where the token will be written")
	cmd.Flags().StringVar(&opts.kubeconfigPath, "kubeconfig", "/etc/kubernetes/kubeconfig", "path to the kubeconfig file")
	cmd.Flags().StringVar(&opts.kubeconfigSecretName, "kubeconfig-secret-name", "", "name of a secret containing a kubeconfig key")
	cmd.Flags().StringVar(&opts.kubeconfigSecretNamespace, "kubeconfig-secret-namespace", "", "namespace of a secret containing a kubeconfig key")
	cmd.Flags().BoolVar(&opts.oneshot, "oneshot", false, "Exit after minting the token")
	cmd.Flags().StringVar(&opts.bootstrapSigningKeySecretName, "bootstrap-signing-key-secret-name", "", "name of a management-cluster secret containing the SA signing key for offline bootstrap JWT minting when the tenant KAS is unreachable")
	cmd.Flags().StringVar(&opts.bootstrapSigningKeySecretNamespace, "bootstrap-signing-key-secret-namespace", "", "namespace of the management-cluster secret containing the SA signing key for offline bootstrap JWT minting")
	cmd.Flags().StringVar(&opts.bootstrapIssuerURL, "bootstrap-issuer-url", "", "OIDC issuer URL used as the iss claim for offline bootstrap JWT minting")

	_ = cmd.MarkFlagRequired("service-account-namespace")
	_ = cmd.MarkFlagRequired("service-account-name")

	cmd.Run = func(cmd *cobra.Command, args []string) {
		ctx, cancel := context.WithCancel(cmd.Context())

		log.Printf("Starting token minter. Version = %s\n", supportedversion.String())

		if _, err := opts.validateBootstrapOptions(); err != nil {
			log.Fatalln(err)
		}

		c := make(chan os.Signal, 2)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-c
			cancel()
			<-c
			os.Exit(1) // second signal. Exit directly.
		}()

		m := newMinter(opts)

		if opts.oneshot {
			if _, err := m.mintOnce(ctx); err != nil {
				log.Fatalln(err)
			}
			os.Exit(0)
		}

		var renewDuration time.Duration
		for {
			select {
			case <-time.After(renewDuration):
				log.Println("minting token")
				delay, err := m.mintOnce(ctx)
				if err != nil {
					log.Println("error minting token, will retry in", delay.String(), err)
				} else {
					log.Println("renew delay set for", delay.String())
				}
				renewDuration = delay
			case <-ctx.Done():
				return
			}
		}
	}

	return cmd
}

func (o options) validateBootstrapOptions() (bool, error) {
	setCount := 0
	if o.bootstrapSigningKeySecretName != "" {
		setCount++
	}
	if o.bootstrapSigningKeySecretNamespace != "" {
		setCount++
	}
	if o.bootstrapIssuerURL != "" {
		setCount++
	}
	switch setCount {
	case 0:
		return false, nil
	case 3:
		return true, nil
	default:
		return false, fmt.Errorf("all of --bootstrap-signing-key-secret-name, --bootstrap-signing-key-secret-namespace, and --bootstrap-issuer-url must be set together")
	}
}

func renewDurationFromExpiration(expirationTimestamp metav1.Time) time.Duration {
	return renewDurationFrom(expirationTimestamp.Time, time.Now())
}

func renewDurationFrom(expiration, now time.Time) time.Duration {
	// kubelet waits until 80% of valid time has passed to renew
	// https://github.com/kubernetes/kubernetes/blob/047a6b9f861b2cc9dd2eea77da752ac398e7546f/pkg/kubelet/token/token_manager.go#L186
	return time.Duration(expiration.Sub(now).Nanoseconds() * 80 / 100)
}

type minter struct {
	opts                  options
	now                   func() time.Time
	bootstrapTTL          time.Duration
	bootstrapExpiration   time.Time
	mintFromKAS           func(ctx context.Context) (string, metav1.Time, error)
	fetchSigningKeySecret func(ctx context.Context) (*corev1.Secret, error)
}

func newMinter(opts options) *minter {
	return &minter{
		opts:         opts,
		now:          time.Now,
		bootstrapTTL: defaultBootstrapTokenTTL,
		mintFromKAS: func(ctx context.Context) (string, metav1.Time, error) {
			return mintTokenFromKAS(ctx, opts)
		},
		fetchSigningKeySecret: func(ctx context.Context) (*corev1.Secret, error) {
			return fetchInClusterSecret(ctx, opts.bootstrapSigningKeySecretNamespace, opts.bootstrapSigningKeySecretName)
		},
	}
}

func (m *minter) mintOnce(ctx context.Context) (time.Duration, error) {
	bootstrapEnabled, err := m.opts.validateBootstrapOptions()
	if err != nil {
		return ErrorRetryPeriod, err
	}

	token, expirationTimestamp, kasErr := m.mintFromKAS(ctx)
	if kasErr == nil {
		if err := writeTokenFileAtomic(m.opts.tokenFile, token); err != nil {
			return ErrorRetryPeriod, err
		}
		m.bootstrapExpiration = time.Time{}
		log.Println("Successfully wrote token to", m.opts.tokenFile)
		return renewDurationFrom(expirationTimestamp.Time, m.now()), nil
	}

	if !bootstrapEnabled {
		return ErrorRetryPeriod, kasErr
	}

	now := m.now()
	ttl := m.bootstrapTTL
	if ttl <= 0 {
		ttl = defaultBootstrapTokenTTL
	}
	if !m.bootstrapExpiration.IsZero() && m.bootstrapExpiration.Sub(now) > ttl/5 {
		log.Println("KAS still unreachable; retaining active offline bootstrap token until KAS is ready:", kasErr)
		return ErrorRetryPeriod, nil
	}

	secret, bootstrapErr := m.fetchSigningKeySecret(ctx)
	if bootstrapErr != nil {
		retryPeriod := ErrorRetryPeriod
		if m.bootstrapExpiration.IsZero() {
			// Initial bootstrap before any token exists on disk: retry quickly so
			// pods pick up sa-signing-key as soon as CPO writes it.
			retryPeriod = BootstrapRetryPeriod
		}
		return retryPeriod, fmt.Errorf("failed to mint token from KAS (%w) and offline bootstrap fallback failed: %w", kasErr, bootstrapErr)
	}
	privKeyPEM, ok := secret.Data[serviceSignerPrivateKeyKey]
	if !ok || len(privKeyPEM) == 0 {
		retryPeriod := ErrorRetryPeriod
		if m.bootstrapExpiration.IsZero() {
			retryPeriod = BootstrapRetryPeriod
		}
		return retryPeriod, fmt.Errorf("failed to mint token from KAS (%w) and offline bootstrap signing key secret %s/%s is missing key %q",
			kasErr, m.opts.bootstrapSigningKeySecretNamespace, m.opts.bootstrapSigningKeySecretName, serviceSignerPrivateKeyKey)
	}
	defer clear(privKeyPEM)

	bootstrapToken, bootstrapExp, signErr := signBootstrapJWT(
		privKeyPEM,
		m.opts.bootstrapIssuerURL,
		m.opts.serviceAccountNamespace,
		m.opts.serviceAccountName,
		m.opts.tokenAudience,
		now,
		ttl,
	)
	if signErr != nil {
		return ErrorRetryPeriod, fmt.Errorf("failed to mint token from KAS (%w) and offline bootstrap signing failed: %w", kasErr, signErr)
	}

	if err := writeTokenFileAtomic(m.opts.tokenFile, bootstrapToken); err != nil {
		return ErrorRetryPeriod, err
	}
	m.bootstrapExpiration = bootstrapExp
	log.Printf("Successfully wrote offline bootstrap token to %s (KAS unreachable: %v); will upgrade when KAS is ready\n", m.opts.tokenFile, kasErr)
	return ErrorRetryPeriod, nil
}

func fetchInClusterSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get in-cluster config: %w", err)
	}
	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to make kube client: %w", err)
	}
	apiContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	secret, err := kubeClient.CoreV1().Secrets(namespace).Get(apiContext, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get secret %s/%s: %w", namespace, name, err)
	}
	return secret, nil
}

func mintTokenFromKAS(ctx context.Context, opts options) (string, metav1.Time, error) {
	var restConfig *rest.Config
	if opts.kubeconfigSecretName != "" && opts.kubeconfigSecretNamespace != "" {
		secret, err := fetchInClusterSecret(ctx, opts.kubeconfigSecretNamespace, opts.kubeconfigSecretName)
		if err != nil {
			return "", metav1.Time{}, fmt.Errorf("failed to get kubeconfig secret: %w", err)
		}
		kubeconfigBytes, ok := secret.Data["kubeconfig"]
		if !ok {
			return "", metav1.Time{}, fmt.Errorf("kubeconfig secret does not have a kubeconfig key")
		}
		restConfig, err = clientcmd.RESTConfigFromKubeConfig(kubeconfigBytes)
		if err != nil {
			return "", metav1.Time{}, fmt.Errorf("invalid kubeconfig: %w", err)
		}
	} else {
		loadingRules := clientcmd.ClientConfigLoadingRules{ExplicitPath: opts.kubeconfigPath}
		clientConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(&loadingRules, &clientcmd.ConfigOverrides{})
		var err error
		restConfig, err = clientConfig.ClientConfig()
		if err != nil {
			return "", metav1.Time{}, fmt.Errorf("failed to get client config: %w", err)
		}
	}

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return "", metav1.Time{}, fmt.Errorf("failed to get guest kube client: %w", err)
	}

	// Get the service account
	apiContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	serviceAccountExists := false
	serviceAccount, err := clientset.CoreV1().ServiceAccounts(opts.serviceAccountNamespace).Get(apiContext, opts.serviceAccountName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return "", metav1.Time{}, fmt.Errorf("failed to get serviceaccount: %w", err)
		}
	} else {
		serviceAccountExists = true
	}

	if serviceAccountExists {
		log.Println("Found existing service account", serviceAccount.GetName())
	} else {
		serviceAccount = &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name: opts.serviceAccountName,
			},
		}
		// Create the service account
		apiContext, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		serviceAccount, err = clientset.CoreV1().ServiceAccounts(opts.serviceAccountNamespace).Create(apiContext, serviceAccount, metav1.CreateOptions{})
		if err != nil {
			if apierrors.IsAlreadyExists(err) {
				log.Println("Service account already exists", serviceAccount.GetName())
			} else {
				return "", metav1.Time{}, fmt.Errorf("failed to create serviceaccount: %w", err)
			}
		} else {
			log.Println("Created service account", serviceAccount.GetName())
		}
	}

	treq := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences: []string{opts.tokenAudience},
		},
	}

	// Create the service account token
	apiContext, cancel = context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	token, err := clientset.CoreV1().ServiceAccounts(serviceAccount.GetNamespace()).CreateToken(apiContext, serviceAccount.GetName(), treq, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			log.Println("Token already exists", token.GetName())
		} else {
			return "", metav1.Time{}, fmt.Errorf("failed to create token: %w", err)
		}
	} else {
		log.Println("Created service account token for service account", serviceAccount.GetName())
	}

	return token.Status.Token, token.Status.ExpirationTimestamp, nil
}
