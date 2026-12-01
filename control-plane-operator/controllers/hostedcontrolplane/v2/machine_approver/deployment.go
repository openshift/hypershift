package machineapprover

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

func adaptDeployment(cpContext component.WorkloadContext, deployment *appsv1.Deployment) error {
	hcp := cpContext.HCP

	profile := hcp.Spec.Configuration.GetTLSSecurityProfile()
	tlsArgs, err := config.TLSArgs(profile)
	if err != nil {
		return err
	}

	// Curve preferences are supported by machine-approver, but not all TLSArgs consumers.
	curveIDs, err := config.CurvePreferences(cpContext, profile)
	if err != nil {
		return err
	}
	if len(curveIDs) > 0 {
		curvePreferences := make([]string, 0, len(curveIDs))
		for _, curveID := range curveIDs {
			curvePreferences = append(curvePreferences, strconv.Itoa(int(curveID)))
		}
		tlsArgs = append(tlsArgs, fmt.Sprintf("--tls-curve-preferences=%s", strings.Join(curvePreferences, ",")))
	}

	podspec.UpdateContainer(ComponentName, deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
		c.Args = append(c.Args, fmt.Sprintf("--machine-namespace=%s", hcp.Namespace))

		if len(tlsArgs) > 0 {
			c.Args = append(c.Args, tlsArgs...)
		}
	})

	if metricsEnabled(cpContext) {
		podspec.UpdateContainer(ComponentName, deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
			c.Args = append(c.Args,
				"--metrics-client-ca-file=/var/run/secrets/metrics-client-ca/ca.crt",
				"--metrics-allowed-client-cn=system:serviceaccount:hypershift:prometheus",
				"--metrics-cert-file=/var/run/secrets/metrics-serving/tls.crt",
				"--metrics-key-file=/var/run/secrets/metrics-serving/tls.key",
			)
			c.Ports = append(c.Ports, corev1.ContainerPort{Name: "https-metrics", ContainerPort: 9192, Protocol: corev1.ProtocolTCP})
			c.VolumeMounts = append(c.VolumeMounts,
				corev1.VolumeMount{Name: "metrics-serving", MountPath: "/var/run/secrets/metrics-serving", ReadOnly: true},
				corev1.VolumeMount{Name: "metrics-client-ca", MountPath: "/var/run/secrets/metrics-client-ca", ReadOnly: true},
			)
		})
		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes,
			corev1.Volume{
				Name:         "metrics-serving",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "machine-approver-metrics-serving-cert"}},
			},
			corev1.Volume{
				Name: "metrics-client-ca",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: "metrics-client",
					Items:      []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
				}},
			},
		)
	}

	return nil
}
