// Package v1 holds the types HyperShift copies from
// github.com/openshift/api/pki/v1, with the HyperShift changes that
// hack/ocp-api-gen applies to them.
//
// The copies serve pki.hypershift.openshift.io namespaced, while upstream
// serves pki.openshift.io cluster-scoped: the upstream group describes the
// PKI of the cluster serving it, which for a hosted control plane is the
// management cluster and not the hosted cluster the objects are about. The
// copies serialize like upstream, so converting between the two is a change
// of apiVersion and metadata.namespace only.
//
// Do not add other declarations to this package: it has the names of its
// upstream package and nothing else. See the documentation of hack/ocp-api-gen.
//
// +kubebuilder:object:generate=true
// +groupName=pki.hypershift.openshift.io
package v1
