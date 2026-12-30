// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"slices"
	"testing"
)

func TestParseGateway(t *testing.T) {
	none, err := ParseGateway("", "", "")
	if err != nil || none.Enabled() {
		t.Errorf("no Gateway: %+v %v", none, err)
	}
	got, err := ParseGateway("gateways/shared/https", "apps.example.com", "proxies/gateway.example.com/name=shared,tier in (a,b)")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled() || got.Listener.String() != "gateways/shared/https" || got.PodNamespace != "proxies" ||
		got.Pods.MatchLabels["gateway.example.com/name"] != "shared" || len(got.Pods.MatchExpressions) != 1 {
		t.Errorf("%+v", got)
	}
	for _, c := range [][3]string{
		{"gateways/shared/https", "", ""},
		{"gateways/shared/https", "apps.example.com", ""},
		{"", "apps.example.com", "proxies/app=x"},
		{"gateways/shared", "apps.example.com", "proxies/app=x"},
		{"gateways/shared/https/x", "apps.example.com", "proxies/app=x"},
		{"gateways//https", "apps.example.com", "proxies/app=x"},
		{"gateways/shared/https", "*.example.com", "proxies/app=x"},
		{"gateways/shared/https", "apps.example.com", "app=x"},
		{"gateways/shared/https", "apps.example.com", "proxies"},
		{"gateways/shared/https", "apps.example.com", "proxies/"},
		{"gateways/shared/https", "apps.example.com", "proxies/a b"},
	} {
		if got, err := ParseGateway(c[0], c[1], c[2]); err == nil {
			t.Errorf("%q: %+v", c, got)
		}
	}
}

func TestParseCIDRs(t *testing.T) {
	got, err := ParseCIDRs("198.51.100.0/24,2001:db8::/32")
	if err != nil || !slices.Equal(got, []string{"198.51.100.0/24", "2001:db8::/32"}) {
		t.Errorf("%q %v", got, err)
	}
	if got, err := ParseCIDRs(""); err != nil || got != nil {
		t.Errorf("%q %v", got, err)
	}
	for _, text := range []string{"198.51.100.1/24", "198.51.100.0", "::ffff:198.51.100.0/120", "x"} {
		if got, err := ParseCIDRs(text); err == nil {
			t.Errorf("%s: %q", text, got)
		}
	}
}
