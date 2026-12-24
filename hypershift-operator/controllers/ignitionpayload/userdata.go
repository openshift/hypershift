package ignitionpayload

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/clarketm/json"
	ignitionapi "github.com/coreos/ignition/v2/config/v3_2/types"
)

const (
	// userData Secret keys, matching the pointer-ignition contract CAPI consumes at first boot.
	userDataValueKey             = "value"
	userDataDisableTemplatingKey = "disableTemplating"

	// tokenIssuedAtAnnotation records when the userData Secret's token was last minted, so the
	// re-issue timer re-mints only once the token is past half its TTL.
	tokenIssuedAtAnnotation = "hypershift.openshift.io/ignition-payload-token-issued-at"

	// nodePoolAnnotation is the back-reference annotation (namespace/name) from the IgnitionPayload CR
	// to its NodePool. It matches the NodePool controller's and the consumer's nodePoolAnnotation, and
	// is propagated onto the authored userData Secret so the NodePool controller's Secret watch maps
	// the Secret's events — token re-issues in particular — to the owning NodePool, whose
	// steady-state adoption then copies the refreshed content into the adopted legacy-named alias.
	nodePoolAnnotation = "hypershift.openshift.io/nodePool"

	// defaultTokenTTL is how long a minted bearer token is valid. The re-issue timer re-mints at half
	// the TTL so a future CAPI instance created hours after the rollout still boots with a valid token.
	// CAPI bakes the token into an instance at creation, so the token can already be up to TTL/2 old
	// then; the instance's creation→first-fetch budget is therefore at least TTL/2 (6h), in line with
	// the legacy ignition-server's rotation (11h TTL, rotated at half). An instance that misses the
	// budget gets a terminal 401 and must be replaced (it cannot be re-issued bootstrap data).
	defaultTokenTTL = 12 * time.Hour
)

// reissueRetainedTokens keeps the token of every retained generation fresh, so a machine created
// from any MachineSet still referencing one of them boots with a valid token. It starts with
// current, which new machines use, and tries every generation even when one fails. It records in
// rec.currentUserDataReady whether the current generation's Secret was ensured.
func (r *Reconciler) reissueRetainedTokens(ctx context.Context, rec *generatorReconcile) error {
	cr := rec.cr
	current := cr.Status.Current.RolloutGeneration
	if current == 0 {
		return nil
	}
	oldest := cr.Status.OldestRetainedRolloutGeneration
	if oldest == 0 {
		oldest = current
	}
	var errs []error
	for g := current; g >= oldest; g-- {
		if _, err := r.ensureUserDataSecret(ctx, rec, g); err != nil {
			errs = append(errs, fmt.Errorf("failed to re-issue the token for generation %d: %w", g, err))
		} else if g == current {
			rec.currentUserDataReady = true
		}
	}
	return errors.Join(errs...)
}

// ensureUserDataSecret creates-or-updates the CR-owned pointer-ignition userData Secret named
// <ignitionpayload-name>-<rolloutGeneration>. It mints a fresh token only when the Secret is missing
// or its token is past half its TTL, so re-issue never churns on every reconcile and never advances
// serving identity (the name, path, and header stay the same). The NodePool back-reference
// annotation is propagated from the CR on every pass — including token re-issues, whose content
// change is otherwise invisible to the NodePool controller: the canonical Secret carries no
// controller-generation event mapping of its own, so the annotation is what lets the NodePool
// controller's Secret watch enqueue the owning NodePool and refresh its adopted alias. It returns
// the Secret name.
func (r *Reconciler) ensureUserDataSecret(ctx context.Context, rec *generatorReconcile, rolloutGeneration int64) (string, error) {
	cr := rec.cr
	name := userDataSecretName(cr.Name, rolloutGeneration)
	secret := &corev1.Secret{}
	secret.Namespace = cr.Namespace
	secret.Name = name

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if err := controllerutil.SetControllerReference(cr, secret, r.Scheme()); err != nil {
			return err
		}
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		if ref, ok := cr.Annotations[nodePoolAnnotation]; ok {
			secret.Annotations[nodePoolAnnotation] = ref
		}
		if r.tokenFresh(secret) && len(secret.Data[userDataValueKey]) > 0 {
			return nil
		}
		token, err := r.Minter.Mint(rec.owner, r.tokenTTL())
		if err != nil {
			return err
		}
		value, err := marshalPointerIgnition(pointerIgnitionConfig(r.IgnitionCACert, token, r.IgnitionServerEndpoint, cr.Name, rolloutGeneration, rec.proxy))
		if err != nil {
			return err
		}
		secret.Data = map[string][]byte{
			userDataDisableTemplatingKey: []byte(base64.StdEncoding.EncodeToString([]byte("true"))),
			userDataValueKey:             value,
		}
		secret.Annotations[tokenIssuedAtAnnotation] = r.currentTime().Format(time.RFC3339)
		return nil
	})
	if err != nil {
		return "", err
	}
	return name, nil
}

// tokenFresh reports whether the userData Secret's token was minted recently enough to not need
// re-issue yet (within the first half of its TTL).
func (r *Reconciler) tokenFresh(secret *corev1.Secret) bool {
	ts := secret.Annotations[tokenIssuedAtAnnotation]
	if ts == "" {
		return false
	}
	issued, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return false
	}
	return r.currentTime().Sub(issued) < r.tokenRefreshInterval()
}

func (r *Reconciler) tokenTTL() time.Duration {
	if r.TokenTTL > 0 {
		return r.TokenTTL
	}
	return defaultTokenTTL
}

// tokenRefreshInterval is how long the controller waits before re-reconciling to re-issue tokens; it
// is half the TTL so a token is always refreshed well before it expires.
func (r *Reconciler) tokenRefreshInterval() time.Duration {
	return r.tokenTTL() / 2
}

func (r *Reconciler) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func userDataSecretName(payloadName string, rolloutGeneration int64) string {
	return payloadName + "-" + strconv.FormatInt(rolloutGeneration, 10)
}

// userDataSecretGeneration is the inverse of userDataSecretName: it parses the rollout generation
// from a <payloadName>-<generation> Secret name.
func userDataSecretGeneration(payloadName, secretName string) (int64, bool) {
	suffix, ok := strings.CutPrefix(secretName, payloadName+"-")
	if !ok {
		return 0, false
	}
	g, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || g <= 0 {
		return 0, false
	}
	return g, true
}

// pointerIgnitionConfig builds the pointer-ignition config a node fetches with at first boot. It
// embeds the node-facing CA, the per-payload endpoint GET /ignition/<payloadName>, the bearer token
// (Authorization header), and the static rollout-generation selector header. The cluster's effective
// proxy settings are embedded too — the pointer is the node's first fetch, so a node that can only
// reach the serving endpoint through the proxy fails to boot without them (mirroring the legacy
// Token path's ignConfig, which sets the same fields from the same source).
func pointerIgnitionConfig(caCert []byte, token, endpoint, payloadName string, rolloutGeneration int64, proxy *configv1.Proxy) ignitionapi.Config {
	encodedCACert := base64.StdEncoding.EncodeToString(caCert)
	cfg := ignitionapi.Config{
		Ignition: ignitionapi.Ignition{
			Version: "3.2.0",
			Security: ignitionapi.Security{
				TLS: ignitionapi.TLS{
					CertificateAuthorities: []ignitionapi.Resource{
						{Source: ptr.To(fmt.Sprintf("data:text/plain;base64,%s", encodedCACert))},
					},
				},
			},
			Config: ignitionapi.IgnitionConfig{
				Merge: []ignitionapi.Resource{
					{
						Source: ptr.To(fmt.Sprintf("https://%s/ignition/%s", endpoint, payloadName)),
						HTTPHeaders: []ignitionapi.HTTPHeader{
							{Name: "Authorization", Value: ptr.To(fmt.Sprintf("Bearer %s", token))},
							{Name: payloadstore.RolloutGenerationHeader, Value: ptr.To(fmt.Sprintf("%d", rolloutGeneration))},
						},
					},
				},
			},
		},
	}
	if proxy != nil {
		if proxy.Status.HTTPProxy != "" {
			cfg.Ignition.Proxy.HTTPProxy = ptr.To(proxy.Status.HTTPProxy)
		}
		if proxy.Status.HTTPSProxy != "" {
			cfg.Ignition.Proxy.HTTPSProxy = ptr.To(proxy.Status.HTTPSProxy)
		}
		if proxy.Status.NoProxy != "" {
			for _, item := range strings.Split(proxy.Status.NoProxy, ",") {
				cfg.Ignition.Proxy.NoProxy = append(cfg.Ignition.Proxy.NoProxy, ignitionapi.NoProxyItem(item))
			}
		}
	}
	return cfg
}

// marshalPointerIgnition serializes a pointer-ignition config into the userData Secret "value" bytes.
func marshalPointerIgnition(cfg ignitionapi.Config) ([]byte, error) {
	value, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal pointer ignition config: %w", err)
	}
	return value, nil
}
