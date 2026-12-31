// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package controlplane builds the host objects of a virtual cluster.
package controlplane

import (
	"maps"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	// ClusterDomain is the DNS domain of every virtual cluster.
	ClusterDomain = "cluster.local"
	apiPort       = 6443
	managerPort   = 10257
	nonRoot       = 65532
	// minReadySeconds is how long a Pod of the control plane must be ready before it counts as updated. A Pod that crashes
	// soon after its start never does.
	minReadySeconds = 30
)

// Images are the container images of the control plane.
type Images struct {
	APIServer         string
	ControllerManager string
	Kine              string
	Syncer            string
	DNS               string
	SyncerPullPolicy  corev1.PullPolicy
}

// disabledControllers do work that belongs to the host. See docs/design.md, section 10.
var disabledControllers = []string{
	"node-ipam-controller",
	"node-lifecycle-controller",
	"taint-eviction-controller",
	"device-taint-eviction-controller",
	"ttl-controller",
	"pod-garbage-collector-controller",
	"persistentvolume-binder-controller",
	"persistentvolume-attach-detach-controller",
	"persistentvolume-expander-controller",
	"selinux-warning-controller",
	"certificatesigningrequest-signing-controller",
	"certificatesigningrequest-approving-controller",
	"certificatesigningrequest-cleaner-controller",
	"podcertificaterequest-cleaner-controller",
	"kube-apiserver-serving-clustertrustbundle-publisher-controller",
	"resourceclaim-controller",
	"resourcepoolstatusrequest-controller",
}

// Labels returns the ownership labels, plus the component label when it is set.
func Labels(vc *v1beta1.VirtualCluster, component string) map[string]string {
	labels := map[string]string{
		names.LabelCluster:    vc.Name,
		names.LabelClusterUID: string(vc.UID),
	}
	if component != "" {
		labels[names.LabelComponent] = component
	}
	return labels
}

func meta(vc *v1beta1.VirtualCluster, namespace, name, component string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: Labels(vc, component)}
}

// Namespaces returns the system and the workload namespace. The host admission policies read the annotations.
func Namespaces(vc *v1beta1.VirtualCluster, s Settings, egress []translate.Allowance) []*corev1.Namespace {
	build := func(name string, level v1beta1.PodSecurityLevel) *corev1.Namespace {
		labels := Labels(vc, "")
		for _, mode := range []string{"enforce", "warn", "audit"} {
			labels["pod-security.kubernetes.io/"+mode] = string(level)
		}
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	workload := build(names.WorkloadNamespace(vc.Name), vc.Spec.Isolation.PodSecurity)
	workload.Labels[names.LabelWorkload] = "true"
	workload.Annotations = map[string]string{}
	maps.Copy(workload.Annotations, egressAnnotations(egress))
	maps.Copy(workload.Annotations, routingAnnotations(vc, s))
	system := build(names.SystemNamespace(vc.Name), "restricted")
	system.Labels[names.LabelSystem] = "true"
	return []*corev1.Namespace{system, workload}
}

// Secret returns a labelled Secret in the system namespace.
func Secret(vc *v1beta1.VirtualCluster, name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), name, ""),
		Type:       corev1.SecretTypeOpaque,
		Data:       data,
	}
}

// SecretNames returns the names of the API server and controller manager Secrets.
func SecretNames() (apiServer, controllerManager string) {
	return secretAPIServer, secretControllerManager
}

// WorkloadServiceAccount is the identity of developer Pods on the host. It has no permissions and no token.
func WorkloadServiceAccount(vc *v1beta1.VirtualCluster) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta:                   meta(vc, names.WorkloadNamespace(vc.Name), names.WorkloadServiceAccount, ""),
		AutomountServiceAccountToken: new(false),
	}
}

// StateVolume is the volume of the virtual cluster database.
func StateVolume(vc *v1beta1.VirtualCluster) *corev1.PersistentVolumeClaim {
	size := resource.MustParse("5Gi")
	var class *string
	if storage := vc.Spec.ControlPlane.Storage; storage != nil {
		class = storage.ClassName
		if !storage.Size.IsZero() {
			size = storage.Size
		}
	}
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.StatePVC, names.ComponentAPIServer),
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: class,
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
		},
	}
}

// APIService exposes the virtual API server inside the host cluster.
func APIService(vc *v1beta1.VirtualCluster) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.APIService, names.ComponentAPIServer),
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: Labels(vc, names.ComponentAPIServer),
			Ports: []corev1.ServicePort{{
				Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, TargetPort: intstr.FromInt32(apiPort),
			}},
		},
	}
}

// APIServer runs kube-apiserver with kine and SQLite.
func APIServer(vc *v1beta1.VirtualCluster, images Images, serviceCIDRs []string, pkiHash string) *appsv1.StatefulSet {
	const pkiDir = "/etc/fastcluster/pki"
	labels := Labels(vc, names.ComponentAPIServer)
	socket := corev1.VolumeMount{Name: "kine", MountPath: "/run/kine"}
	// Probe thresholds are written out because apply compares them with the defaulted live object.
	probe := func(path string, period, failures int32) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: path, Port: intstr.FromInt32(apiPort), Scheme: corev1.URISchemeHTTPS,
			}},
			TimeoutSeconds: 10, PeriodSeconds: period, FailureThreshold: failures, SuccessThreshold: 1,
		}
	}
	apiServer := corev1.Container{
		Name:  "kube-apiserver",
		Image: images.APIServer,
		Command: []string{
			"kube-apiserver",
			"--etcd-servers=unix:///run/kine/kine.sock",
			"--secure-port=6443",
			"--authorization-mode=RBAC",
			"--authentication-config=" + pkiDir + "/authentication.yaml",
			"--client-ca-file=" + pkiDir + "/client-ca.crt",
			"--tls-cert-file=" + pkiDir + "/tls.crt",
			"--tls-private-key-file=" + pkiDir + "/tls.key",
			"--requestheader-client-ca-file=" + pkiDir + "/front-proxy-ca.crt",
			"--requestheader-allowed-names=front-proxy-client",
			"--requestheader-username-headers=X-Remote-User",
			"--requestheader-group-headers=X-Remote-Group",
			"--requestheader-extra-headers-prefix=X-Remote-Extra-",
			"--proxy-client-cert-file=" + pkiDir + "/front-proxy-client.crt",
			"--proxy-client-key-file=" + pkiDir + "/front-proxy-client.key",
			"--service-account-issuer=https://kubernetes.default.svc." + ClusterDomain,
			// The default is the address of the Pod, which is not in the certificate.
			"--service-account-jwks-uri=https://kubernetes.default.svc." + ClusterDomain + "/openid/v1/jwks",
			"--service-account-key-file=" + pkiDir + "/sa.pub",
			"--service-account-signing-key-file=" + pkiDir + "/sa.key",
			"--service-cluster-ip-range=" + strings.Join(serviceCIDRs, ","),
			"--disable-admission-plugins=DefaultTolerationSeconds,TaintNodesByCondition",
			"--admission-control-config-file=" + staticDir + "/admission.yaml",
			"--audit-policy-file=" + staticDir + "/audit.yaml",
			"--audit-log-path=-",
			"--kubelet-client-certificate=" + pkiDir + "/streaming-client.crt",
			"--kubelet-client-key=" + pkiDir + "/streaming-client.key",
			"--kubelet-certificate-authority=" + pkiDir + "/serving-ca.crt",
			"--kubelet-preferred-address-types=InternalIP",
			"--profiling=false",
		},
		Ports:          []corev1.ContainerPort{{Name: "https", ContainerPort: apiPort, Protocol: corev1.ProtocolTCP}},
		Resources:      resources("100m", "384Mi", "2", "1536Mi"),
		StartupProbe:   probe("/livez", 3, 60),
		ReadinessProbe: probe("/readyz", 5, 3),
		LivenessProbe:  probe("/livez", 10, 6),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "pki", MountPath: pkiDir, ReadOnly: true},
			{Name: "static", MountPath: staticDir, ReadOnly: true},
			socket,
			{Name: "tmp", MountPath: "/tmp"},
		},
		SecurityContext: restrictedContext("NET_BIND_SERVICE"),
	}
	kine := corev1.Container{
		Name:          "kine",
		Image:         images.Kine,
		RestartPolicy: new(corev1.ContainerRestartPolicyAlways),
		Args: []string{
			// The kine defaults, except synchronous: NORMAL can roll back committed writes after a power failure.
			"--endpoint=sqlite:///var/lib/kine/state.db?_journal_mode=WAL&_synchronous=FULL&_busy_timeout=30000&_txlock=immediate&_stmt_cache_size=20&cache=shared",
			"--listen-address=unix:///run/kine/kine.sock",
			"--metrics-bind-address=0",
		},
		Resources: resources("50m", "64Mi", "1", "512Mi"),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "state", MountPath: "/var/lib/kine"},
			socket,
			{Name: "tmp", MountPath: "/tmp"},
		},
		SecurityContext: restrictedContext(),
	}
	return &appsv1.StatefulSet{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.ComponentAPIServer, names.ComponentAPIServer),
		Spec: appsv1.StatefulSetSpec{
			Replicas: new(int32(1)), MinReadySeconds: minReadySeconds,
			ServiceName: names.APIService,
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			// With the default the controller waits for a broken Pod forever, even after the template is corrected.
			PodManagementPolicy: appsv1.ParallelPodManagement,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{names.AnnotationPKIHash: pkiHash}},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken:  new(false),
					EnableServiceLinks:            new(false),
					TerminationGracePeriodSeconds: new(int64(30)),
					SecurityContext:               podContext(),
					// kine is a sidecar: it starts before and stops after the API server.
					InitContainers: []corev1.Container{kine},
					Containers:     []corev1.Container{apiServer},
					Volumes: []corev1.Volume{
						{Name: "state", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: names.StatePVC}}},
						secretVolume("pki", secretAPIServer),
						admissionVolume(),
						emptyDir("kine"),
						emptyDir("tmp"),
					},
				},
			},
		},
	}
}

// ControllerManager runs kube-controller-manager without the controllers whose work the host does.
func ControllerManager(vc *v1beta1.VirtualCluster, images Images, pkiHash string) *appsv1.Deployment {
	const pkiDir = "/etc/fastcluster/pki"
	labels := Labels(vc, names.ComponentControllerManager)
	controllers := "*"
	for _, name := range disabledControllers {
		controllers += ",-" + name
	}
	health := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path: "/healthz", Port: intstr.FromInt32(managerPort), Scheme: corev1.URISchemeHTTPS,
	}}
	return &appsv1.Deployment{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.ComponentControllerManager, names.ComponentControllerManager),
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)), MinReadySeconds: minReadySeconds,
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{names.AnnotationPKIHash: pkiHash}},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false),
					EnableServiceLinks:           new(false),
					SecurityContext:              podContext(),
					Containers: []corev1.Container{{
						Name:  "kube-controller-manager",
						Image: images.ControllerManager,
						Command: []string{
							"kube-controller-manager",
							"--kubeconfig=" + pkiDir + "/kubeconfig",
							"--authentication-kubeconfig=" + pkiDir + "/kubeconfig",
							"--authorization-kubeconfig=" + pkiDir + "/kubeconfig",
							"--controllers=" + controllers,
							"--use-service-account-credentials=true",
							"--service-account-private-key-file=" + pkiDir + "/sa.key",
							"--root-ca-file=" + pkiDir + "/serving-ca.crt",
							"--leader-elect=false",
							"--profiling=false",
						},
						Resources:      resources("50m", "96Mi", "1", "512Mi"),
						LivenessProbe:  &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, TimeoutSeconds: 10, FailureThreshold: 6, SuccessThreshold: 1, InitialDelaySeconds: 15},
						ReadinessProbe: &corev1.Probe{ProbeHandler: health, PeriodSeconds: 5, TimeoutSeconds: 5, FailureThreshold: 3, SuccessThreshold: 1},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "pki", MountPath: pkiDir, ReadOnly: true},
							{Name: "tmp", MountPath: "/tmp"},
						},
						SecurityContext: restrictedContext("NET_BIND_SERVICE"),
					}},
					Volumes: []corev1.Volume{secretVolume("pki", secretControllerManager), emptyDir("tmp")},
				},
			},
		},
	}
}

func resources(cpuRequest, memoryRequest, cpuLimit, memoryLimit string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpuRequest), corev1.ResourceMemory: resource.MustParse(memoryRequest)},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpuLimit), corev1.ResourceMemory: resource.MustParse(memoryLimit)},
	}
}

func podContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   new(true),
		RunAsUser:      new(int64(nonRoot)),
		RunAsGroup:     new(int64(nonRoot)),
		FSGroup:        new(int64(nonRoot)),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// restrictedContext drops everything. The upstream Kubernetes binaries carry a NET_BIND_SERVICE file
// capability and cannot be executed when it is missing from the bounding set, so they ask for it.
func restrictedContext(add ...corev1.Capability) *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: add},
	}
}

func secretVolume(name, secret string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, DefaultMode: new(int32(0o440))}}}
}

func emptyDir(name string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
}
