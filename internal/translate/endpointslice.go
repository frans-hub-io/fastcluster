// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
)

// SliceManager is the manager name on host EndpointSlices, which keeps the host controllers away from them.
const SliceManager = "syncer.fastcluster.franshub.io"

// EndpointSlice returns the host copy for a Service without a selector, and the addresses that were left out. An address
// stays only when podOf finds a host Pod of this cluster for it.
func EndpointSlice(virtual *discoveryv1.EndpointSlice, service string, podOf func(address string) *corev1.Pod, opts Options) (*discoveryv1.EndpointSlice, []string) {
	host := &discoveryv1.EndpointSlice{ObjectMeta: opts.objectMeta(virtual), AddressType: virtual.AddressType}
	host.Labels[discoveryv1.LabelServiceName] = ServiceName(virtual.Namespace, service, false)
	host.Labels[discoveryv1.LabelManagedBy] = SliceManager
	for _, p := range virtual.Ports {
		host.Ports = append(host.Ports, discoveryv1.EndpointPort{Name: p.Name, Protocol: p.Protocol, Port: p.Port, AppProtocol: p.AppProtocol})
	}
	var refused []string
	for _, e := range virtual.Endpoints {
		var addresses []string
		var node string
		for _, a := range e.Addresses {
			if pod := podOf(a); pod != nil {
				addresses, node = append(addresses, a), pod.Spec.NodeName
			} else {
				refused = append(refused, a)
			}
		}
		if len(addresses) == 0 {
			continue
		}
		endpoint := discoveryv1.Endpoint{Addresses: addresses, Conditions: discoveryv1.EndpointConditions{
			Ready: e.Conditions.Ready, Serving: e.Conditions.Serving, Terminating: e.Conditions.Terminating,
		}}
		if node != "" {
			endpoint.NodeName = &node
		}
		host.Endpoints = append(host.Endpoints, endpoint)
	}
	return host, refused
}
