// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/pki"
)

const (
	// WebhookPort receives admission requests of the virtual API server.
	WebhookPort = 9443
	// StreamingPort answers like a kubelet.
	StreamingPort = 10250
	// WebhookClient and StreamingClient are the only names that the syncer accepts on these ports.
	WebhookClient   = "fastcluster-webhook-client"
	StreamingClient = "fastcluster-streaming-client"

	staticDir = "/etc/fastcluster/static"
)

// BuiltinGroups are the API groups that kube-apiserver serves itself. A test compares them with a real server.
var BuiltinGroups = []string{
	"", "admissionregistration.k8s.io", "apiextensions.k8s.io", "apiregistration.k8s.io", "apps", "authentication.k8s.io",
	"authorization.k8s.io", "autoscaling", "batch", "certificates.k8s.io", "coordination.k8s.io", "discovery.k8s.io",
	"events.k8s.io", "flowcontrol.apiserver.k8s.io", "internal.apiserver.k8s.io", "networking.k8s.io", "node.k8s.io", "policy",
	"rbac.authorization.k8s.io", "resource.k8s.io", "scheduling.k8s.io", "storage.k8s.io", "storagemigration.k8s.io",
}

// SyncerService gives the syncer the address that the virtual API server uses for webhooks, keys and as every node.
func SyncerService(vc *v1beta1.VirtualCluster) *corev1.Service {
	port := func(name string, number int32) corev1.ServicePort {
		return corev1.ServicePort{Name: name, Protocol: corev1.ProtocolTCP, Port: number, TargetPort: intstr.FromInt32(number)}
	}
	return &corev1.Service{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.ComponentSyncer, names.ComponentSyncer),
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: Labels(vc, names.ComponentSyncer),
			Ports:    []corev1.ServicePort{port("webhook", WebhookPort), port("streaming", StreamingPort), port("keys", KeysPort)},
		},
	}
}

// staticInput is what the files of the admission configuration are built from.
type staticInput struct {
	// dir is where the files are mounted, host is the address and port of the webhook.
	dir, host string
	servingCA []byte
	client    pki.KeyPair
	// routes says whether the syncer needs the HTTPRoute kind.
	routes bool
}

// staticFiles are the files of the admission configuration and the audit policy: the key in the Secret, the path below
// the directory and the function that builds the file. Each kind of webhook and policy has a directory of its own.
var staticFiles = []struct {
	key, path string
	build     func(staticInput) []byte
}{
	{"admission.yaml", "admission.yaml", admissionConfiguration},
	{"audit.yaml", "audit.yaml", auditPolicy},
	{"policies.yaml", "policies/policies.yaml", builtinPolicies},
	{"warnings.yaml", "warnings/warnings.yaml", warningWebhook},
	{"webhook-client.yaml", "webhook-client.yaml", webhookClient},
	{"webhooks.yaml", "webhooks/webhooks.yaml", serviceWebhook},
}

// AdmissionFiles returns the admission configuration and the audit policy of the virtual API server, by the key in its
// Secret. The objects in it are loaded from files, so a cluster-admin can neither see nor remove them. dir is where the files are mounted, host
// is the address and port of the webhook. routes adds what a cluster with application addresses needs.
func AdmissionFiles(dir, host string, servingCA []byte, client pki.KeyPair, routes bool) map[string][]byte {
	out := map[string][]byte{}
	for _, file := range staticFiles {
		out[file.key] = file.build(staticInput{dir, host, servingCA, client, routes})
	}
	return out
}

// AdmissionPaths returns where each of these files belongs below the directory.
func AdmissionPaths() map[string]string {
	out := map[string]string{}
	for _, file := range staticFiles {
		out[file.key] = file.path
	}
	return out
}

// admissionVolume lays the files of the API server Secret out as the admission configuration names them.
func admissionVolume() corev1.Volume {
	volume := secretVolume("static", secretAPIServer)
	for _, file := range staticFiles {
		volume.Secret.Items = append(volume.Secret.Items, corev1.KeyToPath{Key: file.key, Path: file.path})
	}
	slices.SortFunc(volume.Secret.Items, func(a, b corev1.KeyToPath) int { return strings.Compare(a.Key, b.Key) })
	return volume
}

func admissionConfiguration(in staticInput) []byte {
	return fmt.Appendf(nil, `apiVersion: apiserver.config.k8s.io/v1
kind: AdmissionConfiguration
plugins:
- name: MutatingAdmissionWebhook
  configuration:
    apiVersion: apiserver.config.k8s.io/v1
    kind: WebhookAdmissionConfiguration
    kubeConfigFile: %[1]s/webhook-client.yaml
    staticManifestsDir: %[1]s/webhooks
- name: ValidatingAdmissionWebhook
  configuration:
    apiVersion: apiserver.config.k8s.io/v1
    kind: WebhookAdmissionConfiguration
    kubeConfigFile: %[1]s/webhook-client.yaml
    staticManifestsDir: %[1]s/warnings
- name: ValidatingAdmissionPolicy
  configuration:
    apiVersion: apiserver.config.k8s.io/v1
    kind: ValidatingAdmissionPolicyConfiguration
    staticManifestsDir: %[1]s/policies
`, in.dir)
}

func webhookClient(in staticInput) []byte {
	encode := base64.StdEncoding.EncodeToString
	return fmt.Appendf(nil, `apiVersion: v1
kind: Config
users:
- name: %q
  user:
    client-certificate-data: %s
    client-key-data: %s
`, in.host, encode(in.client.Cert), encode(in.client.Key))
}

// serviceWebhook gives Services their address.
func serviceWebhook(in staticInput) []byte {
	return fmt.Appendf(nil, `apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: services.static.k8s.io
webhooks:
- name: services.fastcluster.franshub.io
  admissionReviewVersions: [v1]
  clientConfig:
    url: https://%s/services
    caBundle: %s
  failurePolicy: Fail
  sideEffects: NoneOnDryRun
  timeoutSeconds: 10
  matchConditions:
  - name: not-the-api-service
    expression: "!(request.namespace == 'default' && object.metadata.?name.orValue('') == 'kubernetes')"
  - name: needs-an-address
    expression: "object.spec.?type.orValue('') != 'ExternalName' && object.spec.?clusterIP.orValue('') != 'None' && (oldObject == null || oldObject.spec.?clusterIP.orValue('') == '')"
  rules:
  - apiGroups: [""]
    apiVersions: [v1]
    operations: [CREATE, UPDATE]
    resources: [services]
`, in.host, base64.StdEncoding.EncodeToString(in.servingCA))
}

// warningWebhook tells developers what the host will refuse. Nobody reads the warnings of a controller, and without these
// requests a slow syncer does not slow the controllers down.
func warningWebhook(in staticInput) []byte {
	return fmt.Appendf(nil, `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  name: warnings.static.k8s.io
webhooks:
- name: warnings.fastcluster.franshub.io
  admissionReviewVersions: [v1]
  clientConfig:
    url: https://%s/warnings
    caBundle: %s
  failurePolicy: Ignore
  sideEffects: None
  timeoutSeconds: 3
  matchConditions:
  - name: not-a-controller
    expression: "request.userInfo.username != '%s' && !request.userInfo.username.startsWith('system:serviceaccount:kube-system:')"
  rules:
  - apiGroups: [""]
    apiVersions: [v1]
    operations: [CREATE, UPDATE]
    resources: [pods, replicationcontrollers, podtemplates, persistentvolumeclaims, services]
  - apiGroups: [apps]
    apiVersions: [v1]
    operations: [CREATE, UPDATE]
    resources: [deployments, replicasets, statefulsets, daemonsets]
  - apiGroups: [batch]
    apiVersions: [v1]
    operations: [CREATE, UPDATE]
    resources: [jobs, cronjobs]
  - apiGroups: [networking.k8s.io]
    apiVersions: [v1]
    operations: [CREATE, UPDATE]
    resources: [networkpolicies, ingresses]
  - apiGroups: [gateway.networking.k8s.io]
    apiVersions: [v1]
    operations: [CREATE, UPDATE]
    resources: [httproutes]
`, in.host, base64.StdEncoding.EncodeToString(in.servingCA), SyncerUser)
}

// auditPolicy records who did what, never the content of an object. Left out is what the components do all the time without
// anybody asking. Their names come from certificates of the operator, so no user of the cluster can have one of them, and
// an impersonated name does not count here.
func auditPolicy(staticInput) []byte {
	return fmt.Appendf(nil, `apiVersion: audit.k8s.io/v1
kind: Policy
omitStages: [RequestReceived]
rules:
- level: None
  nonResourceURLs: ["/healthz*", "/livez*", "/readyz*", "/version*", "/api*", "/openapi*"]
- level: None
  users: ["system:apiserver"]
- level: None
  users: [%[1]q, %[2]q, %[3]q, %[4]q]
  verbs: [get, list, watch]
- level: None
  users: [%[1]q]
  verbs: [create]
  resources:
  - group: ""
    resources: [serviceaccounts/token]
- level: None
  users: [%[2]q]
  verbs: [update]
  namespaces: [kube-system]
  resources:
  - group: ""
    resources: [configmaps]
    resourceNames: [%[5]q]
- level: None
  verbs: [get, update, patch]
  namespaces: [kube-system, kube-node-lease]
  resources:
  - group: coordination.k8s.io
    resources: [leases]
- level: Metadata
`, controllerManagerUser, SyncerUser, DNSUser, operatorUser, names.StoreConfigMap)
}

// builtinPolicies guard the API groups of Kubernetes, the resources of running Pods, our finalizer and HTTPRoute.
func builtinPolicies(in staticInput) []byte {
	groups := BuiltinGroups
	if in.routes {
		groups = append(slices.Clone(groups), "gateway.networking.k8s.io")
	}
	quoted := make([]string, len(groups))
	for i, group := range groups {
		quoted[i] = "'" + group + "'"
	}
	out := fmt.Appendf(nil, `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: builtin-apis.static.k8s.io
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: [apiregistration.k8s.io]
      apiVersions: ["*"]
      operations: [CREATE, UPDATE]
      resources: [apiservices]
  validations:
  - expression: "!has(object.spec.service) || !((has(object.spec.group) ? object.spec.group : '') in [%s])"
    message: built-in API groups cannot be served by another server
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: builtin-apis.static.k8s.io
spec:
  policyName: builtin-apis.static.k8s.io
  validationActions: [Deny]
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: no-resize.static.k8s.io
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: [v1]
      operations: [UPDATE]
      resources: [pods/resize]
  validations:
  - expression: "false"
    reason: Forbidden
    message: resources of a running Pod cannot change; create the Pod again
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: no-resize.static.k8s.io
spec:
  policyName: no-resize.static.k8s.io
  validationActions: [Deny]
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: finalizer.static.k8s.io
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: [v1]
      operations: [UPDATE]
      resources: [pods, pods/status, services, services/status, persistentvolumeclaims, persistentvolumeclaims/status]
  matchConditions:
  - name: not-the-syncer
    expression: "request.userInfo.username != '%s'"
  - name: being-deleted
    expression: "has(oldObject.metadata.deletionTimestamp)"
  validations:
  - expression: "!('%[3]s' in oldObject.metadata.?finalizers.orValue([])) || '%[3]s' in object.metadata.?finalizers.orValue([])"
    message: the object is removed when its counterpart on the host is gone
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: finalizer.static.k8s.io
spec:
  policyName: finalizer.static.k8s.io
  validationActions: [Deny]
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: store.static.k8s.io
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: [v1]
      operations: [CREATE, UPDATE, DELETE]
      resources: [configmaps]
  matchConditions:
  - name: not-the-syncer
    expression: "request.userInfo.username != '%[2]s'"
  - name: the-record
    expression: "request.namespace == 'kube-system' && (request.operation == 'DELETE' ? oldObject : object).metadata.?name.orValue('') == '%[4]s'"
  validations:
  - expression: "false"
    reason: Forbidden
    message: only the syncer writes the record of the database
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: store.static.k8s.io
spec:
  policyName: store.static.k8s.io
  validationActions: [Deny]
`, strings.Join(quoted, ", "), SyncerUser, names.HostFinalizer, names.StoreConfigMap)
	if in.routes {
		out = append(out, routePolicy...)
	}
	return out
}
