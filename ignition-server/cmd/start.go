package cmd

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/ignition-server/attest"
	"github.com/openshift/hypershift/ignition-server/controllers"
	hyperapi "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/manifests"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/supportedversion"
	"github.com/openshift/hypershift/support/util"

	librarycrypto "github.com/openshift/library-go/pkg/crypto"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cobra"
	"go.uber.org/zap/zapcore"
)

const (
	namespaceEnvVariableName       = "MY_NAMESPACE"
	ignitionServerCACertSecretName = "ignition-server-ca-cert"
	tokenSecretUpdateTimeout       = 10 * time.Second
	attestInitAttemptTimeout       = 5 * time.Second
	attestInitRetryInitialBackoff  = 1 * time.Second
	attestInitRetryMaxBackoff      = 30 * time.Second
)

var (
	// We only match /ignition
	ignPathPattern                       = regexp.MustCompile("^/ignition[^/ ]*$")
	payloadStore                         = controllers.NewPayloadStore()
	getRequestsPerNodePool               = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ign_server_get_request"}, []string{"nodePool"})
	attestRequestsTotal                  = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ign_server_attest_requests_total", Help: "Total number of node attestation requests by platform and result."}, []string{"platform", "result"})
	TokenSecretIgnitionReachedAnnotation = "hypershift.openshift.io/ignition-reached"
)

func init() {
	metrics.Registry.MustRegister(
		getRequestsPerNodePool,
		attestRequestsTotal,
	)
}

func buildTLSConfig(certWatcher *certwatcher.CertWatcher, opts Options) *tls.Config {
	cfg := &tls.Config{
		GetCertificate: certWatcher.GetCertificate,
	}

	if opts.TLSMinVersion != "" {
		minVersion, err := librarycrypto.TLSVersion(opts.TLSMinVersion)
		if err != nil {
			log.Fatalf("invalid TLS min version: %v", err)
		}
		cfg.MinVersion = minVersion
	}

	if len(opts.TLSCipherSuites) > 0 {
		cfg.CipherSuites = librarycrypto.CipherSuitesOrDie(opts.TLSCipherSuites)
	}

	return librarycrypto.SecureTLSConfig(cfg)
}

type Options struct {
	Addr                    string
	CertFile                string
	KeyFile                 string
	RegistryOverrides       map[string]string
	Platform                string
	WorkDir                 string
	MetricsAddr             string
	FeatureGateManifest     string
	TLSMinVersion           string
	TLSCipherSuites         []string
	EnableNodeAttestation   bool
	AttestationCertValidity time.Duration
	AWSIMDSCertsConfigMap   string
}

// This is a https server that enable us to satisfy
// 1 - 1 relation between clusters and ign endpoints.
// It runs a token Secret controller.
// The token Secret controller uses an IgnitionProvider provider implementation
// (e.g. machineConfigServerIgnitionProvider) to keep up to date a payload store in memory.
// The payload store has the structure "NodePool token": "payload".
// A token represents a given cluster version (and in the future also a machine Config) at any given point in time.
// For a request to succeed a token needs to be passed in the Header.
func NewStartCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ignition-server",
		Short: "Starts the ignition server",
	}

	opts := Options{
		Addr:                    "0.0.0.0:9090",
		MetricsAddr:             "0.0.0.0:8080",
		CertFile:                "/var/run/secrets/ignition/serving-cert/tls.crt",
		KeyFile:                 "/var/run/secrets/ignition/serving-cert/tls.key",
		WorkDir:                 "/payloads",
		RegistryOverrides:       map[string]string{},
		AttestationCertValidity: attest.DefaultCertValidity,
	}

	cmd.Flags().StringVar(&opts.Addr, "addr", opts.Addr, "Listen address")
	cmd.Flags().StringVar(&opts.CertFile, "cert-file", opts.CertFile, "Path to the serving cert")
	cmd.Flags().StringVar(&opts.KeyFile, "key-file", opts.KeyFile, "Path to the serving key")
	cmd.Flags().StringToStringVar(&opts.RegistryOverrides, "registry-overrides", map[string]string{}, "registry-overrides contains the source registry string as a key and the destination registry string as value. Images before being applied are scanned for the source registry string and if found the string is replaced with the destination registry string. Format is: sr1=dr1,sr2=dr2")
	cmd.Flags().StringVar(&opts.Platform, "platform", "", "The cloud provider platform name")
	cmd.Flags().StringVar(&opts.WorkDir, "work-dir", opts.WorkDir, "Directory in which to store transient working data")
	cmd.Flags().StringVar(&opts.MetricsAddr, "metrics-addr", opts.MetricsAddr, "The address the metric endpoint binds to.")
	cmd.Flags().StringVar(&opts.FeatureGateManifest, "feature-gate-manifest", opts.FeatureGateManifest, "Path to a rendered featuregates.config.openshift.io/v1 file")
	cmd.Flags().StringVar(&opts.TLSMinVersion, "tls-min-version", "", "Minimum TLS version (e.g., VersionTLS12, VersionTLS13)")
	cmd.Flags().StringSliceVar(&opts.TLSCipherSuites, "tls-cipher-suites", nil, "TLS cipher suites (comma-separated)")
	cmd.Flags().BoolVar(&opts.EnableNodeAttestation, "enable-node-attestation", opts.EnableNodeAttestation, "Enable cryptographic node attestation endpoint (POST /attest) and pre-kubelet Ignition unit injection")
	cmd.Flags().DurationVar(&opts.AttestationCertValidity, "attestation-cert-validity", opts.AttestationCertValidity, "Validity duration for kubelet client certificates minted via node attestation")
	cmd.Flags().StringVar(&opts.AWSIMDSCertsConfigMap, "aws-imds-certs-configmap", opts.AWSIMDSCertsConfigMap, "Optional ConfigMap name in the HCP namespace mapping AWS regions to EC2 RSA-2048 signing cert PEMs")

	cmd.Run = func(cmd *cobra.Command, args []string) {
		ctx, cancel := context.WithCancel(context.Background())
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGINT)
		go func() {
			<-sigs
			cancel()
		}()

		// TODO: Add an fsnotify watcher to cancel the context and trigger a restart
		// if any of the secret data has changed.
		if err := run(ctx, opts); err != nil {
			log.Fatal(err)
		}
	}

	return cmd
}

// setUpPayloadStoreReconciler sets up manager with a TokenSecretReconciler controller
// to keep the PayloadStore up to date.
func setUpPayloadStoreReconciler(ctx context.Context, registryOverrides map[string]string, cloudProvider hyperv1.PlatformType, cacheDir string, metricsAddr string, featureGateManifest string) (ctrl.Manager, error) {
	if os.Getenv(namespaceEnvVariableName) == "" {
		return nil, fmt.Errorf("environment variable %s is empty, this is not supported", namespaceEnvVariableName)
	}

	restConfig := ctrl.GetConfigOrDie()
	restConfig.UserAgent = "ignition-server-manager"
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme: hyperapi.Scheme,
		WebhookServer: webhook.NewServer(webhook.Options{
			Port: 9443,
		}),
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{os.Getenv(namespaceEnvVariableName): {}},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("unable to start manager: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return nil, fmt.Errorf("unable to set up health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return nil, fmt.Errorf("unable to set up ready check: %w", err)
	}

	imageFileCache, err := controllers.NewImageFileCache(cacheDir)
	if err != nil {
		return nil, fmt.Errorf("unable to create image file cache: %w", err)
	}

	imageRegistryOverrides := imageregistry.ConvertImageRegistryOverrideStringToMap(os.Getenv("OPENSHIFT_IMG_OVERRIDES"))
	imageMetaDataProvider := &imageregistry.RegistryClientImageMetadataProvider{}
	imageMetaDataProvider.SetOpenShiftImageRegistryOverrides(imageRegistryOverrides)
	releaseProvider := &releaseinfo.ProviderWithOpenShiftImageRegistryOverridesDecorator{
		Delegate: &releaseinfo.RegistryMirrorProviderDecorator{
			Delegate: &releaseinfo.CachedProvider{
				Inner: &releaseinfo.RegistryClientProvider{},
				Cache: map[string]*releaseinfo.ReleaseImage{},
			},
			RegistryOverrides: registryOverrides,
		},
	}
	releaseProvider.SetOpenShiftImageRegistryOverrides(imageRegistryOverrides)

	if err = (&controllers.TokenSecretReconciler{
		Client:       mgr.GetClient(),
		PayloadStore: payloadStore,
		IgnitionProvider: &controllers.LocalIgnitionProvider{
			ReleaseProvider:       releaseProvider,
			Client:                mgr.GetClient(),
			Namespace:             os.Getenv(namespaceEnvVariableName),
			CloudProvider:         cloudProvider,
			WorkDir:               cacheDir,
			ImageFileCache:        imageFileCache,
			FeatureGateManifest:   featureGateManifest,
			ImageMetadataProvider: imageMetaDataProvider,
		},
	}).SetupWithManager(ctx, mgr); err != nil {
		return nil, fmt.Errorf("unable to create controller: %w", err)
	}

	return mgr, nil
}

func run(ctx context.Context, opts Options) error {
	logger := zap.New(zap.JSONEncoder(func(o *zapcore.EncoderConfig) {
		o.EncodeTime = zapcore.RFC3339TimeEncoder
	}))
	ctrl.SetLogger(logger)
	logger.Info("Starting ignition-server", "version", supportedversion.String())

	certWatcher, err := certwatcher.New(opts.CertFile, opts.KeyFile)
	if err != nil {
		return fmt.Errorf("failed to load serving cert: %w", err)
	}

	mgr, err := setUpPayloadStoreReconciler(ctx, opts.RegistryOverrides, hyperv1.PlatformType(opts.Platform), opts.WorkDir, opts.MetricsAddr, opts.FeatureGateManifest)
	if err != nil {
		return fmt.Errorf("error setting up manager: %w", err)
	}
	if err := mgr.Add(certWatcher); err != nil {
		return fmt.Errorf("failed to add certWatcher to manager: %w", err)
	}
	go func() {
		err := mgr.Start(ctx)
		if err != nil {
			logger.Error(err, "failed to start manager")
		}
	}()

	mgr.GetLogger().Info("Using opts", "opts", fmt.Sprintf("%+v", opts))
	eventRecorder := mgr.GetEventRecorderFor("ignition-server")
	namespace := os.Getenv(namespaceEnvVariableName)
	platform := hyperv1.PlatformType(opts.Platform)

	attestState := startNodeAttestation(ctx, nodeAttestationInitConfig{
		Enabled:               opts.EnableNodeAttestation,
		Namespace:             namespace,
		Platform:              platform,
		AWSIMDSCertsConfigMap: opts.AWSIMDSCertsConfigMap,
		CertValidity:          opts.AttestationCertValidity,
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		PayloadStore:          payloadStore,
		RequestCounter:        attestRequestsTotal,
		Logger:                logger,
		AuditLogger:           mgr.GetLogger().WithName("node-attestation-audit"),
	})

	mux := newHTTPMux(serverMuxConfig{
		BaseContext:      ctx,
		Namespace:        namespace,
		Platform:         platform,
		Client:           mgr.GetClient(),
		PayloadStore:     payloadStore,
		EventRecorder:    eventRecorder,
		AttestationState: attestState,
		CACertProvider: func(reqCtx context.Context) ([]byte, error) {
			caSecret := &corev1.Secret{}
			if err := mgr.GetClient().Get(reqCtx, client.ObjectKey{Namespace: namespace, Name: ignitionServerCACertSecretName}, caSecret); err != nil {
				return nil, err
			}
			caPEM := caSecret.Data[corev1.TLSCertKey]
			if len(caPEM) == 0 {
				return nil, fmt.Errorf("secret %s/%s has empty %s", namespace, ignitionServerCACertSecretName, corev1.TLSCertKey)
			}
			return caPEM, nil
		},
		ProxyConfigProvider: func(reqCtx context.Context) (string, string, error) {
			return proxyConfigFromHCP(reqCtx, mgr.GetClient(), namespace)
		},
	})

	server := http.Server{
		Addr:         opts.Addr,
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		TLSConfig:    buildTLSConfig(certWatcher, opts),
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
	}

	go func() {
		<-ctx.Done()
		if err := server.Shutdown(ctx); err != nil {
			log.Printf("error shutting down server: %s", err)
		}
	}()

	log.Printf("Listening on %s", opts.Addr)
	if err := server.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type nodeAttestationInitConfig struct {
	Enabled               bool
	Namespace             string
	Platform              hyperv1.PlatformType
	AWSIMDSCertsConfigMap string
	CertValidity          time.Duration
	Client                client.Client
	APIReader             client.Reader
	PayloadStore          *controllers.ExpiringCache
	RequestCounter        *prometheus.CounterVec
	Logger                logr.Logger
	AuditLogger           logr.Logger
	AttemptTimeout        time.Duration
	RetryInitialBackoff   time.Duration
	RetryMaxBackoff       time.Duration
}

type nodeAttestationRuntime struct {
	handler  http.Handler
	audience string
}

type nodeAttestationState struct {
	mu           sync.RWMutex
	runtime      *nodeAttestationRuntime
	initializing bool
}

func (s *nodeAttestationState) get() (*nodeAttestationRuntime, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runtime, s.initializing
}

func (s *nodeAttestationState) setReady(rt *nodeAttestationRuntime) {
	s.mu.Lock()
	s.runtime = rt
	s.initializing = false
	s.mu.Unlock()
}

func (s *nodeAttestationState) setDisabled() {
	s.mu.Lock()
	s.runtime = nil
	s.initializing = false
	s.mu.Unlock()
}

func initNodeAttestationOnce(ctx context.Context, cfg nodeAttestationInitConfig) (*nodeAttestationRuntime, bool, error) {
	if !cfg.Enabled {
		return nil, false, nil
	}
	attemptTimeout := cfg.AttemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = attestInitAttemptTimeout
	}
	attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()

	attestor, audience, err := attest.BuildAttestor(attemptCtx, attest.RegistryConfig{
		Client:               cfg.APIReader,
		Namespace:            cfg.Namespace,
		Platform:             cfg.Platform,
		AWSRegionCertsCMName: cfg.AWSIMDSCertsConfigMap,
	})
	if err != nil {
		if errors.Is(err, attest.ErrInvalidAttestationConfig) {
			// Keep legacy /ignition (TLS bootstrap) available when static attestation configuration
			// (such as an invalid AWS IMDS cert override ConfigMap) is invalid.
			cfg.Logger.Error(err, "invalid node attestation configuration; disabling /attest and attestation injection so legacy /ignition remains available", "platform", cfg.Platform)
			return nil, false, err
		}
		cfg.Logger.Error(err, "transient error initializing node attestor; continuing to serve legacy /ignition and retrying in background", "platform", cfg.Platform)
		return nil, true, err
	}
	if attestor == nil {
		cfg.Logger.Info("Node attestation enabled but no native attestor is configured for platform; skipping /attest registration", "platform", cfg.Platform)
		return nil, false, nil
	}
	handler := attest.NewHandler(attest.HandlerConfig{
		Attestor:    attestor,
		Matcher:     attest.NewCAPIMachineMatcher(cfg.Client, cfg.Namespace).WithAPIReader(cfg.APIReader),
		Signer:      attest.NewSecretCertSigner(cfg.Client, cfg.Namespace),
		ReplayGuard: attest.NewLeaseReplayGuard(cfg.Client, cfg.Namespace, cfg.CertValidity),
		ResolveTokenNodePool: func(encodedBearerToken string) (string, bool) {
			val, _, ok := lookupCachedPayload(cfg.PayloadStore, encodedBearerToken)
			if !ok || strings.TrimSpace(val.NodePool) == "" {
				return "", false
			}
			return val.NodePool, true
		},
		CertValidity:   cfg.CertValidity,
		RequestCounter: cfg.RequestCounter,
		AuditLogger:    cfg.AuditLogger,
	})
	return &nodeAttestationRuntime{
		handler:  handler,
		audience: audience,
	}, false, nil
}

func startNodeAttestation(ctx context.Context, cfg nodeAttestationInitConfig) *nodeAttestationState {
	if !cfg.Enabled {
		return nil
	}
	state := &nodeAttestationState{initializing: true}
	rt, retryable, err := initNodeAttestationOnce(ctx, cfg)
	if err == nil && rt != nil {
		state.setReady(rt)
		return state
	}
	if !retryable {
		state.setDisabled()
		return state
	}

	initialBackoff := cfg.RetryInitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = attestInitRetryInitialBackoff
	}
	maxBackoff := cfg.RetryMaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = attestInitRetryMaxBackoff
	}
	if maxBackoff < initialBackoff {
		maxBackoff = initialBackoff
	}

	go func() {
		backoff := initialBackoff
		timer := time.NewTimer(backoff)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				state.setDisabled()
				return
			case <-timer.C:
			}
			rt, retryable, err := initNodeAttestationOnce(ctx, cfg)
			if err == nil && rt != nil {
				cfg.Logger.Info("Node attestation initialized after retry; enabling /attest and attestation injection", "platform", cfg.Platform)
				state.setReady(rt)
				return
			}
			if !retryable {
				state.setDisabled()
				return
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			timer.Reset(backoff)
		}
	}()
	return state
}

func proxyConfigFromHCP(ctx context.Context, c client.Reader, namespace string) (string, string, error) {
	if c == nil || namespace == "" {
		return "", "", nil
	}
	var list hyperv1.HostedControlPlaneList
	if err := c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return "", "", err
	}
	if len(list.Items) == 0 {
		return "", "", nil
	}
	hcp := &list.Items[0]
	if hcp.Spec.Configuration == nil || hcp.Spec.Configuration.Proxy == nil {
		return "", "", nil
	}
	proxyCfg := globalconfig.ProxyConfig()
	globalconfig.ReconcileProxyConfigWithStatus(proxyCfg, hcp)
	return proxyCfg.Status.HTTPSProxy, proxyCfg.Status.NoProxy, nil
}

type serverMuxConfig struct {
	BaseContext           context.Context
	Namespace             string
	Platform              hyperv1.PlatformType
	Client                client.Client
	PayloadStore          *controllers.ExpiringCache
	EventRecorder         record.EventRecorder
	AttestationState      *nodeAttestationState
	EnableNodeAttestation bool
	AttestHandler         http.Handler
	AttestationAudience   string
	CACertProvider        func(ctx context.Context) ([]byte, error)
	ProxyConfigProvider   func(ctx context.Context) (httpsProxy, noProxy string, err error)
}

func newHTTPMux(cfg serverMuxConfig) http.Handler {
	attestState := cfg.AttestationState
	if attestState == nil && cfg.EnableNodeAttestation && cfg.AttestHandler != nil {
		attestState = &nodeAttestationState{
			runtime: &nodeAttestationRuntime{
				handler:  cfg.AttestHandler,
				audience: cfg.AttestationAudience,
			},
		}
	}

	mux := http.NewServeMux()
	if attestState != nil {
		mux.HandleFunc("/attest", func(w http.ResponseWriter, r *http.Request) {
			rt, initializing := attestState.get()
			if rt != nil && rt.handler != nil {
				rt.handler.ServeHTTP(w, r)
				return
			}
			if initializing {
				http.Error(w, "Node attestation initializing", http.StatusServiceUnavailable)
				return
			}
			http.NotFound(w, r)
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("User Agent: %s. Requested: %s", r.Header.Get("User-Agent"), r.URL.Path)

		tokenSecret := manifests.TokenSecret(cfg.Namespace,
			util.ParseNamespacedName(r.Header.Get("NodePool")).Name,
			r.Header.Get("TargetConfigVersionHash"))

		if !ignPathPattern.MatchString(r.URL.Path) {
			// No pattern matched; send 404 response.
			log.Printf("Path not found: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}

		// Authorize the request against the token
		const bearerPrefix = "Bearer "
		auth := r.Header.Get("Authorization")
		n := len(bearerPrefix)
		if len(auth) < n || auth[:n] != bearerPrefix {
			log.Printf("Invalid Authorization header value prefix")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			cfg.EventRecorder.Event(tokenSecret, corev1.EventTypeWarning, "GetPayloadFailed", "Bad header")
			return
		}
		encodedToken := auth[n:]
		value, validBase64, ok := lookupCachedPayload(cfg.PayloadStore, encodedToken)
		if !validBase64 {
			log.Printf("Invalid token value")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			cfg.EventRecorder.Event(tokenSecret, corev1.EventTypeWarning, "GetPayloadFailed", "Token invalid")
			return
		}
		if !ok {
			// We return a 5xx here to give ignition the chance to backoff and retry if the machine request happens
			// before the content is cached for this token.
			// https://coreos.github.io/ignition/operator-notes/#http-backoff-and-retry
			log.Printf("Token not found")
			http.Error(w, "Token not found", http.StatusNetworkAuthenticationRequired)
			cfg.EventRecorder.Event(tokenSecret, corev1.EventTypeWarning, "GetPayloadFailed", "Token not found in cache")
			return
		}

		if err := util.SanitizeIgnitionPayload(value.Payload); err != nil {
			log.Printf("Invalid ignition payload: %s", err)
			http.Error(w, "Invalid ignition payload", http.StatusInternalServerError)
			return
		}

		payloadToServe := value.Payload
		if rt, _ := attestState.get(); rt != nil && rt.handler != nil && cfg.CACertProvider != nil && r.Host != "" && cfg.Platform != "" {
			if caPEM, err := cfg.CACertProvider(r.Context()); err != nil {
				log.Printf("WARN: failed to load ignition-server CA cert for node attestation injection (failing open): %v", err)
			} else {
				var httpsProxy, noProxy string
				var proxyErr error
				if cfg.ProxyConfigProvider != nil {
					httpsProxy, noProxy, proxyErr = cfg.ProxyConfigProvider(r.Context())
				}
				if proxyErr != nil {
					log.Printf("WARN: failed to load proxy config for node attestation injection (failing open): %v", proxyErr)
				} else if injected, err := attest.InjectAttestation(payloadToServe, attest.InjectionConfig{
					AttestURL:   "https://" + r.Host + "/attest",
					Audience:    rt.audience,
					CACertPEM:   caPEM,
					BearerToken: encodedToken,
					Platform:    cfg.Platform,
					HTTPSProxy:  httpsProxy,
					NoProxy:     noProxy,
				}); err != nil {
					log.Printf("WARN: failed to inject node attestation unit into ignition payload (failing open): %v", err)
				} else {
					payloadToServe = injected
				}
			}
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(payloadToServe); err != nil {
			log.Printf("Failed to write ignition payload: %s", err)
			return
		}

		cfg.EventRecorder.Event(tokenSecret, corev1.EventTypeNormal, "GetPayload", "")
		getRequestsPerNodePool.WithLabelValues(r.Header.Get("NodePool")).Inc()

		// Annotate tokenSecret so NodePool controller can set a condition based on it.
		// Use a short, bounded context detached from client disconnect so the update completes
		// even if the worker closes the connection right after reading the payload.
		baseCtx := cfg.BaseContext
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		statusCtx, cancel := context.WithTimeout(baseCtx, tokenSecretUpdateTimeout)
		defer cancel()
		if err := cfg.Client.Get(statusCtx, client.ObjectKeyFromObject(tokenSecret), tokenSecret); err != nil {
			log.Printf("Failed to get tokenSecret resource: %q: %s", client.ObjectKeyFromObject(tokenSecret).String(), err)
		} else {
			if tokenSecret.Annotations == nil {
				tokenSecret.Annotations = map[string]string{}
			}
			tokenSecret.Annotations[TokenSecretIgnitionReachedAnnotation] = "True"
			if err := cfg.Client.Update(statusCtx, tokenSecret); err != nil {
				log.Printf("Failed to update tokenSecret: %q: %s", tokenSecret.Name, err)
			}
		}
	})
	mux.HandleFunc("/healthz", func(http.ResponseWriter, *http.Request) {})
	return mux
}

func lookupCachedPayload(store *controllers.ExpiringCache, encodedToken string) (val controllers.CacheValue, validBase64 bool, found bool) {
	decodedToken, err := base64.StdEncoding.DecodeString(encodedToken)
	if err != nil {
		return controllers.CacheValue{}, false, false
	}
	val, found = store.Get(string(decodedToken))
	return val, true, found
}
