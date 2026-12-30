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

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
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

// SyncerService gives the syncer the address that the virtual API server uses for webhooks and as every node.
func SyncerService(vc *v1alpha1.VirtualCluster) *corev1.Service {
	port := func(name string, number int32) corev1.ServicePort {
		return corev1.ServicePort{Name: name, Protocol: corev1.ProtocolTCP, Port: number, TargetPort: intstr.FromInt32(number)}
	}
	return &corev1.Service{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.ComponentSyncer, names.ComponentSyncer),
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: Labels(vc, names.ComponentSyncer),
			Ports:    []corev1.ServicePort{port("webhook", WebhookPort), port("streaming", StreamingPort)},
		},
	}
}

// AdmissionFiles returns the admission configuration of the virtual API server. The objects in it are loaded from files,
// so a cluster-admin can neither see nor remove them. dir is where the files are mounted, host
// is the address and port of the webhook.
func AdmissionFiles(dir, host string, servingCA []byte, client pki.KeyPair) map[string][]byte {
	encode := base64.StdEncoding.EncodeToString
	quoted := make([]string, len(BuiltinGroups))
	for i, group := range BuiltinGroups {
		quoted[i] = "'" + group + "'"
	}
	return map[string][]byte{
		"admission.yaml": fmt.Appendf(nil, `apiVersion: apiserver.config.k8s.io/v1
kind: AdmissionConfiguration
plugins:
- name: MutatingAdmissionWebhook
  configuration:
    apiVersion: apiserver.config.k8s.io/v1
    kind: WebhookAdmissionConfiguration
    kubeConfigFile: %[1]s/webhook-client.yaml
    staticManifestsDir: %[1]s/webhooks
- name: ValidatingAdmissionPolicy
  configuration:
    apiVersion: apiserver.config.k8s.io/v1
    kind: ValidatingAdmissionPolicyConfiguration
    staticManifestsDir: %[1]s/policies
`, dir),
		"webhook-client.yaml": fmt.Appendf(nil, `apiVersion: v1
kind: Config
users:
- name: %q
  user:
    client-certificate-data: %s
    client-key-data: %s
`, host, encode(client.Cert), encode(client.Key)),
		"webhooks.yaml": fmt.Appendf(nil, `apiVersion: admissionregistration.k8s.io/v1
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
`, host, encode(servingCA)),
		"policies.yaml": fmt.Appendf(nil, `apiVersion: admissionregistration.k8s.io/v1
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
`, strings.Join(quoted, ", "), SyncerUser, names.HostFinalizer),
	}
}

// admissionVolume lays the files of the API server Secret out as the admission configuration names them.
func admissionVolume() corev1.Volume {
	paths := map[string]string{
		"admission.yaml": "admission.yaml", "webhook-client.yaml": "webhook-client.yaml",
		"webhooks.yaml": "webhooks/webhooks.yaml", "policies.yaml": "policies/policies.yaml",
	}
	volume := secretVolume("static", secretAPIServer)
	for key, path := range paths {
		volume.Secret.Items = append(volume.Secret.Items, corev1.KeyToPath{Key: key, Path: path})
	}
	slices.SortFunc(volume.Secret.Items, func(a, b corev1.KeyToPath) int { return strings.Compare(a.Key, b.Key) })
	return volume
}
