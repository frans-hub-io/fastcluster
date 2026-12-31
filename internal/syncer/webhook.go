// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	// AnnotationPending is the time at which a host Service was created for a virtual one that is not stored yet.
	AnnotationPending = names.Prefix + "pending"

	pendingLimit   = 5 * time.Minute
	inFlight       = 2 * time.Second
	maxReviewBytes = 3 << 20
)

// Server is an HTTPS server that accepts one client name of one authority. It runs only on the leader.
type Server struct {
	Address, Dir, ClientCA, ClientName string
	Handler                            http.Handler
}

// Start implements manager.Runnable.
func (s *Server) Start(ctx context.Context) error {
	ca, err := os.ReadFile(filepath.Join(s.Dir, s.ClientCA))
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return fmt.Errorf("%s has no certificate", s.ClientCA)
	}
	return serve(ctx, s.Address, s.Dir, &tls.Config{ClientCAs: pool, ClientAuth: tls.RequestClientCert},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !authentic(r.TLS, pool, s.ClientName) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			s.Handler.ServeHTTP(w, r)
		}))
}

// serve answers with the certificate in dir until the context ends.
func serve(ctx context.Context, address, dir string, config *tls.Config, handler http.Handler) error {
	// New certificates restart the Pod, so one read is enough.
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return err
	}
	config.MinVersion, config.Certificates = tls.VersionTLS12, []tls.Certificate{pair}
	server := &http.Server{Addr: address, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 64 << 10, TLSConfig: config, Handler: handler}
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(stop)
	}()
	if err := server.ListenAndServeTLS("", ""); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func authentic(state *tls.ConnectionState, pool *x509.CertPool, name string) bool {
	if state == nil || len(state.PeerCertificates) == 0 || state.PeerCertificates[0].Subject.CommonName != name {
		return false
	}
	_, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	return err == nil
}

// ServiceWebhook gives a virtual Service the address of a host Service, in the request that creates it.
type ServiceWebhook struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
	Now           func() time.Time
}

// admissionHandler serves the two webhooks of the virtual API server.
func admissionHandler(services *ServiceWebhook, warnings http.Handler) http.Handler {
	hook := &admission.Webhook{Handler: services}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /services", func(rw http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(rw, r.Body, maxReviewBytes)
		hook.ServeHTTP(rw, r)
	})
	mux.Handle("POST /warnings", warnings)
	return mux
}

func deny(code int32, reason metav1.StatusReason, format string, args ...any) admission.Response {
	return admission.Response{AdmissionResponse: admissionv1.AdmissionResponse{
		Result: &metav1.Status{Status: metav1.StatusFailure, Code: code, Reason: reason, Message: shorten(fmt.Sprintf(format, args...), 1000)},
	}}
}

// Handle implements admission.Handler. The client certificate proves only which API server asks. A webhook of the
// developer can point here too, so the request itself is checked, and repeating it changes nothing.
func (w *ServiceWebhook) Handle(ctx context.Context, req admission.Request) admission.Response {
	start := time.Now()
	response := w.handle(ctx, req)
	webhookMetric.WithLabelValues(strconv.FormatBool(response.Allowed)).Observe(time.Since(start).Seconds())
	return response
}

func (w *ServiceWebhook) handle(ctx context.Context, req admission.Request) admission.Response {
	update := req.Operation == admissionv1.Update
	if req.Resource != (metav1.GroupVersionResource{Version: "v1", Resource: "services"}) || req.SubResource != "" || (req.Operation != admissionv1.Create && !update) {
		return deny(http.StatusBadRequest, metav1.StatusReasonBadRequest, "unexpected request")
	}
	virtual := &corev1.Service{}
	if err := json.Unmarshal(req.Object.Raw, virtual); err != nil {
		return deny(http.StatusBadRequest, metav1.StatusReasonBadRequest, "the object is not a Service")
	}
	virtual.Namespace = req.Namespace
	if req.DryRun != nil && *req.DryRun || !translate.NeedsHostService(virtual) {
		return admission.Allowed("")
	}
	if !w.Guard.Writable() {
		return deny(http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable, "the cluster cannot create Services at the moment")
	}

	var patches []jsonpatch.JsonPatchOperation
	set := func(path string, value any) {
		patches = append(patches, jsonpatch.NewOperation("add", path, value))
	}
	if virtual.Name == "" {
		virtual.Name = virtual.GenerateName[:min(len(virtual.GenerateName), 53)] + rand.String(10)
		set("/metadata/name", virtual.Name)
	}
	identity := virtual.DeepCopy()
	identity.UID = "00000000-0000-0000-0000-000000000000"
	if !validIdentity(identity) {
		return admission.Allowed("") // The API server refuses the name with a better message.
	}

	var uid string
	if update {
		uid = string(virtual.UID)
	} else {
		exists, err := live(ctx, w.Virtual.Live, virtual.Namespace, virtual.Name, &corev1.Service{})
		if err != nil {
			return w.failed(ctx, err)
		}
		if exists {
			return alreadyExists(virtual.Name)
		}
	}
	host, response := w.reserve(ctx, virtual, uid)
	if response != nil {
		return *response
	}
	if virtual.Spec.ClusterIP != "" && virtual.Spec.ClusterIP != host.Spec.ClusterIP {
		return deny(http.StatusUnprocessableEntity, metav1.StatusReasonInvalid, "spec.clusterIP: the address is chosen by the cluster and cannot be set")
	}

	set("/spec/clusterIP", host.Spec.ClusterIP)
	set("/spec/clusterIPs", host.Spec.ClusterIPs)
	set("/spec/ipFamilies", host.Spec.IPFamilies)
	set("/spec/ipFamilyPolicy", host.Spec.IPFamilyPolicy)
	if len(virtual.Finalizers) == 0 {
		set("/metadata/finalizers", []string{Finalizer})
	} else {
		set("/metadata/finalizers/-", Finalizer)
	}
	return admission.Patched("", patches...)
}

func (w *ServiceWebhook) failed(ctx context.Context, err error) admission.Response {
	log.FromContext(ctx).Error(err, "Cannot reserve a Service address")
	return deny(http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable, "the cluster cannot create Services at the moment")
}

// busy tells the client when to come back. The Service keeps its turn until then.
func busy(ctx context.Context, err error) admission.Response {
	wait, _ := later(ctx, err)
	seconds := int32(wait/time.Second) + 1
	response := deny(http.StatusTooManyRequests, metav1.StatusReasonTooManyRequests,
		"this cluster writes to the host faster than the host takes it (%d KiB per second); try again in %d seconds", writeRate>>10, seconds)
	response.Result.Details = &metav1.StatusDetails{RetryAfterSeconds: seconds}
	return response
}

func alreadyExists(name string) admission.Response {
	return deny(http.StatusConflict, metav1.StatusReasonAlreadyExists, "services %q already exists", name)
}

// stored waits for a request that reserved the same name a moment ago. Without the wait the slower of two requests gets
// an error about an address that the developer never chose.
func (w *ServiceWebhook) stored(ctx context.Context, virtual, host *corev1.Service) (bool, error) {
	since, err := time.Parse(time.RFC3339, host.Annotations[AnnotationPending])
	if err != nil || w.Now().Sub(since) > inFlight {
		return false, nil
	}
	for range 10 {
		if exists, err := live(ctx, w.Virtual.Live, virtual.Namespace, virtual.Name, &corev1.Service{}); exists || err != nil {
			return exists, err
		}
		if !sleep(ctx, inFlight/20) {
			break
		}
	}
	return false, nil
}

// reserve returns the host Service for a virtual one that is not stored yet, or the answer that refuses it.
func (w *ServiceWebhook) reserve(ctx context.Context, virtual *corev1.Service, uid string) (*corev1.Service, *admission.Response) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	refuse := func(r admission.Response) (*corev1.Service, *admission.Response) { return nil, &r }

	desired, _ := translate.Service(virtual, w.Cluster.options())
	if uid == "" {
		delete(desired.Annotations, translate.AnnotationUID)
		desired.Annotations[AnnotationPending] = w.Now().UTC().Format(time.RFC3339)
	}
	for range 3 {
		hosts, err := hostServices(ctx, w.Host.Live, w.Cluster, virtual.Namespace, virtual.Name)
		if err != nil {
			return refuse(w.failed(ctx, err))
		}
		// A Service that is stored keeps its host name. A reservation counts only for the name that this one needs.
		i := slices.IndexFunc(hosts, func(h *corev1.Service) bool { return h.Annotations[translate.AnnotationUID] != "" })
		if i < 0 {
			i = slices.IndexFunc(hosts, func(h *corev1.Service) bool { return h.Name == desired.Name })
		}
		if i < 0 {
			if virtual.Spec.ClusterIP != "" {
				return refuse(deny(http.StatusUnprocessableEntity, metav1.StatusReasonInvalid, "spec.clusterIP: the address is chosen by the cluster and cannot be set"))
			}
			created := desired.DeepCopy()
			err := w.Host.Create(ctx, created)
			switch {
			case isDelayed(err):
				return refuse(busy(ctx, err))
			case err == nil:
				return created, nil
			case apierrors.IsAlreadyExists(err):
				continue
			case apierrors.IsInvalid(err):
				// Our own copy has the developer's ports and selector, so the message is about those.
				return refuse(deny(http.StatusUnprocessableEntity, metav1.StatusReasonInvalid, "%s", strings.ReplaceAll(err.Error(), desired.Name, virtual.Name)))
			case apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota: "+controlplane.BudgetName):
				return refuse(deny(http.StatusForbidden, metav1.StatusReasonForbidden, "%s: too many Services", reasonBudget))
			default:
				return refuse(w.failed(ctx, err))
			}
		}
		current := hosts[i]
		owner := current.Annotations[translate.AnnotationUID]
		switch {
		case !w.Cluster.owns(current):
			return refuse(deny(http.StatusConflict, metav1.StatusReasonConflict, "%s: the name is taken on the host", reasonConflict))
		case owner != "" && (uid == "" || owner != uid):
			if uid == "" {
				// Another request may have stored the Service, and the reconciler confirmed it, since the caller looked.
				exists, err := live(ctx, w.Virtual.Live, virtual.Namespace, virtual.Name, &corev1.Service{})
				if err != nil {
					return refuse(w.failed(ctx, err))
				}
				if exists {
					return refuse(alreadyExists(virtual.Name))
				}
			}
			return refuse(deny(http.StatusConflict, metav1.StatusReasonConflict, "the host keeps a Service of this name from an earlier state of the cluster; an administrator must release it"))
		case !current.DeletionTimestamp.IsZero():
			return refuse(deny(http.StatusConflict, metav1.StatusReasonConflict, "the previous Service of this name is still being removed; try again"))
		}
		if uid == "" {
			exists, err := w.stored(ctx, virtual, current)
			if err != nil {
				return refuse(w.failed(ctx, err))
			}
			if exists {
				return refuse(alreadyExists(virtual.Name))
			}
		}
		updated := current.DeepCopy()
		copyService(updated, desired)
		if uid == "" {
			updated.Annotations[AnnotationPending] = desired.Annotations[AnnotationPending]
		} else {
			updated.Annotations[translate.AnnotationUID] = uid
			delete(updated.Annotations, AnnotationPending)
		}
		err = w.Host.Patch(ctx, updated, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{}))
		if err == nil {
			return updated, nil
		}
		if isDelayed(err) {
			return refuse(busy(ctx, err))
		}
		if !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			return refuse(w.failed(ctx, err))
		}
	}
	return refuse(deny(http.StatusConflict, metav1.StatusReasonConflict, "the Service was changed at the same time; try again"))
}

// copyService sets what may change on an existing host Service and leaves its address alone.
func copyService(host, desired *corev1.Service) {
	host.Spec.Ports = desired.Spec.Ports
	host.Spec.Selector = desired.Spec.Selector
	host.Spec.SessionAffinity = desired.Spec.SessionAffinity
	host.Spec.SessionAffinityConfig = desired.Spec.SessionAffinityConfig
	host.Spec.PublishNotReadyAddresses = desired.Spec.PublishNotReadyAddresses
	host.Spec.TrafficDistribution = desired.Spec.TrafficDistribution
	if desired.Spec.InternalTrafficPolicy != nil {
		host.Spec.InternalTrafficPolicy = desired.Spec.InternalTrafficPolicy
	}
}
