package availabilityprober

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/go-logr/logr"
)

type countingDiscoveryClient struct {
	discovery.DiscoveryInterface
	mu              sync.Mutex
	fullCalls       int
	targetedCalls   map[string]int
	resourcesByGV   map[string]*metav1.APIResourceList
	failFirstPerGV  map[string]int
	attemptCountsGV map[string]int
}

func (c *countingDiscoveryClient) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	c.mu.Lock()
	c.fullCalls++
	c.mu.Unlock()
	return nil, nil, errors.New("unexpected full-cluster ServerGroupsAndResources call")
}

func (c *countingDiscoveryClient) ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.targetedCalls == nil {
		c.targetedCalls = make(map[string]int)
	}
	if c.attemptCountsGV == nil {
		c.attemptCountsGV = make(map[string]int)
	}
	c.targetedCalls[groupVersion]++
	c.attemptCountsGV[groupVersion]++
	if c.attemptCountsGV[groupVersion] <= c.failFirstPerGV[groupVersion] {
		return nil, errors.New("not ready yet")
	}
	res, ok := c.resourcesByGV[groupVersion]
	if !ok {
		return nil, errors.New("groupVersion not found")
	}
	return res, nil
}

func TestCheck(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	var httpCalls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if httpCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	targetURL, err := url.Parse(srv.URL)
	g.Expect(err).ToNot(HaveOccurred())

	disc := &countingDiscoveryClient{
		DiscoveryInterface: &fakediscovery.FakeDiscovery{Fake: &k8stesting.Fake{}},
		failFirstPerGV: map[string]int{
			"operator.openshift.io/v1": 1,
		},
		resourcesByGV: map[string]*metav1.APIResourceList{
			"config.openshift.io/v1": {
				GroupVersion: "config.openshift.io/v1",
				APIResources: []metav1.APIResource{
					{Kind: "Infrastructure"},
					{Kind: "Network"},
				},
			},
			"operator.openshift.io/v1": {
				GroupVersion: "operator.openshift.io/v1",
				APIResources: []metav1.APIResource{
					{Kind: "DNS"},
				},
			},
		},
	}

	required := []schema.GroupVersionKind{
		{Group: "config.openshift.io", Version: "v1", Kind: "Infrastructure"},
		{Group: "config.openshift.io", Version: "v1", Kind: "Network"},
		{Group: "operator.openshift.io", Version: "v1", Kind: "DNS"},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	check(ctx, logr.Discard(), targetURL, time.Second, 5*time.Millisecond, required, false, "", "", disc, nil)

	g.Expect(disc.fullCalls).To(Equal(0), "check must never trigger full-cluster discovery when checking requiredAPIs")
	// Deduplicated: config.openshift.io/v1 queried once per successful HTTP poll (2 polls total) despite 2 kinds in same GV.
	g.Expect(disc.targetedCalls["config.openshift.io/v1"]).To(Equal(2))
	g.Expect(disc.targetedCalls["operator.openshift.io/v1"]).To(Equal(2))
	g.Expect(httpCalls.Load()).To(Equal(int32(3)))
}
