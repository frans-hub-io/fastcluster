// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/pki"
)

const (
	dnsPort       = 5353
	dnsHealthPort = 8080
	dnsReadyPort  = 8181
	dnsDir        = "/etc/fastcluster/dns"

	// DNSUser reads Services, EndpointSlices and Namespaces of the virtual cluster.
	DNSUser = "system:fastcluster:dns"
)

// privateRanges are the ranges whose reverse names never leave the cluster. The resolver of the node could answer them
// with names of the host.
var privateRanges = []string{"10.0.0.0/8", "100.64.0.0/10", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"}

// DNSRules are the rights of the DNS server in the virtual cluster.
var DNSRules = []rbacv1.PolicyRule{
	{APIGroups: []string{""}, Resources: []string{"services", "namespaces"}, Verbs: []string{"list", "watch"}},
	{APIGroups: []string{"discovery.k8s.io"}, Resources: []string{"endpointslices"}, Verbs: []string{"list", "watch"}},
}

// corefile answers everything inside the cluster domain itself. Two names have no useful record in the virtual cluster:
// the API Service, whose virtual address is the API server of the host, and the DNS Service, which has no virtual object.
func corefile(vc *v1alpha1.VirtualCluster, serviceCIDRs []string, addresses Addresses) string {
	zones := append([]string{ClusterDomain}, privateRanges...)
	for _, cidr := range serviceCIDRs {
		if prefix, err := netip.ParsePrefix(cidr); err == nil && !prefix.Addr().IsPrivate() {
			zones = append(zones, prefix.Masked().String())
		}
	}
	upstreams := "/etc/resolv.conf"
	if len(vc.Spec.DNS.Upstreams) > 0 {
		upstreams = strings.Join(vc.Spec.DNS.Upstreams, " ")
	}
	return fmt.Sprintf(`.:%d {
    errors
    health :%d {
        lameduck 5s
    }
    ready :%d
    hosts {
        %s kubernetes.default.svc.%s
        %s kube-dns.kube-system.svc.%s
        ttl 30
        fallthrough
    }
    kubernetes %s {
        kubeconfig %s/kubeconfig
        pods insecure
        ttl 30
    }
    forward . %s {
        max_concurrent 1000
    }
    cache 30
    loop
    loadbalance
}
`, dnsPort, dnsHealthPort, dnsReadyPort, addresses.API, ClusterDomain, addresses.DNS, ClusterDomain, strings.Join(zones, " "), dnsDir, upstreams)
}

// DNSSecret returns the configuration and the credentials of the DNS server.
func DNSSecret(vc *v1alpha1.VirtualCluster, serviceCIDRs []string, addresses Addresses, root, current map[string][]byte, now time.Time) (map[string][]byte, error) {
	pair, err := leaf(ca(root, "client-ca"), pki.KeyPair{Cert: current["client.crt"], Key: current["client.key"]},
		pki.Request{CommonName: DNSUser, Validity: componentCertValidity}, now)
	if err != nil {
		return nil, err
	}
	// By address: the DNS server uses the resolver of the node, which does not know the names of the host cluster.
	kubeconfig, err := kubeconfig(vc.Name, "https://"+net.JoinHostPort(addresses.API, "443"), root["serving-ca.crt"], pair)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		"client.crt": pair.Cert, "client.key": pair.Key, "kubeconfig": kubeconfig,
		"Corefile": []byte(corefile(vc, serviceCIDRs, addresses)),
	}, nil
}

// DNSService gives the virtual DNS server its address, which is part of every Pod.
func DNSService(vc *v1alpha1.VirtualCluster) *corev1.Service {
	port := func(name string, protocol corev1.Protocol) corev1.ServicePort {
		return corev1.ServicePort{Name: name, Protocol: protocol, Port: 53, TargetPort: intstr.FromInt32(dnsPort)}
	}
	return &corev1.Service{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.DNSService, names.ComponentDNS),
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: Labels(vc, names.ComponentDNS),
			Ports:    []corev1.ServicePort{port("dns", corev1.ProtocolUDP), port("dns-tcp", corev1.ProtocolTCP)},
		},
	}
}

// DNS runs CoreDNS. It lives in the system namespace, so it does not use the budget.
func DNS(vc *v1alpha1.VirtualCluster, images Images, secretHash string) *appsv1.Deployment {
	labels := Labels(vc, names.ComponentDNS)
	probe := func(path string, port, failures int32) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler:   corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromInt32(port), Scheme: corev1.URISchemeHTTP}},
			TimeoutSeconds: 5, PeriodSeconds: 5, FailureThreshold: failures, SuccessThreshold: 1,
		}
	}
	return &appsv1.Deployment{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.ComponentDNS, names.ComponentDNS),
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(2)), MinReadySeconds: minReadySeconds,
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType, RollingUpdate: &appsv1.RollingUpdateDeployment{
				MaxUnavailable: new(intstr.FromInt32(1)), MaxSurge: new(intstr.FromInt32(1)),
			}},
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{names.AnnotationPKIHash: secretHash}},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false),
					EnableServiceLinks:           new(false),
					DNSPolicy:                    corev1.DNSDefault,
					SecurityContext:              podContext(),
					TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
						MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.ScheduleAnyway,
						LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
					}},
					Containers: []corev1.Container{{
						Name:           "coredns",
						Image:          images.DNS,
						Args:           []string{"-conf", dnsDir + "/Corefile"},
						Resources:      resources("25m", "32Mi", "500m", "170Mi"),
						LivenessProbe:  probe("/health", dnsHealthPort, 12),
						ReadinessProbe: probe("/ready", dnsReadyPort, 3),
						VolumeMounts:   []corev1.VolumeMount{{Name: "config", MountPath: dnsDir, ReadOnly: true}},
						// The binary has this file capability, see restrictedContext.
						SecurityContext: restrictedContext("NET_BIND_SERVICE"),
					}},
					Volumes: []corev1.Volume{secretVolume("config", names.ComponentDNS)},
				},
			},
		},
	}
}
