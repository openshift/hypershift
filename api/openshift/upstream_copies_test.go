package openshift

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	hyperconfigv1alpha1 "github.com/openshift/hypershift/api/openshift/config/v1alpha1"
	hyperpkiv1 "github.com/openshift/hypershift/api/openshift/pki/v1"

	configv1alpha1 "github.com/openshift/api/config/v1alpha1"
	pkiv1 "github.com/openshift/api/pki/v1"
)

// upstreamCopies pairs each type that hack/ocp-api-gen copies from openshift/api
// with its upstream original. Add a line here for every root listed in
// hack/ocp-api-gen/types.yaml.
//
// Importing the upstream packages here is also what keeps them in api/vendor,
// where hack/ocp-api-gen reads them: once a type is copied nothing else in this
// module imports its package, and go mod vendor drops packages nothing imports.
var upstreamCopies = []struct {
	name            string
	local, upstream reflect.Type
}{
	{name: "PKISpec", local: reflect.TypeFor[hyperconfigv1alpha1.PKISpec](), upstream: reflect.TypeFor[configv1alpha1.PKISpec]()},

	{name: "CABundle", local: reflect.TypeFor[hyperpkiv1.CABundle](), upstream: reflect.TypeFor[pkiv1.CABundle]()},
	{name: "CABundleList", local: reflect.TypeFor[hyperpkiv1.CABundleList](), upstream: reflect.TypeFor[pkiv1.CABundleList]()},
	{name: "CABundleDefinition", local: reflect.TypeFor[hyperpkiv1.CABundleDefinition](), upstream: reflect.TypeFor[pkiv1.CABundleDefinition]()},
	{name: "CABundleDefinitionList", local: reflect.TypeFor[hyperpkiv1.CABundleDefinitionList](), upstream: reflect.TypeFor[pkiv1.CABundleDefinitionList]()},
	{name: "LeafCertificate", local: reflect.TypeFor[hyperpkiv1.LeafCertificate](), upstream: reflect.TypeFor[pkiv1.LeafCertificate]()},
	{name: "LeafCertificateList", local: reflect.TypeFor[hyperpkiv1.LeafCertificateList](), upstream: reflect.TypeFor[pkiv1.LeafCertificateList]()},
	{name: "LeafCertificateDefinition", local: reflect.TypeFor[hyperpkiv1.LeafCertificateDefinition](), upstream: reflect.TypeFor[pkiv1.LeafCertificateDefinition]()},
	{name: "LeafCertificateDefinitionList", local: reflect.TypeFor[hyperpkiv1.LeafCertificateDefinitionList](), upstream: reflect.TypeFor[pkiv1.LeafCertificateDefinitionList]()},
	{name: "SigningCertificate", local: reflect.TypeFor[hyperpkiv1.SigningCertificate](), upstream: reflect.TypeFor[pkiv1.SigningCertificate]()},
	{name: "SigningCertificateList", local: reflect.TypeFor[hyperpkiv1.SigningCertificateList](), upstream: reflect.TypeFor[pkiv1.SigningCertificateList]()},
	{name: "SigningCertificateDefinition", local: reflect.TypeFor[hyperpkiv1.SigningCertificateDefinition](), upstream: reflect.TypeFor[pkiv1.SigningCertificateDefinition]()},
	{name: "SigningCertificateDefinitionList", local: reflect.TypeFor[hyperpkiv1.SigningCertificateDefinitionList](), upstream: reflect.TypeFor[pkiv1.SigningCertificateDefinitionList]()},
}

// TestUpstreamCopiesSerializeLikeUpstream checks that each copy has the fields,
// field types and JSON tags of its upstream original, so that the two encode
// to the same JSON. HyperShift changes to a copy may alter documentation and
// validation, not the serialized form.
//
// It does not compare comments or markers: the test of hack/ocp-api-gen does
// that, by regenerating the copies.
func TestUpstreamCopiesSerializeLikeUpstream(t *testing.T) {
	for _, tt := range upstreamCopies {
		t.Run(fmt.Sprintf("When %s is compared with its upstream original, it should have the same fields and JSON tags", tt.name), func(t *testing.T) {
			differences := shapeDifferences(tt.name, tt.local, tt.upstream, map[[2]reflect.Type]bool{})
			if len(differences) > 0 {
				t.Errorf("%s differs from %s:\n%s", tt.local, tt.upstream, strings.Join(differences, "\n"))
			}
		})
	}
}

// shapeDifferences lists where two types would encode differently. seen holds
// the pairs of types already compared, so that types that refer to themselves
// terminate. It is keyed by the pair and not by the local type alone: a local
// type that matches one upstream type can still differ from another.
func shapeDifferences(path string, local, upstream reflect.Type, seen map[[2]reflect.Type]bool) []string {
	// Identical types are those both sides take from a shared package.
	pair := [2]reflect.Type{local, upstream}
	if local == upstream || seen[pair] {
		return nil
	}
	seen[pair] = true
	if local.Kind() != upstream.Kind() {
		return []string{fmt.Sprintf("%s: kind is %s, upstream is %s", path, local.Kind(), upstream.Kind())}
	}
	switch local.Kind() {
	case reflect.Struct:
		var differences []string
		upstreamFields := map[string]reflect.StructField{}
		for i := range upstream.NumField() {
			upstreamFields[upstream.Field(i).Name] = upstream.Field(i)
		}
		for i := range local.NumField() {
			field := local.Field(i)
			fieldPath := path + "." + field.Name
			upstreamField, ok := upstreamFields[field.Name]
			if !ok {
				differences = append(differences, fmt.Sprintf("%s: not in upstream", fieldPath))
				continue
			}
			delete(upstreamFields, field.Name)
			if field.Tag != upstreamField.Tag {
				differences = append(differences, fmt.Sprintf("%s: tag is `%s`, upstream is `%s`", fieldPath, field.Tag, upstreamField.Tag))
			}
			if field.Anonymous != upstreamField.Anonymous {
				differences = append(differences, fmt.Sprintf("%s: embedded is %t, upstream is %t", fieldPath, field.Anonymous, upstreamField.Anonymous))
			}
			differences = append(differences, shapeDifferences(fieldPath, field.Type, upstreamField.Type, seen)...)
		}
		for i := range upstream.NumField() {
			if _, missing := upstreamFields[upstream.Field(i).Name]; missing {
				differences = append(differences, fmt.Sprintf("%s.%s: missing, upstream has it", path, upstream.Field(i).Name))
			}
		}
		return differences
	case reflect.Pointer:
		return shapeDifferences(path, local.Elem(), upstream.Elem(), seen)
	case reflect.Slice:
		return shapeDifferences(path+"[]", local.Elem(), upstream.Elem(), seen)
	case reflect.Array:
		if local.Len() != upstream.Len() {
			return []string{fmt.Sprintf("%s: length is %d, upstream is %d", path, local.Len(), upstream.Len())}
		}
		return shapeDifferences(path+"[]", local.Elem(), upstream.Elem(), seen)
	case reflect.Map:
		return append(shapeDifferences(path+"[key]", local.Key(), upstream.Key(), seen),
			shapeDifferences(path+"[]", local.Elem(), upstream.Elem(), seen)...)
	default:
		// Scalars of the same kind encode the same way.
		return nil
	}
}

func TestShapeDifferences(t *testing.T) {
	type name string
	type localNode struct {
		Next *localNode `json:"next"`
	}
	type upstreamNode struct {
		Next *upstreamNode `json:"next"`
	}
	type localPair struct {
		First  string `json:"first"`
		Second string `json:"second"`
	}
	type upstreamPair struct {
		First  name  `json:"first"`
		Second int32 `json:"second"`
	}

	tests := []struct {
		name            string
		local, upstream reflect.Type
		want            []string
	}{
		{
			name:     "When a local type matches one upstream type and differs from a later one, it should report the difference",
			local:    reflect.TypeFor[localPair](),
			upstream: reflect.TypeFor[upstreamPair](),
			want:     []string{"T.Second: kind is string, upstream is int32"},
		},
		{
			name:     "When the types refer to themselves, it should terminate without differences",
			local:    reflect.TypeFor[localNode](),
			upstream: reflect.TypeFor[upstreamNode](),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shapeDifferences("T", tt.local, tt.upstream, map[[2]reflect.Type]bool{})
			if !slices.Equal(got, tt.want) {
				t.Errorf("got differences %q, want %q", got, tt.want)
			}
		})
	}
}
