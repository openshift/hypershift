package install

import (
	"os"
	"testing"

	. "github.com/onsi/gomega"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"sigs.k8s.io/yaml"
)

func TestKubevirtCRDsAllowEmptyConditionMessage(t *testing.T) {
	tests := []struct {
		name string
		file string
	}{
		{
			name: "When a KubevirtMachine condition message is empty it should be accepted",
			file: "assets/cluster-api-provider-kubevirt/infrastructure.cluster.x-k8s.io_kubevirtmachines.yaml",
		},
		{
			name: "When a KubevirtCluster condition message is empty it should be accepted",
			file: "assets/cluster-api-provider-kubevirt/infrastructure.cluster.x-k8s.io_kubevirtclusters.yaml",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			raw, err := os.ReadFile(tt.file)
			g.Expect(err).NotTo(HaveOccurred())

			crd := &apiextensionsv1.CustomResourceDefinition{}
			g.Expect(yaml.Unmarshal(raw, crd)).To(Succeed())
			g.Expect(crd.Spec.Versions).NotTo(BeEmpty())

			conditions := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["conditions"]
			g.Expect(conditions.Items).NotTo(BeNil())
			g.Expect(conditions.Items.Schema).NotTo(BeNil())

			message := conditions.Items.Schema.Properties["message"]
			reason := conditions.Items.Schema.Properties["reason"]

			g.Expect(message.MinLength).To(BeNil())
			g.Expect(message.MaxLength).NotTo(BeNil())
			g.Expect(reason.MinLength).NotTo(BeNil())
			g.Expect(*reason.MinLength).To(Equal(int64(1)))
		})
	}
}
