// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/pki"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// kubelet plays the kubelet of the node host-1: it repeats the request, or the bytes of an upgraded connection.
func (w *world) kubelet() func() []string {
	w.Helper()
	var mu sync.Mutex
	var seen []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.Header.Get("Upgrade") == "" {
			if strings.HasSuffix(r.URL.Path, "/broken") {
				http.Error(rw, "no container in "+r.URL.Path, http.StatusBadRequest)
				return
			}
			fmt.Fprint(rw, "hello from the log")
			return
		}
		conn, buffer, err := http.NewResponseController(rw).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", r.Header.Get("Upgrade"))
		_, _ = io.Copy(conn, buffer)
	}))
	w.Cleanup(server.Close)
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	number, _ := strconv.Atoi(port)
	node := &corev1.Node{}
	w.must(w.host.Get(w.Context(), client.ObjectKey{Name: "host-1"}, node))
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "127.0.0.1"}}
	node.Status.DaemonEndpoints.KubeletEndpoint.Port = int32(number)
	w.must(w.host.Status().Update(w.Context(), node))
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// streamingClient returns the TLS configuration of a client with this key pair.
func streamingClient(t *testing.T, pair pki.KeyPair) *tls.Config {
	t.Helper()
	ca, err := os.ReadFile(filepath.Join(serverDir, "serving-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	config := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if pair.Cert != nil {
		cert, err := tls.X509KeyPair(pair.Cert, pair.Key)
		if err != nil {
			t.Fatal(err)
		}
		config.Certificates = []tls.Certificate{cert}
	}
	return config
}

func certificate(t *testing.T, name string) pki.KeyPair {
	t.Helper()
	cert, err1 := os.ReadFile(filepath.Join(serverDir, "clients", name+".crt"))
	key, err2 := os.ReadFile(filepath.Join(serverDir, "clients", name+".key"))
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	return pki.KeyPair{Cert: cert, Key: key}
}

func TestStreaming(t *testing.T) {
	w := newWorld(t)
	requests := w.kubelet()
	w.serve()
	w.pod("web", nil)
	w.run("web")
	hostName := translate.HostName(w.namespace, "web")

	get := func(config *tls.Config, path string) (int, string) {
		t.Helper()
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+streamingAddress+path, nil)
		request.Header.Set("Impersonate-User", "somebody")
		request.Header.Set("Authorization", "Bearer x")
		response, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: config}}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	api := streamingClient(t, certificate(t, "streaming-client"))
	pod := "/" + w.namespace + "/web"

	for name, config := range map[string]*tls.Config{
		"nobody":        streamingClient(t, pki.KeyPair{}),
		"the developer": streamingClient(t, certificate(t, "developer")),
		"front proxy":   streamingClient(t, certificate(t, "front-proxy-client")),
		"webhook":       streamingClient(t, certificate(t, "webhook-client")),
	} {
		if code, _ := get(config, "/containerLogs"+pod+"/main"); code != http.StatusUnauthorized {
			t.Errorf("%s got %d", name, code)
		}
	}

	if code, body := get(api, "/containerLogs"+pod+"/main?follow=true&tailLines=5&container=other&pretty=1"); code != http.StatusOK || body != "hello from the log" {
		t.Errorf("logs: %d %q", code, body)
	}
	seen := requests()
	last := seen[len(seen)-1]
	if !strings.HasPrefix(last, "/containerLogs/"+w.workload()+"/"+hostName+"/main?") || !strings.Contains(last, "follow=true") || !strings.Contains(last, "tailLines=5") || strings.Contains(last, "other") {
		t.Errorf("the host kubelet got %s", last)
	}
	for path, want := range map[string]int{
		"/containerLogs" + pod + "/main?tailLines=x":                http.StatusBadRequest,
		"/containerLogs/" + w.namespace + "/other/main":             http.StatusNotFound,
		"/containerLogs/kube-system/" + hostName + "/main":          http.StatusNotFound,
		"/containerLogs/" + w.workload() + "/" + hostName + "/main": http.StatusNotFound,
		"/exec" + pod + "/main?command=id":                          http.StatusBadRequest,
		"/pods":                                                     http.StatusNotFound,
		"/metrics":                                                  http.StatusNotFound,
		"/run" + pod + "/main":                                      http.StatusNotFound,
		"/configz":                                                  http.StatusNotFound,
	} {
		if code, body := get(api, path); code != want {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}

	for path, want := range map[string]string{
		"/exec" + pod + "/main?command=sh&command=-c&command=a+b&input=1&output=1&tty=1": "/exec/" + w.workload() + "/" + hostName + "/main?command=sh&command=-c&command=a+b&input=1&output=1&tty=1",
		"/attach" + pod + "/main?output=1&error=1":                                       "/attach/" + w.workload() + "/" + hostName + "/main?error=1&output=1",
		"/portForward" + pod: "/portForward/" + w.workload() + "/" + hostName,
	} {
		conn, err := tls.Dial("tcp", streamingAddress, api)
		w.must(err)
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: SPDY/3.1\r\nX-Stream-Protocol-Version: v4.channel.k8s.io\r\n\r\n", path)
		reader := bufio.NewReader(conn)
		response, err := http.ReadResponse(reader, nil)
		w.must(err)
		if response.StatusCode != http.StatusSwitchingProtocols {
			body, _ := io.ReadAll(response.Body)
			t.Errorf("%s: %d %s", path, response.StatusCode, body)
			_ = conn.Close()
			continue
		}
		fmt.Fprint(conn, "ping\n")
		if line, err := reader.ReadString('\n'); line != "ping\n" {
			t.Errorf("%s: %q %v", path, line, err)
		}
		_ = conn.Close()
		if seen := requests(); seen[len(seen)-1] != want {
			t.Errorf("the host kubelet got %s, want %s", seen[len(seen)-1], want)
		}
	}

	// Another Pod under the same name is not the one that runs on the host.
	w.stop()
	p := w.virtualPod("web")
	w.dropFinalizers(w.virtual, p)
	w.must(w.virtual.Delete(t.Context(), p, client.GracePeriodSeconds(0)))
	w.pod("web", nil)
	w.start()
	w.eventually("the server answers", func() bool {
		conn, err := net.Dial("tcp", streamingAddress)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	if code, _ := get(api, "/containerLogs"+pod+"/main"); code != http.StatusNotFound {
		t.Errorf("a held Pod is reachable: %d", code)
	}
}
