// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

// labelNoPods is a label that no host Pod has: virtual labels are renamed.
const labelNoPods = names.Prefix + "no-pods"

// TakesSlices reports whether a host Service gets its endpoints from the developer. The host names none of its own then.
func TakesSlices(host *corev1.Service) bool {
	return host.Spec.Selector[labelNoPods] != "" && strings.HasPrefix(host.Name, UnselectedPrefix)
}

// NeedsHostService reports whether a virtual Service has an address, which only a host Service can serve.
func NeedsHostService(virtual *corev1.Service) bool {
	return virtual.Spec.Type != corev1.ServiceTypeExternalName && virtual.Spec.ClusterIP != corev1.ClusterIPNone && !isAPIService(virtual)
}

func isAPIService(virtual *corev1.Service) bool {
	return virtual.Namespace == corev1.NamespaceDefault && virtual.Name == "kubernetes"
}

// Service returns the host Service without an address, and the fields that have no effect.
func Service(virtual *corev1.Service, opts Options) (*corev1.Service, []string) {
	in := virtual.Spec
	host := &corev1.Service{ObjectMeta: opts.objectMeta(virtual), Spec: corev1.ServiceSpec{
		Type:                     corev1.ServiceTypeClusterIP,
		SessionAffinity:          in.SessionAffinity,
		SessionAffinityConfig:    in.SessionAffinityConfig.DeepCopy(),
		PublishNotReadyAddresses: in.PublishNotReadyAddresses,
		InternalTrafficPolicy:    in.InternalTrafficPolicy,
		TrafficDistribution:      in.TrafficDistribution,
		IPFamilies:               in.IPFamilies,
		IPFamilyPolicy:           in.IPFamilyPolicy,
	}}
	host.Name = ServiceName(virtual.Namespace, virtual.Name, len(in.Selector) > 0)
	for _, p := range in.Ports {
		host.Spec.Ports = append(host.Spec.Ports, corev1.ServicePort{
			Name: p.Name, Protocol: p.Protocol, AppProtocol: p.AppProtocol, Port: p.Port, TargetPort: p.TargetPort,
		})
	}
	host.Spec.Selector = Labels(opts.OwnerLabels, virtual.Namespace, in.Selector)
	if len(in.Selector) == 0 {
		// Without any selector the host would keep the EndpointSlices that it made before, with addresses that nobody
		// updates. It empties them for a selector that matches no Pod.
		host.Spec.Selector[labelNoPods] = "true"
	}

	var ignored []string
	if in.Type == corev1.ServiceTypeNodePort || in.Type == corev1.ServiceTypeLoadBalancer {
		ignored = append(ignored, "spec.type")
	}
	if len(in.ExternalIPs) > 0 {
		ignored = append(ignored, "spec.externalIPs")
	}
	return host, ignored
}

// ServiceLinksName is the host ConfigMap with the service link variables of a virtual namespace. It cannot be the name
// of a copy, which ends in the hash of a namespace and a name.
func ServiceLinksName(namespace string) string { return "links." + hash(namespace) }

// ServiceLinks returns the variables that the kubelet sets for the Services of a namespace.
func ServiceLinks(services []corev1.Service) map[string]string {
	out := map[string]string{}
	for i := range services {
		s := &services[i]
		if !NeedsHostService(s) || s.Spec.ClusterIP == "" || len(s.Spec.Ports) == 0 {
			continue
		}
		name := variable(s.Name)
		out[name+"_SERVICE_HOST"] = s.Spec.ClusterIP
		out[name+"_SERVICE_PORT"] = strconv.Itoa(int(s.Spec.Ports[0].Port))
		for j, p := range s.Spec.Ports {
			protocol := strings.ToLower(string(p.Protocol))
			port := strconv.Itoa(int(p.Port))
			url := fmt.Sprintf("%s://%s", protocol, net.JoinHostPort(s.Spec.ClusterIP, port))
			if p.Name != "" {
				out[name+"_SERVICE_PORT_"+variable(p.Name)] = port
			}
			if j == 0 {
				out[name+"_PORT"] = url
			}
			prefix := fmt.Sprintf("%s_PORT_%s_%s", name, port, strings.ToUpper(protocol))
			out[prefix] = url
			out[prefix+"_PROTO"] = protocol
			out[prefix+"_PORT"] = port
			out[prefix+"_ADDR"] = s.Spec.ClusterIP
		}
	}
	return out
}

func variable(name string) string { return strings.ToUpper(strings.ReplaceAll(name, "-", "_")) }
