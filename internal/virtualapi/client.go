// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package virtualapi connects to virtual API servers, whose answers a developer may control.
package virtualapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const maxErrorLength = 300

var errRedirect = errors.New("the virtual API server answered with a redirect")

// NewClient returns a client that reads at most limit bytes of each answer and never follows a redirect. One virtual
// cluster must not be able to use up the memory of a process that serves all of them.
func NewClient(config *rest.Config, limit int64) (kubernetes.Interface, error) {
	return kubernetes.NewForConfig(Limited(config, limit))
}

// Limited returns a copy of the configuration with the rules of NewClient, for other kinds of clients.
func Limited(config *rest.Config, limit int64) *rest.Config {
	config = NoRedirects(config)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper { return limiter{next, limit} })
	return config
}

// NoRedirects returns a copy of the configuration whose clients fail on a redirect instead of following it.
func NoRedirects(config *rest.Config) *rest.Config {
	config = rest.CopyConfig(config)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper { return noRedirects{next} })
	return config
}

type noRedirects struct{ next http.RoundTripper }

func (n noRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := n.next.RoundTrip(req)
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.Header.Get("Location") != "" {
		_ = resp.Body.Close()
		return nil, errRedirect
	}
	return resp, err
}

type limiter struct {
	next  http.RoundTripper
	limit int64
}

func (l limiter) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := l.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	// The transport has already decompressed the body.
	resp.Body = &limitedBody{resp.Body, l.limit}
	return resp, nil
}

type limitedBody struct {
	io.ReadCloser
	left int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errors.New("the answer of the virtual API server is too large")
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

// Error shortens and escapes the text of an error before it goes to a log or a status on the host.
func Error(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("virtual API: %.*q", maxErrorLength, err.Error())
}
