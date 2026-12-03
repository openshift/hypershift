package util

import (
	"fmt"
	"math/rand"
	"testing"

	routev1 "github.com/openshift/api/route/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kvalidation "k8s.io/apimachinery/pkg/util/validation"
)

func TestShortenName(t *testing.T) {
	for i := 0; i < 10; i++ {
		shortName := randSeq(rand.Intn(kvalidation.DNS1123SubdomainMaxLength-10) + 1)
		longName := randSeq(kvalidation.DNS1123SubdomainMaxLength + rand.Intn(100))

		tests := []struct {
			base, suffix, expected string
		}{
			{
				base:     shortName,
				suffix:   "deploy",
				expected: shortName + "-deploy",
			},
			{
				base:     longName,
				suffix:   "deploy",
				expected: longName[:kvalidation.DNS1123SubdomainMaxLength-16] + "-" + hash(longName) + "-deploy",
			},
			{
				base:     shortName,
				suffix:   longName,
				expected: shortName + "-" + hash(shortName+"-"+longName),
			},
			{
				base:     "",
				suffix:   shortName,
				expected: "-" + shortName,
			},
			{
				base:     "",
				suffix:   longName,
				expected: "-" + hash("-"+longName),
			},
			{
				base:     shortName,
				suffix:   "",
				expected: shortName + "-",
			},
			{
				base:     longName,
				suffix:   "",
				expected: longName[:kvalidation.DNS1123SubdomainMaxLength-10] + "-" + hash(longName) + "-",
			},
		}

		for j, test := range tests {
			t.Run(fmt.Sprintf("test-%d-%d", i, j), func(t *testing.T) {
				result := ShortenName(test.base, test.suffix, kvalidation.DNS1123SubdomainMaxLength)
				if result != test.expected {
					t.Errorf("Got unexpected result. Expected: %s Got: %s", test.expected, result)
				}
			})
		}
	}
}

func TestShortenNameIsDifferent(t *testing.T) {
	shortName := randSeq(32)
	deployerName := ShortenName(shortName, "deploy", kvalidation.DNS1123SubdomainMaxLength)
	builderName := ShortenName(shortName, "build", kvalidation.DNS1123SubdomainMaxLength)
	if deployerName == builderName {
		t.Errorf("Expecting names to be different: %s\n", deployerName)
	}
	longName := randSeq(kvalidation.DNS1123SubdomainMaxLength + 10)
	deployerName = ShortenName(longName, "deploy", kvalidation.DNS1123SubdomainMaxLength)
	builderName = ShortenName(longName, "build", kvalidation.DNS1123SubdomainMaxLength)
	if deployerName == builderName {
		t.Errorf("Expecting names to be different: %s\n", deployerName)
	}
}

func TestShortenNameReturnShortNames(t *testing.T) {
	base := randSeq(32)
	for maxLength := 0; maxLength < len(base)+2; maxLength++ {
		for suffixLen := 0; suffixLen <= maxLength+1; suffixLen++ {
			suffix := randSeq(suffixLen)
			got := ShortenName(base, suffix, maxLength)
			if len(got) > maxLength {
				t.Fatalf("len(GetName(%[1]q, %[2]q, %[3]d)) = len(%[4]q) = %[5]d; want %[3]d", base, suffix, maxLength, got, len(got))
			}
		}
	}
}

// From k8s.io/kubernetes/pkg/api/generator.go
var letters = []rune("abcdefghijklmnopqrstuvwxyz0123456789-")

func randSeq(n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = letters[rand.Intn(len(letters))]
	}
	return string(b)
}

func TestReconcileExternalRouteLabel(t *testing.T) {
	newRoute := func() *routev1.Route {
		return &routev1.Route{ObjectMeta: metav1.ObjectMeta{
			Name:      "ignition-server",
			Namespace: "test-ns",
			Labels:    map[string]string{HCPRouteLabel: "test-ns", "other": "label"},
		}}
	}

	t.Run("When labelHCPRoutes is true it should set the HCP route label", func(t *testing.T) {
		route := newRoute()
		delete(route.Labels, HCPRouteLabel)
		if err := ReconcileExternalRoute(route, "host.example.com", "", "svc", true); err != nil {
			t.Fatal(err)
		}
		if route.Labels[HCPRouteLabel] != "test-ns" {
			t.Errorf("expected HCP route label to be set, got labels %v", route.Labels)
		}
	})

	t.Run("When labelHCPRoutes is false it should remove a stale HCP route label and keep others", func(t *testing.T) {
		route := newRoute()
		if err := ReconcileExternalRoute(route, "host.example.com", "", "svc", false); err != nil {
			t.Fatal(err)
		}
		if _, ok := route.Labels[HCPRouteLabel]; ok {
			t.Errorf("expected HCP route label to be removed, got labels %v", route.Labels)
		}
		if route.Labels["other"] != "label" {
			t.Errorf("expected other labels to be preserved, got labels %v", route.Labels)
		}
	})
}
