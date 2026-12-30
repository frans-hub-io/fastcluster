// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"errors"
	"math/big"
	"slices"
	"strings"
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

func TestSeparateDomains(t *testing.T) {
	gateway := func(domain string) Gateway {
		g, err := ParseGateway("gateways/shared/https", domain, "proxies/app=x")
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	for _, c := range []struct {
		api, app string
		allowed  bool
	}{
		{"api.example.com", "apps.example.com", true},
		{"api.example.com", "myapi.example.com", true},
		{"example.com", "example.com", false},
		{"api.apps.example.com", "apps.example.com", false},
		{"example.com", "apps.example.com", false},
	} {
		if err := SeparateDomains(gateway(c.api), gateway(c.app)); (err == nil) != c.allowed {
			t.Errorf("%s and %s: %v", c.api, c.app, err)
		}
	}
	if err := errors.Join(SeparateDomains(gateway("example.com"), Gateway{}), SeparateDomains(Gateway{}, gateway("example.com")), SeparateDomains(Gateway{}, Gateway{})); err != nil {
		t.Error(err)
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

func TestParseConsoleURL(t *testing.T) {
	for text, want := range map[string]string{
		"":                                 "",
		"https://console.example.com":      "https://console.example.com",
		"https://console.example.com/":     "https://console.example.com",
		"https://Console.example.com:443":  "https://console.example.com",
		"https://console.example.com:8443": "https://console.example.com:8443",
		"https://198.51.100.1":             "https://198.51.100.1",
		"https://[2001:DB8:0::1]:8443":     "https://[2001:db8::1]:8443",
	} {
		if got, err := ParseConsoleURL(text); err != nil || got != want {
			t.Errorf("%q: %q %v", text, got, err)
		}
	}
	for _, text := range []string{
		"http://console.example.com", "http://localhost:8080", "console.example.com", "https://", "https://console.example.com/path",
		"https://user@console.example.com", "https://console.example.com?a=b", "https://console.example.com#a", "https://con sole.example.com", "https://a_b.example.com",
	} {
		if got, err := ParseConsoleURL(text); err == nil {
			t.Errorf("%q: %q", text, got)
		}
	}
	if _, err := ParseConsoleURL("http://localhost:8080"); err == nil || !strings.Contains(err.Error(), "only from an https issuer") {
		t.Errorf("the refusal of http does not say why: %v", err)
	}
}

func TestKeyID(t *testing.T) {
	// The example of RFC 7515, appendix A.3. Its thumbprint was computed with another program.
	decode := func(text string) *big.Int {
		data, err := base64.RawURLEncoding.DecodeString(text)
		if err != nil {
			t.Fatal(err)
		}
		return new(big.Int).SetBytes(data)
	}
	x, y := decode("f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU"), decode("x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0")
	point := make([]byte, 65)
	point[0] = 4
	x.FillBytes(point[1:33])
	y.FillBytes(point[33:])
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := KeyID(key); err != nil || id != "oKIywvGUpTVTyxMQ3bwIIeQUudfr_CkLMjCE19ECD-U" {
		t.Errorf("%s %v", id, err)
	}
}
