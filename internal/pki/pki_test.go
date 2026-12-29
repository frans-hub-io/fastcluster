// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"testing"
	"time"
)

func TestLeafValidity(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	ca, err := NewCA("test", now)
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewCA("test", now)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{CommonName: "a", DNSNames: []string{"a.example.com"}, Validity: 24 * time.Hour, Server: true}
	pair, err := ca.Issue(req, now)
	if err != nil {
		t.Fatal(err)
	}
	renamed := req
	renamed.DNSNames = []string{"b.example.com"}
	for name, c := range map[string]struct {
		ca   KeyPair
		req  Request
		at   time.Time
		want bool
	}{
		"fresh":              {ca, req, now, true},
		"before two thirds":  {ca, req, now.Add(15 * time.Hour), true},
		"after two thirds":   {ca, req, now.Add(17 * time.Hour), false},
		"other names":        {ca, renamed, now, false},
		"same name other CA": {other, req, now, false},
	} {
		if got := c.ca.Valid(pair, c.req, c.at); got != c.want {
			t.Errorf("%s: Valid = %v, want %v", name, got, c.want)
		}
	}
	if ca.Valid(KeyPair{}, req, now) {
		t.Error("an empty pair is valid")
	}
}
