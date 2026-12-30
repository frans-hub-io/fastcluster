// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Settings are the flags of the operator that shape the host objects of every cluster.
type Settings struct {
	// OperatorNamespace may reach every virtual API server.
	OperatorNamespace string
	// HostAPIPorts are the ports of the host API server that syncers may reach.
	HostAPIPorts []int
	// HostCIDRs are the Pod and node ranges of the host.
	HostCIDRs []string
	// ConsoleURL is the public URL of the console, as ParseConsoleURL returns it. Empty means no console.
	ConsoleURL string
	// APIGateway carries the addresses of virtual API servers, AppGateway those of applications.
	APIGateway, AppGateway Gateway
}

// Listener is a listener of a Gateway on the host.
type Listener struct{ Namespace, Name, Section string }

// String returns the form that ParseListener reads.
func (l Listener) String() string { return l.Namespace + "/" + l.Name + "/" + l.Section }

// Gateway is a listener with its domain and the Pods that serve it. The zero value means that there is none.
type Gateway struct {
	Listener     Listener
	Domain       string
	PodNamespace string
	Pods         *metav1.LabelSelector
}

// Enabled reports whether the administrator has set this Gateway.
func (g Gateway) Enabled() bool { return g.Domain != "" }

// ParseListener reads <namespace>/<name>/<listener>.
func ParseListener(text string) (Listener, error) {
	parts := strings.Split(text, "/")
	if len(parts) != 3 || len(validation.IsDNS1123Label(parts[0])) > 0 || len(validation.IsDNS1123Subdomain(parts[1])) > 0 || len(validation.IsDNS1123Subdomain(parts[2])) > 0 {
		return Listener{}, fmt.Errorf("%q is not <namespace>/<name>/<listener>", text)
	}
	return Listener{Namespace: parts[0], Name: parts[1], Section: parts[2]}, nil
}

// ParseGateway reads a listener, a domain and <namespace>/<label selector>. All three are set or none.
func ParseGateway(listener, domain, pods string) (Gateway, error) {
	if listener == "" && domain == "" && pods == "" {
		return Gateway{}, nil
	}
	if listener == "" || domain == "" || pods == "" {
		return Gateway{}, errors.New("the listener, the domain and the Pods of a Gateway belong together")
	}
	l, err := ParseListener(listener)
	if err != nil {
		return Gateway{}, err
	}
	if len(validation.IsDNS1123Subdomain(domain)) > 0 {
		return Gateway{}, fmt.Errorf("%q is not a domain", domain)
	}
	namespace, text, _ := strings.Cut(pods, "/")
	selector, err := metav1.ParseToLabelSelector(text)
	if err != nil {
		return Gateway{}, fmt.Errorf("%q: %w", pods, err)
	}
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(selector.MatchLabels)+len(selector.MatchExpressions) == 0 {
		return Gateway{}, fmt.Errorf("%q is not <namespace>/<label selector>", pods)
	}
	return Gateway{Listener: l, Domain: domain, PodNamespace: namespace, Pods: selector}, nil
}

// SeparateDomains refuses an API domain and an application domain that are equal or one inside the other. A browser would
// give an application the cookies of the other domain, and one name could belong to both.
func SeparateDomains(api, app Gateway) error {
	if !api.Enabled() || !app.Enabled() {
		return nil
	}
	if a, b := "."+api.Domain, "."+app.Domain; strings.HasSuffix(a, b) || strings.HasSuffix(b, a) {
		return fmt.Errorf("the API domain %s and the application domain %s must be separate, neither equal nor one inside the other", api.Domain, app.Domain)
	}
	return nil
}

// ParseConsoleURL returns the origin of the console in the form that browsers use. Tokens carry it, so both sides must
// write it the same way.
func ParseConsoleURL(text string) (string, error) {
	if text == "" {
		return "", nil
	}
	u, err := url.Parse(text)
	if err != nil {
		return "", err
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("%q does not start with https://; virtual API servers accept credentials only from an https issuer", text)
	}
	if u.Host == "" || u.User != nil || strings.TrimSuffix(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q is not an origin such as https://console.example.com", text)
	}
	host := strings.ToLower(u.Hostname())
	if address, err := netip.ParseAddr(host); err == nil && address.Is6() && address.Zone() == "" {
		host = "[" + address.String() + "]"
	} else if len(validation.IsDNS1123Subdomain(host)) > 0 {
		return "", fmt.Errorf("%q has no valid host name", text)
	}
	if port := u.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return "https://" + host, nil
}

// ParseCIDRs reads network addresses, separated by commas.
func ParseCIDRs(text string) ([]string, error) {
	var out []string
	for _, item := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' }) {
		prefix, err := netip.ParsePrefix(item)
		if err != nil || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
			return nil, fmt.Errorf("%q is not a network address", item)
		}
		out = append(out, prefix.String())
	}
	return out, nil
}
