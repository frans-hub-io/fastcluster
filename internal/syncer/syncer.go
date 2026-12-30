// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package syncer runs the Pods of one virtual cluster on the host and reports their state back.
//
// One rule carries the safety of the developer's data: a host object is never deleted because its virtual object is
// absent. See docs/design.md, section 13.
package syncer

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	// Finalizer keeps a virtual object until its host object is gone.
	Finalizer = names.HostFinalizer

	// AnnotationIgnored lists the virtual fields that have no effect.
	AnnotationIgnored = names.Prefix + "ignored-fields"
	// AnnotationRenewAt is the time at which the tokens in a Secret are due for renewal.
	AnnotationRenewAt = names.Prefix + "renew-at"

	// AnnotationExpiresAt is the time at which the first of them ends.
	AnnotationExpiresAt = names.Prefix + "expires-at"

	// ConditionFieldsIgnored tells the developer about ignored fields after the Event has expired.
	ConditionFieldsIgnored corev1.PodConditionType = names.Prefix + "FieldsIgnored"
)

// Cluster identifies the virtual cluster that a syncer serves.
type Cluster struct {
	Name, UID              string
	APIAddress, DNSAddress string
	Domain                 string
	// NodeAddress is where the virtual API server reaches the servers of the syncer.
	NodeAddress string
	// StorageClasses are the host classes that the developer may use.
	StorageClasses      []string
	DefaultStorageClass string
	// NodeSelector limits the host nodes.
	NodeSelector map[string]string
	// Egress is what Pods may reach outside the cluster. withEgress fills it in.
	Egress []translate.Allowance
	// AppGateway, AppDomain and GatewayPods give applications an address. Without them the syncer handles no routes.
	AppGateway  *controlplane.Listener
	AppDomain   string
	GatewayPods *networkingv1.NetworkPolicyPeer
}

func (c Cluster) workload() string { return names.WorkloadNamespace(c.Name) }

func (c Cluster) labels() map[string]string {
	return map[string]string{names.LabelCluster: c.Name, names.LabelClusterUID: c.UID}
}

func (c Cluster) owns(obj metav1.Object) bool {
	return obj != nil && obj.GetLabels()[names.LabelClusterUID] == c.UID
}

func (c Cluster) options() translate.Options {
	apiServer, dns := controlplane.SystemPods(c.Name, c.UID)
	addresses := translate.Addresses{Cluster: c.Name, Domain: c.AppDomain, Pods: c.GatewayPods}
	if g := c.AppGateway; g != nil {
		addresses.Parent = gatewayv1.ParentReference{
			Group: new(gatewayv1.Group(gatewayv1.GroupName)), Kind: new(gatewayv1.Kind("Gateway")),
			Namespace: new(gatewayv1.Namespace(g.Namespace)), Name: gatewayv1.ObjectName(g.Name), SectionName: new(gatewayv1.SectionName(g.Section)),
		}
	}
	return translate.Options{
		Namespace: c.workload(), OwnerLabels: c.labels(),
		APIAddress: c.APIAddress, DNSAddress: c.DNSAddress, ClusterDomain: c.Domain, NodeSelector: c.NodeSelector,
		APIServer: apiServer, DNS: dns, Egress: c.Egress, Addresses: addresses,
	}
}

// withEgress adds the allowance, which the operator writes on the host. A change of it needs no restart.
func (c Cluster) withEgress(ctx context.Context, host client.Reader) (Cluster, error) {
	policy := &networkingv1.NetworkPolicy{}
	if err := host.Get(ctx, client.ObjectKey{Namespace: c.workload(), Name: names.EgressPolicy}, policy); err != nil {
		return c, fmt.Errorf("allowance for egress: %w", err)
	}
	c.Egress = translate.Allowances(policy)
	return c, nil
}

// Side is one of the two clusters. Client may read from a cache; Live never does.
type Side struct {
	client.Client
	Live client.Reader
}

// validIdentity checks what a hostile API server could have sent, before it is used in a name, a log or a path.
func validIdentity(obj metav1.Object) bool {
	return len(validation.IsDNS1123Label(obj.GetNamespace())) == 0 &&
		len(validation.IsDNS1123Subdomain(obj.GetName())) == 0 &&
		isUUID(string(obj.GetUID()))
}

func isUUID(s string) bool {
	if len(s) != len(uuid.NewUUID()) {
		return false
	}
	for i, r := range s {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if r != '-' {
				return false
			}
		case (r < '0' || r > '9') && (r < 'a' || r > 'f'):
			return false
		}
	}
	return true
}

// matches reports whether a host object belongs to exactly this virtual object.
func (c Cluster) matches(host, virtual metav1.Object) bool {
	return c.owns(host) && host.GetAnnotations()[translate.AnnotationUID] == string(virtual.GetUID())
}

// live reads an object without the cache and returns false when it does not exist.
func live(ctx context.Context, r client.Reader, namespace, name string, obj client.Object) (bool, error) {
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj)
	return err == nil, client.IgnoreNotFound(err)
}
