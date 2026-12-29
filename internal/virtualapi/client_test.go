// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package virtualapi

import (
	"compress/gzip"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

const limit = 64 << 10

func get(t *testing.T, handler http.HandlerFunc) error {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient(&rest.Config{Host: server.URL}, limit)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CoreV1().Namespaces().Get(t.Context(), "x", metav1.GetOptions{})
	return err
}

func namespace(w http.ResponseWriter, size int) []byte {
	w.Header().Set("Content-Type", "application/json")
	return []byte(`{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"x","annotations":{"a":"` + strings.Repeat("a", size) + `"}}}`)
}

func TestAnswerSize(t *testing.T) {
	if err := get(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(namespace(w, 100)) }); err != nil {
		t.Errorf("small answer: %v", err)
	}
	err := get(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(namespace(w, 2*limit)) })
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("large answer: %v", err)
	}
	err = get(t, func(w http.ResponseWriter, _ *http.Request) {
		body := namespace(w, 100*limit)
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		_, _ = z.Write(body)
		_ = z.Close()
	})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("compressed answer: %v", err)
	}
}

func TestRedirect(t *testing.T) {
	var hits atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer other.Close()
	err := get(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) })
	if !errors.Is(err, errRedirect) {
		t.Errorf("got %v", err)
	}
	if hits.Load() != 0 {
		t.Error("the redirect was followed")
	}
}

func TestErrorIsShortAndEscaped(t *testing.T) {
	got := Error(errors.New("a\nb" + strings.Repeat("x", 10000))).Error()
	if strings.Contains(got, "\n") || len(got) > maxErrorLength+50 {
		t.Errorf("%d bytes: %.40s", len(got), got)
	}
}
