// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package translate turns objects of a virtual cluster into host objects.
//
// Everything that comes from the virtual API is untrusted. A host object is always built from an empty value;
// a virtual field that no code handles is rejected.
package translate

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

const (
	// LabelNamespace holds the hash of the virtual namespace.
	LabelNamespace = names.Prefix + "virtual-namespace"

	// AnnotationName, AnnotationNamespace and AnnotationUID identify the virtual object.
	AnnotationName      = names.Prefix + "virtual-name"
	AnnotationNamespace = names.Prefix + "virtual-namespace"
	AnnotationUID       = names.Prefix + "virtual-uid"

	labelPrefix    = "v." + names.Prefix
	downwardPrefix = "d." + names.Prefix

	hashLength = 16
	slugLength = 63 - 1 - hashLength

	// UnselectedPrefix starts the name of a host Service whose endpoints come from the developer. The host admission
	// policies know such a Service by this name alone: only there may the syncer write EndpointSlices, and no route may
	// name one, because the shared Gateway may connect to any address.
	UnselectedPrefix = "unselected-"
)

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:hashLength]
}

// HostName returns the host name of a virtual object. The hash covers namespace and name; a slash cannot occur
// in either, so different objects have different inputs.
func HostName(namespace, name string) string { return hostName("", namespace, name) }

func hostName(prefix, namespace, name string) string {
	slug, limit := strings.ReplaceAll(name, ".", "-"), slugLength-len(prefix)
	if len(slug) > limit {
		slug = slug[:limit]
	}
	return prefix + strings.TrimRight(slug, "-") + "-" + hash(namespace+"/"+name)
}

// ServiceName is HostName for a Service. A Service keeps the name that it was created with, because the address belongs to
// the host Service.
func ServiceName(namespace, name string, selector bool) string {
	if !selector {
		return hostName(UnselectedPrefix, namespace, name)
	}
	if out := HostName(namespace, name); !strings.HasPrefix(out, UnselectedPrefix) {
		return out
	}
	return hostName("s-", namespace, name)
}

// NamespaceHash is the value of LabelNamespace.
func NamespaceHash(namespace string) string { return hash(namespace) }

// LabelKey hides a virtual label from host policies and selectors.
func LabelKey(key string) string { return labelPrefix + hash(key) }

// Labels returns the host labels of an object in a virtual namespace.
func Labels(owner map[string]string, namespace string, virtual map[string]string) map[string]string {
	out := make(map[string]string, len(owner)+len(virtual)+1)
	for k, v := range virtual {
		out[LabelKey(k)] = v
	}
	for k, v := range owner {
		out[k] = v
	}
	out[LabelNamespace] = NamespaceHash(namespace)
	return out
}

// Identity returns the annotations that tie a host object to its virtual one.
func Identity(obj metav1.Object) map[string]string {
	return map[string]string{
		AnnotationName:      obj.GetName(),
		AnnotationNamespace: obj.GetNamespace(),
		AnnotationUID:       string(obj.GetUID()),
	}
}

// selector translates label keys. When namespaces is not nil, it also limits the match to them.
func selector(in *metav1.LabelSelector, namespaces []string) *metav1.LabelSelector {
	if in == nil {
		return nil
	}
	out := &metav1.LabelSelector{}
	for k, v := range in.MatchLabels {
		if out.MatchLabels == nil {
			out.MatchLabels = map[string]string{}
		}
		out.MatchLabels[LabelKey(k)] = v
	}
	for _, e := range in.MatchExpressions {
		out.MatchExpressions = append(out.MatchExpressions, metav1.LabelSelectorRequirement{
			Key: LabelKey(e.Key), Operator: e.Operator, Values: e.Values,
		})
	}
	if namespaces != nil {
		values := make([]string, len(namespaces))
		for i, ns := range namespaces {
			values[i] = NamespaceHash(ns)
		}
		out.MatchExpressions = append(out.MatchExpressions, metav1.LabelSelectorRequirement{
			Key: LabelNamespace, Operator: metav1.LabelSelectorOpIn, Values: values,
		})
	}
	return out
}
