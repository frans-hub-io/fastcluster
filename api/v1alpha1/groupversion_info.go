// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package v1alpha1 contains the FastCluster API.
// +kubebuilder:object:generate=true
// +groupName=fastcluster.franshub.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion identifies this API version.
var GroupVersion = schema.GroupVersion{Group: "fastcluster.franshub.io", Version: "v1alpha1"}

var schemeBuilder = runtime.NewSchemeBuilder(func(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &VirtualCluster{}, &VirtualClusterList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
})

// AddToScheme registers the API types.
var AddToScheme = schemeBuilder.AddToScheme
