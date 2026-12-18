package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperapi "github.com/openshift/hypershift/support/api"

	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	fakerest "k8s.io/client-go/rest/fake"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type provisioningPlatform struct {
	fakePlatform
	completeErr error
}

func (p provisioningPlatform) Validate(context.Context, *CreateOptions) (PlatformCompleter, error) {
	return p, nil
}

func (p provisioningPlatform) Complete(context.Context, *CreateOptions) (Platform, error) {
	return nil, p.completeErr
}

func testCreateClusterCapabilityPreflight(t *testing.T) {
	const legacyRule = `{"rule":"!self.exists(cap, cap == 'Ingress') || self.exists(cap, cap == 'Console')"}`
	const groupVersion = "apis/hypershift.openshift.io/v1beta1"
	const schemaPath = "/openapi/v3/" + groupVersion
	provisioning := errors.New("platform provisioning reached")

	for _, tc := range []struct {
		name           string
		validation     string
		discoveryError bool
		consoleOff     bool
		render         bool
		releaseImage   string
		wantError      string
	}{
		{name: "schema with the restriction rejects before provisioning", validation: legacyRule, wantError: "update HyperShift on the management cluster or disable Console too"},
		{name: "schema without the restriction permits provisioning"},
		{name: "discovery failure stops provisioning", discoveryError: true, wantError: "cannot verify management cluster support"},
		{name: "schema with the restriction permits disabling both capabilities", validation: legacyRule, consoleOff: true},
		{name: "offline render skips discovery", discoveryError: true, render: true},
		{name: "tagged guest release rejects before provisioning", releaseImage: "quay.io/example/release:latest", wantError: "must be pinned by digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serve := func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/version":
					fmt.Fprint(w, `{"platform":"linux/amd64"}`)
				case "/openapi/v3":
					if tc.discoveryError {
						http.Error(w, "OpenAPI unavailable", http.StatusForbidden)
						return
					}
					fmt.Fprintf(w, `{"paths":{%q:{"serverRelativeURL":%q}}}`, groupVersion, schemaPath+"?hash=test")
				case schemaPath:
					fmt.Fprintf(w, `{"components":{"schemas":{"io.openshift.hypershift.v1beta1.HostedCluster":{
						"x-kubernetes-group-version-kind":[{"group":"hypershift.openshift.io","version":"v1beta1","kind":"HostedCluster"}],
						"properties":{"spec":{"properties":{"capabilities":{"properties":{"disabled":{
							"type":"array","x-kubernetes-validations":[%s]
						}}}}}}}}}}`, tc.validation)
				default:
					http.NotFound(w, r)
				}
			}
			httpClient := fakerest.CreateHTTPClient(func(request *http.Request) (*http.Response, error) {
				response := httptest.NewRecorder()
				serve(response, request)
				return response.Result(), nil
			})
			provider := &ClientProvider{
				ControllerRuntimeClient: func(string) (crclient.Client, error) {
					return fake.NewClientBuilder().WithScheme(hyperapi.Scheme).Build(), nil
				},
				KubernetesClientSet: func(string) (kubeclient.Interface, error) {
					return kubeclient.NewForConfigAndClient(&rest.Config{Host: "https://management.example.com"}, httpClient)
				},
			}
			opts := DefaultOptions()
			opts.Name = "test"
			opts.PullSecretFile = "unused"
			opts.Render = tc.render
			opts.ReleaseImage = tc.releaseImage
			opts.DisableClusterCapabilities = []string{string(hyperv1.IngressCapability)}
			if tc.consoleOff {
				opts.DisableClusterCapabilities = append(opts.DisableClusterCapabilities, string(hyperv1.ConsoleCapability))
			}
			err := CreateCluster(t.Context(), opts, provisioningPlatform{completeErr: provisioning}, provider)
			if tc.wantError == "" {
				if !errors.Is(err, provisioning) {
					t.Fatalf("expected platform completion to run, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected rejection before platform completion containing %q, got %v", tc.wantError, err)
			}
		})
	}
}
