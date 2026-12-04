package cpo

import (
	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func KubeAPIServerExternalPublicRoute(hostedClusterNamespace string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kube-apiserver",
			Namespace: hostedClusterNamespace,
		},
	}
}

func KubeAPIServerExternalPrivateRoute(hostedClusterNamespace string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kube-apiserver-private",
			Namespace: hostedClusterNamespace,
		},
	}
}

func KubeAPIServerExternalPrivateService(hostedClusterNamespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kube-apiserver-private-external",
			Namespace: hostedClusterNamespace,
		},
	}
}

func OauthServerService(hostedClusterNamespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "oauth-openshift",
			Namespace: hostedClusterNamespace,
			Labels: map[string]string{
				"app": "oauth-openshift",
			},
		},
	}
}

func OauthServerExternalPublicRoute(hostedClusterNamespace string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hostedClusterNamespace,
			Name:      "oauth",
		},
	}
}

func OauthServerExternalPrivateRoute(hostedClusterNamespace string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hostedClusterNamespace,
			Name:      "oauth-private",
		},
	}
}

func OauthServerExternalPrivateService(hostedClusterNamespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "oauth-private-external",
			Namespace: hostedClusterNamespace,
		},
	}
}

// ConsoleExternalPrivateService returns the ExternalName Service the GCP PSC
// controller reconciles for the console hostname on private clusters. external-dns
// ignores the private-labeled console Route, so this service (annotated with the
// external-dns hostname and pointing at the PSC endpoint IP) is what produces the
// console DNS record.
func ConsoleExternalPrivateService(hostedClusterNamespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "console-private-external",
			Namespace: hostedClusterNamespace,
		},
	}
}

// DownloadsExternalPrivateService returns the ExternalName Service the GCP PSC
// controller reconciles for the CLI downloads hostname on private clusters,
// mirroring ConsoleExternalPrivateService.
func DownloadsExternalPrivateService(hostedClusterNamespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "downloads-private-external",
			Namespace: hostedClusterNamespace,
		},
	}
}

// ConsolePlatformExternalService returns the ExternalName Service the infra
// reconciler maintains for the platform console hostname on public HCPs while
// a custom hostname is active on the console Route. The Route is excluded
// from external-dns then (the route-visibility label), so this service
// (annotated with the external-dns hostname and pointing at the admitting
// router's canonical hostname) is what keeps the platform record published.
func ConsolePlatformExternalService(hostedClusterNamespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "console-platform-external",
			Namespace: hostedClusterNamespace,
		},
	}
}

// DownloadsPlatformExternalService returns the ExternalName Service the infra
// reconciler maintains for the platform CLI downloads hostname on public HCPs
// while a custom hostname is active on the downloads Route, mirroring
// ConsolePlatformExternalService.
func DownloadsPlatformExternalService(hostedClusterNamespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "downloads-platform-external",
			Namespace: hostedClusterNamespace,
		},
	}
}

func RouterPublicService(ns string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "router",
			Namespace: ns,
		},
	}
}
