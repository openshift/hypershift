//go:build hcpsim

package hcp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/releaseinfo"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1alpha1 "github.com/openshift/api/operator/v1alpha1"

	"k8s.io/client-go/discovery"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/docker/distribution"
	"github.com/docker/distribution/manifest"
	"github.com/docker/distribution/manifest/schema2"
	digest "github.com/opencontainers/go-digest"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:RegistryOverrides] Management release mirroring", Label("management-mirrors"), Serial, func() {
	DescribeTable("resolves a release through a management policy and falls back when the mirror lacks it",
		func(ctx SpecContext, policyFor func(source, mirror string) client.Object) {
			env, demo := startScenario(ctx, managementMirrors())
			management := env.Management
			host, releaseDigest, requests := startSimulatorRegistry()
			source := host + "/releases/source"
			mirror := host + "/releases/mirror"
			policy := policyFor(source, mirror)
			Expect(management.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(management.Delete(ctx, policy))).To(Succeed())
			})
			policyKind := "imagecontentsourcepolicy"
			if _, isIDMS := policy.(*configv1.ImageDigestMirrorSet); isIDMS {
				policyKind = "imagedigestmirrorset"
			}
			policyView := managementView("get", policyKind, policy.GetName(), "-o", "yaml")

			discoveryClient, err := discovery.NewDiscoveryClientForConfig(env.ManagementConfig())
			Expect(err).NotTo(HaveOccurred())
			checker, err := capabilities.DetectManagementClusterCapabilities(discoveryClient)
			Expect(err).NotTo(HaveOccurred())
			registryProvider, err := globalconfig.NewCommonRegistryProvider(ctx, checker, management, nil)
			Expect(err).NotTo(HaveOccurred())
			provider := registryProvider.GetReleaseProvider()
			image := "@" + releaseDigest.String()
			credentials := []byte(`{"auths":{}}`)

			By("reading the release image manifest and payload through the selected mirror")
			release, err := provider.Lookup(ctx, source+image, credentials)
			Expect(err).NotTo(HaveOccurred())
			Expect(release.ImageStream.Name).To(Equal("4.22.0"))
			Expect(provider.GetMirroredReleaseImage()).To(Equal(mirror + image))
			mirrorRequests := requests.take()
			Expect(mirrorRequests).To(Equal([]string{"releases/mirror"}))
			demo.checkpoint(ctx, "Management override: "+policyKind+" selected the mirror",
				fmt.Sprintf("Ginkgo started the HTTPS registry fixture at https://%s. The real release provider read the policy and fetched the release by digest. Manifest requests: %v", host, mirrorRequests), policyView)

			By("refreshing the management policy and falling back to the original repository")
			updated := policyFor(source, host+"/releases/unavailable")
			updated.SetResourceVersion(policy.GetResourceVersion())
			Expect(management.Update(ctx, updated)).To(Succeed())
			Expect(registryProvider.Reconcile(ctx, management)).To(Succeed())
			release, err = provider.Lookup(ctx, source+image, credentials)
			Expect(err).NotTo(HaveOccurred())
			Expect(release.ImageStream.Name).To(Equal("4.22.0"))
			Expect(provider.GetMirroredReleaseImage()).To(BeEmpty())
			fallbackRequests := requests.take()
			Expect(fallbackRequests).To(Equal([]string{"releases/unavailable", "releases/source"}))
			demo.checkpoint(ctx, "Management override: "+policyKind+" fell back to the source",
				fmt.Sprintf("The test changed the management policy to a repository without the release. The real provider tried it first and then fetched the release from the source. Manifest requests: %v", fallbackRequests), policyView)
		},
		Entry("IDMS", func(source, mirror string) client.Object {
			policy := &configv1.ImageDigestMirrorSet{}
			policy.Name = "simulator-release-idms"
			policy.Spec.ImageDigestMirrors = []configv1.ImageDigestMirrors{{Source: source, Mirrors: []configv1.ImageMirror{configv1.ImageMirror(mirror)}}}
			return policy
		}),
		Entry("legacy ICSP", func(source, mirror string) client.Object {
			policy := &operatorv1alpha1.ImageContentSourcePolicy{}
			policy.Name = "simulator-release-icsp"
			policy.Spec.RepositoryDigestMirrors = []operatorv1alpha1.RepositoryDigestMirrors{{Source: source, Mirrors: []string{mirror}}}
			return policy
		}),
	)
})

// shortcut: the fixture serves a single read-only Docker v2 image. Use a full
// registry if a scenario needs uploads, registry authentication or runtime pulls.
func startSimulatorRegistry() (string, digest.Digest, *simulatorRegistryRequests) {
	GinkgoHelper()
	layer := simulatorReleaseLayer()
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	layerDigest := digest.FromBytes(layer)
	configDigest := digest.FromBytes(config)
	manifestBody, err := json.Marshal(schema2.Manifest{
		Versioned: manifest.Versioned{SchemaVersion: 2, MediaType: schema2.MediaTypeManifest},
		Config:    distribution.Descriptor{Digest: configDigest, Size: int64(len(config)), MediaType: schema2.MediaTypeImageConfig},
		Layers:    []distribution.Descriptor{{Digest: layerDigest, Size: int64(len(layer)), MediaType: schema2.MediaTypeLayer}},
	})
	Expect(err).NotTo(HaveOccurred())
	manifestDigest := digest.FromBytes(manifestBody)
	requests := &simulatorRegistryRequests{}
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		if r.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/v2/")
		repository, reference, isManifest := strings.Cut(path, "/manifests/")
		if isManifest {
			requests.record(repository)
			if reference == manifestDigest.String() && (repository == "releases/source" || repository == "releases/mirror") {
				serveSimulatorRegistryObject(w, r, manifestDigest, schema2.MediaTypeManifest, manifestBody)
				return
			}
		} else {
			repository, blob, isBlob := strings.Cut(path, "/blobs/")
			if isBlob && (repository == "releases/source" || repository == "releases/mirror") {
				switch blob {
				case configDigest.String():
					serveSimulatorRegistryObject(w, r, configDigest, "application/octet-stream", config)
					return
				case layerDigest.String():
					serveSimulatorRegistryObject(w, r, layerDigest, "application/octet-stream", layer)
					return
				}
			}
		}
		http.NotFound(w, r)
	}))
	DeferCleanup(registry.Close)

	// The production registry client uses the default HTTP transport. Trust the
	// test certificate only for this fixture's loopback endpoint.
	defaultTransport := http.DefaultTransport
	transport := http.DefaultTransport.(*http.Transport).Clone()
	roots := x509.NewCertPool()
	roots.AddCert(registry.Certificate())
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	host := strings.TrimPrefix(registry.URL, "https://")
	http.DefaultTransport = simulatorRegistryTransport{host: host, local: transport, fallback: defaultTransport}
	DeferCleanup(func() {
		http.DefaultTransport = defaultTransport
		transport.CloseIdleConnections()
	})
	return host, manifestDigest, requests
}

type simulatorRegistryTransport struct {
	host            string
	local, fallback http.RoundTripper
}

func (t simulatorRegistryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host == t.host {
		return t.local.RoundTrip(request)
	}
	return t.fallback.RoundTrip(request)
}

type simulatorRegistryRequests struct {
	mu    sync.Mutex
	paths []string
}

func (r *simulatorRegistryRequests) record(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paths = append(r.paths, path)
}

func (r *simulatorRegistryRequests) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	paths := r.paths
	r.paths = nil
	return paths
}

func serveSimulatorRegistryObject(w http.ResponseWriter, r *http.Request, digest digest.Digest, mediaType string, content []byte) {
	w.Header().Set("Docker-Content-Digest", digest.String())
	w.Header().Set("Content-Type", mediaType)
	http.ServeContent(w, r, digest.String(), time.Time{}, bytes.NewReader(content))
}

func simulatorReleaseLayer() []byte {
	GinkgoHelper()
	var buffer bytes.Buffer
	compressor := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(compressor)
	for _, file := range []struct{ name, data string }{
		{releaseinfo.ReleaseImageStreamFile, `{"apiVersion":"image.openshift.io/v1","kind":"ImageStream","metadata":{"name":"4.22.0"}}`},
		{releaseinfo.ReleaseImageMetadataFile, `{"apiVersion":"v1","kind":"ConfigMap","data":{"stream":"{}"}}`},
	} {
		Expect(archive.WriteHeader(&tar.Header{Name: file.name, Mode: 0644, Size: int64(len(file.data))})).To(Succeed())
		_, err := archive.Write([]byte(file.data))
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(archive.Close()).To(Succeed())
	Expect(compressor.Close()).To(Succeed())
	return buffer.Bytes()
}
