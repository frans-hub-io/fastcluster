// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/proxy"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const maxErrorBody = 64 << 10

// streamingHeaders are the only request headers that reach the host. Others could carry another identity.
var streamingHeaders = []string{
	"Connection", "Upgrade", "X-Stream-Protocol-Version",
	"Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Protocol", "Sec-Websocket-Extensions",
}

// Streaming answers the four kubelet paths for logs, exec, attach and port-forward. It joins each request with the same
// subresource of the host Pod.
type Streaming struct {
	Cluster       Cluster
	Host, Virtual Side

	pods    rest.Interface
	plain   http.RoundTripper
	upgrade proxy.UpgradeRequestRoundTripper
}

// NewStreaming prepares the connections to the host API server.
func NewStreaming(c Cluster, host, virtual Side, config *rest.Config) (*Streaming, error) {
	clients, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	plain, err := rest.TransportFor(config)
	if err != nil {
		return nil, err
	}
	transportConfig, err := config.TransportConfig()
	if err != nil {
		return nil, err
	}
	tlsConfig, err := transport.TLSConfigFor(transportConfig)
	if err != nil {
		return nil, err
	}
	credentials, err := transport.HTTPWrappersForConfig(transportConfig, proxy.MirrorRequest)
	if err != nil {
		return nil, err
	}
	connection := utilnet.SetOldTransportDefaults(&http.Transport{TLSClientConfig: tlsConfig})
	return &Streaming{
		Cluster: c, Host: host, Virtual: virtual, pods: clients.CoreV1().RESTClient(), plain: plain,
		upgrade: proxy.NewUpgradeRequestRoundTripper(connection, credentials),
	}, nil
}

// Handler returns the HTTP handler. Every other path of a kubelet is unknown here.
func (s *Streaming) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containerLogs/{namespace}/{pod}/{container}", func(w http.ResponseWriter, r *http.Request) {
		options, err := logOptions(r.URL.Query())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		options.Container = r.PathValue("container")
		s.join(w, r, "log", options)
	})
	for _, method := range []string{"GET ", "POST "} {
		mux.HandleFunc(method+"/exec/{namespace}/{pod}/{container}", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			s.join(w, r, "exec", &corev1.PodExecOptions{
				Container: r.PathValue("container"), Command: q["command"],
				Stdin: isSet(q, "input"), Stdout: isSet(q, "output"), Stderr: isSet(q, "error"), TTY: isSet(q, "tty"),
			})
		})
		mux.HandleFunc(method+"/attach/{namespace}/{pod}/{container}", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			s.join(w, r, "attach", &corev1.PodAttachOptions{
				Container: r.PathValue("container"),
				Stdin:     isSet(q, "input"), Stdout: isSet(q, "output"), Stderr: isSet(q, "error"), TTY: isSet(q, "tty"),
			})
		})
		mux.HandleFunc(method+"/portForward/{namespace}/{pod}", func(w http.ResponseWriter, r *http.Request) {
			options := &corev1.PodPortForwardOptions{}
			for _, value := range r.URL.Query()["port"] {
				for _, item := range strings.Split(value, ",") {
					port, err := strconv.ParseUint(item, 10, 16)
					if err != nil || port == 0 {
						http.Error(w, "invalid port", http.StatusBadRequest)
						return
					}
					options.Ports = append(options.Ports, int32(port))
				}
			}
			s.join(w, r, "portforward", options)
		})
	}
	return mux
}

func isSet(q url.Values, name string) bool { return q.Get(name) == "1" || q.Get(name) == "true" }

func logOptions(q url.Values) (*corev1.PodLogOptions, error) {
	options := &corev1.PodLogOptions{Follow: isSet(q, "follow"), Previous: isSet(q, "previous"), Timestamps: isSet(q, "timestamps")}
	for name, target := range map[string]**int64{"sinceSeconds": &options.SinceSeconds, "tailLines": &options.TailLines, "limitBytes": &options.LimitBytes} {
		if value := q.Get(name); value != "" {
			number, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, errors.New("invalid " + name)
			}
			*target = &number
		}
	}
	if value := q.Get("sinceTime"); value != "" {
		at, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return nil, errors.New("invalid sinceTime")
		}
		options.SinceTime = new(metav1.NewTime(at))
	}
	switch stream := q.Get("stream"); stream {
	case "", corev1.LogStreamAll:
	case corev1.LogStreamStdout, corev1.LogStreamStderr:
		options.Stream = &stream
	default:
		return nil, errors.New("invalid stream")
	}
	return options, nil
}

// join sends the request to the host Pod of the virtual one. The host request is built from the parsed options only.
func (s *Streaming) join(w http.ResponseWriter, r *http.Request, subresource string, options runtime.Object) {
	container := r.PathValue("container")
	if container != "" && len(validation.IsDNS1123Label(container)) > 0 {
		http.Error(w, "invalid container name", http.StatusBadRequest)
		return
	}
	host, status := s.hostPod(r)
	if host == nil {
		http.Error(w, http.StatusText(status), status)
		return
	}
	verb := s.pods.Get()
	if r.Method == http.MethodPost {
		verb = s.pods.Post()
	}
	target := verb.Resource("pods").Namespace(host.Namespace).Name(host.Name).SubResource(subresource).VersionedParams(options, clientgoscheme.ParameterCodec).URL()

	request := r.Clone(r.Context())
	request.URL.RawQuery = target.RawQuery
	request.Header = http.Header{}
	for _, name := range streamingHeaders {
		if values := r.Header.Values(name); len(values) > 0 {
			request.Header[name] = values
		}
	}
	virtual := r.PathValue("pod")
	handler := proxy.NewUpgradeAwareHandler(target, virtualNames{s.plain, strings.NewReplacer(host.Name, virtual, host.Namespace, r.PathValue("namespace"))},
		false, subresource != "log", responder{})
	handler.UpgradeTransport = s.upgrade
	handler.UseLocationHost = true
	handler.RejectForwardingRedirects = true
	handler.ServeHTTP(w, request)
}

// hostPod finds the host Pod of the running virtual Pod with this name. It works during a pause too.
func (s *Streaming) hostPod(r *http.Request) (*corev1.Pod, int) {
	namespace, name := r.PathValue("namespace"), r.PathValue("pod")
	virtual, host := &corev1.Pod{}, &corev1.Pod{}
	for _, read := range []func() (bool, error){
		func() (bool, error) { return live(r.Context(), s.Virtual.Live, namespace, name, virtual) },
		func() (bool, error) {
			return live(r.Context(), s.Host, s.Cluster.workload(), translate.HostName(namespace, name), host)
		},
	} {
		found, err := read()
		if err != nil {
			log.FromContext(r.Context()).Error(err, "Cannot find the Pod of a streaming request")
			return nil, http.StatusServiceUnavailable
		}
		if !found {
			return nil, http.StatusNotFound
		}
	}
	if !validIdentity(virtual) || !s.Cluster.matches(host, virtual) {
		return nil, http.StatusNotFound
	}
	return host, 0
}

type responder struct{}

func (responder) Error(w http.ResponseWriter, r *http.Request, err error) {
	if apierrors.IsBadRequest(err) {
		http.Error(w, "an upgrade request is required", http.StatusBadRequest)
		return
	}
	log.FromContext(r.Context()).Info("A streaming request failed", "error", shorten(err.Error(), 300))
	http.Error(w, "the node does not answer", http.StatusBadGateway)
}

// virtualNames puts the names that the developer knows into the errors of the host.
type virtualNames struct {
	next  http.RoundTripper
	names *strings.Replacer
}

func (v virtualNames) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := v.next.RoundTrip(r)
	if err != nil || resp.StatusCode < http.StatusBadRequest {
		return resp, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	status := &metav1.Status{}
	if runtime.DecodeInto(clientgoscheme.Codecs.UniversalDeserializer(), body, status) == nil && status.Message != "" {
		body = []byte(status.Message)
		resp.Header.Set("Content-Type", "text/plain")
	}
	body = []byte(v.names.Replace(string(body)))
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	resp.Header.Del("Content-Length")
	return resp, nil
}
