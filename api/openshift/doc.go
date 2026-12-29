// Package openshift is the root of the types HyperShift copies from
// github.com/openshift/api.
//
// Each upstream package has a copy of its own below this one, at the path it
// has in openshift/api: github.com/openshift/api/config/v1alpha1 is copied to
// config/v1alpha1. A copy holds only declarations of its upstream package,
// under their upstream names, so a copied type cannot clash with a HyperShift
// type of the same name.
//
// hack/ocp-api-gen generates the copies: see its documentation. The test of
// this package compares each copy with its original.
package openshift
