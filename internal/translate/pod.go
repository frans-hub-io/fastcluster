// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

// NodeLabels are the host node labels that virtual nodes show. Selectors on other keys are rejected, because they
// would answer questions about hidden labels.
var NodeLabels = []string{
	corev1.LabelHostname, corev1.LabelOSStable, corev1.LabelArchStable, corev1.LabelTopologyZone, corev1.LabelTopologyRegion,
}

// MaxGracePeriod is how many seconds a Pod can get to stop. A kubelet does not shorten the time of a container that it is
// stopping already, so the deletion of a cluster can wait that long.
const MaxGracePeriod = 60 * 60

const (
	maxNameservers  = 3
	maxSearches     = 32
	maxSearchLength = 2048
)

// capabilities and sysctls are what the baseline Pod Security Standard allows on every supported host version.
var (
	capabilities = []corev1.Capability{
		"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD", "NET_BIND_SERVICE", "SETFCAP", "SETGID",
		"SETPCAP", "SETUID", "SYS_CHROOT",
	}
	sysctls = []string{
		"kernel.shm_rmid_forced", "net.ipv4.ip_local_port_range", "net.ipv4.ip_unprivileged_port_start", "net.ipv4.tcp_syncookies",
		"net.ipv4.ping_group_range", "net.ipv4.ip_local_reserved_ports", "net.ipv4.tcp_keepalive_time", "net.ipv4.tcp_fin_timeout",
		"net.ipv4.tcp_keepalive_intvl", "net.ipv4.tcp_keepalive_probes", "net.ipv4.tcp_rmem", "net.ipv4.tcp_wmem",
	}
)

// Options describe the cluster a Pod belongs to.
type Options struct {
	// Namespace is the host namespace of all developer Pods.
	Namespace string
	// OwnerLabels mark host objects of this virtual cluster.
	OwnerLabels map[string]string
	// APIAddress is the ClusterIP of the virtual API server.
	APIAddress string
	// DNSAddress is the ClusterIP of the virtual DNS server.
	DNSAddress string
	// ClusterDomain is the DNS domain of the virtual cluster.
	ClusterDomain string
	// NodeSelector is set by the administrator and wins over the developer's.
	NodeSelector map[string]string
	// APIServer and DNS are the servers of the control plane, for network policies.
	APIServer, DNS SystemPod
	// Egress is what Pods may reach outside the cluster. A virtual policy can only narrow it.
	Egress []Allowance
	// Addresses are for the routes of applications.
	Addresses Addresses
	// ServiceLinks is the host ConfigMap with the service link variables of the Pod's namespace.
	ServiceLinks string
}

// Token is a ServiceAccount token that the Pod expects in its token Secret.
type Token struct {
	Key               string
	Audience          string
	ExpirationSeconds int64
}

// Pod is a translated Pod with everything it needs on the host.
type Pod struct {
	Host *corev1.Pod
	// Ephemeral containers can only be added after the host Pod exists.
	Ephemeral []corev1.EphemeralContainer
	// Ignored lists virtual fields that were accepted but have no effect. The developer must see them.
	Ignored []string
	// Secrets, ConfigMaps and Claims are names in the virtual namespace.
	Secrets, ConfigMaps, Claims []string
	Tokens                      []Token
}

// TokenSecretName is the host Secret with the ServiceAccount tokens of a Pod.
func TokenSecretName(hostPod string) string { return hostPod + "-token" }

// TranslatePod builds the host Pod. A non-empty error list means that the Pod must not run.
func TranslatePod(virtual *corev1.Pod, opts Options) (*Pod, field.ErrorList) {
	t := &translator{
		virtual: virtual, opts: opts,
		name:        HostName(virtual.Namespace, virtual.Name),
		annotations: Identity(virtual),
		secrets:     map[string]bool{}, configMaps: map[string]bool{}, claims: map[string]bool{},
	}
	host := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: opts.Namespace,
			Name:      t.name,
			Labels:    Labels(opts.OwnerLabels, virtual.Namespace, virtual.Labels),
		},
		Spec: t.podSpec(field.NewPath("spec"), virtual.Spec),
	}
	host.Annotations = t.annotations
	ephemeral := take(&host.Spec.EphemeralContainers)
	if len(t.errs) > 0 {
		return nil, t.errs
	}
	return &Pod{
		Host:       host,
		Ephemeral:  ephemeral,
		Ignored:    t.ignored,
		Secrets:    slices.Sorted(maps.Keys(t.secrets)),
		ConfigMaps: slices.Sorted(maps.Keys(t.configMaps)),
		Claims:     slices.Sorted(maps.Keys(t.claims)),
		Tokens:     t.tokens,
	}, nil
}

// TranslateRunning translates a Pod that is already on the host. An ephemeral container that is not allowed is left out and
// reported on its own, because it changes nothing for the containers that run.
func TranslateRunning(virtual *corev1.Pod, opts Options) (pod *Pod, refused []string, errs field.ErrorList) {
	base := *virtual
	base.Spec.EphemeralContainers = nil
	pod, errs = TranslatePod(&base, opts)
	if len(errs) > 0 || len(virtual.Spec.EphemeralContainers) == 0 {
		return pod, nil, errs
	}
	var allowed []corev1.EphemeralContainer
	for _, c := range virtual.Spec.EphemeralContainers {
		base.Spec.EphemeralContainers = []corev1.EphemeralContainer{c}
		if _, problems := TranslatePod(&base, opts); len(problems) > 0 {
			refused = append(refused, fmt.Sprintf("ephemeral container %q: %v", c.Name, problems.ToAggregate()))
		} else {
			allowed = append(allowed, c)
		}
	}
	base.Spec.EphemeralContainers = allowed
	pod, errs = TranslatePod(&base, opts)
	return pod, refused, errs
}

// Relabel returns the running host Pod with the labels of the virtual one. It needs no translation of the spec.
func Relabel(host, virtual *corev1.Pod, opts Options) *corev1.Pod {
	out := host.DeepCopy()
	wanted := Labels(opts.OwnerLabels, virtual.Namespace, virtual.Labels)
	maps.DeleteFunc(out.Labels, func(key, _ string) bool {
		_, keep := wanted[key]
		return !keep && strings.HasPrefix(key, labelPrefix)
	})
	maps.Copy(out.Labels, wanted)
	return out
}

// Follow returns the running host Pod with the changes of the spec that may reach it: the annotations behind downward API
// references, images and activeDeadlineSeconds. Nothing else is compared, so a new version of the translator never
// touches a running Pod. Relabel has the labels, and ephemeral containers have their own subresource.
func Follow(host, desired *corev1.Pod) *corev1.Pod {
	out := host.DeepCopy()
	for key, value := range desired.Annotations {
		if strings.HasPrefix(key, downwardPrefix) {
			out.Annotations[key] = value
		}
	}
	images := func(running, wanted []corev1.Container) {
		for i := range running {
			for _, c := range wanted {
				if c.Name == running[i].Name {
					running[i].Image = c.Image
				}
			}
		}
	}
	images(out.Spec.InitContainers, desired.Spec.InitContainers)
	images(out.Spec.Containers, desired.Spec.Containers)
	out.Spec.ActiveDeadlineSeconds = desired.Spec.ActiveDeadlineSeconds
	return out
}

type translator struct {
	virtual                     *corev1.Pod
	opts                        Options
	name                        string
	errs                        field.ErrorList
	ignored                     []string
	annotations                 map[string]string
	secrets, configMaps, claims map[string]bool
	tokens                      []Token
}

// take moves a value out of a struct. What nobody takes is rejected by leftovers.
func take[T any](src *T) T {
	v := *src
	*src = *new(T)
	return v
}

// deny refuses a field. The reason is a constant: warnings repeat it, and they must not contain text of the object.
func (t *translator) deny(path *field.Path, reason string) {
	t.errs = append(t.errs, field.Forbidden(path, reason))
}

func (t *translator) denyIf(bad bool, path *field.Path) {
	if bad {
		t.deny(path, "not allowed")
	}
}

// ignore accepts a field that the host Pod does not get. Use it only where losing the value takes nothing away from
// the safety of the Pod.
func (t *translator) ignore(path *field.Path) { t.ignored = append(t.ignored, path.String()) }

// leftovers rejects every field that is still set. New Kubernetes fields are rejected here by default.
func (t *translator) leftovers(path *field.Path, rest any) {
	v := reflect.ValueOf(rest)
	for i := range v.NumField() {
		f := v.Field(i)
		if f.IsZero() || ((f.Kind() == reflect.Slice || f.Kind() == reflect.Map) && f.Len() == 0) {
			continue
		}
		name, options, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		if name == "" || strings.Contains(options, "inline") {
			t.leftovers(path, f.Interface())
			continue
		}
		t.deny(path.Child(name), "not allowed")
	}
}

func (t *translator) podSpec(path *field.Path, in corev1.PodSpec) corev1.PodSpec {
	namespace := t.virtual.Namespace
	out := corev1.PodSpec{
		RestartPolicy:                 take(&in.RestartPolicy),
		TerminationGracePeriodSeconds: take(&in.TerminationGracePeriodSeconds),
		ActiveDeadlineSeconds:         take(&in.ActiveDeadlineSeconds),
		HostAliases:                   take(&in.HostAliases),
		ShareProcessNamespace:         take(&in.ShareProcessNamespace),
		ServiceAccountName:            names.WorkloadServiceAccount,
		AutomountServiceAccountToken:  new(false),
		EnableServiceLinks:            new(false),
	}
	take(&in.ServiceAccountName)
	take(&in.DeprecatedServiceAccount)
	take(&in.AutomountServiceAccountToken)
	// The syncer wrote nodeName when it bound the Pod. The caller refuses Pods created with one.
	take(&in.NodeName)

	t.grace(path, out.TerminationGracePeriodSeconds)
	t.priority(path, take(&in.PriorityClassName), take(&in.Priority), take(&in.PreemptionPolicy))
	if in.SchedulerName == corev1.DefaultSchedulerName {
		take(&in.SchedulerName)
	}
	t.tolerations(path.Child("tolerations"), take(&in.Tolerations))
	if users := take(&in.HostUsers); users != nil && !*users {
		out.HostUsers = new(false)
	}

	if os := take(&in.OS); os != nil {
		t.denyIf(os.Name != corev1.Linux, path.Child("os", "name"))
		out.OS = &corev1.PodOS{Name: corev1.Linux}
	}
	if fqdn := take(&in.SetHostnameAsFQDN); fqdn != nil {
		t.denyIf(*fqdn, path.Child("setHostnameAsFQDN"))
	}
	out.Hostname = take(&in.Hostname)
	if out.Hostname == "" {
		out.Hostname = defaultHostname(t.virtual.Name)
	}
	take(&in.Subdomain) // Served by the virtual DNS server.

	out.DNSPolicy, out.DNSConfig = t.dns(path, take(&in.DNSPolicy), take(&in.DNSConfig))
	out.SecurityContext = t.podSecurityContext(path.Child("securityContext"), take(&in.SecurityContext))
	if take(&in.Resources) != nil {
		t.deny(path.Child("resources"), "set resources on the containers")
	}
	out.NodeSelector = t.nodeSelector(path.Child("nodeSelector"), take(&in.NodeSelector))
	out.Affinity = t.affinity(path.Child("affinity"), take(&in.Affinity))
	for i, c := range take(&in.TopologySpreadConstraints) {
		p := path.Child("topologySpreadConstraints").Index(i)
		t.topologyKey(p, c.TopologyKey)
		out.TopologySpreadConstraints = append(out.TopologySpreadConstraints, corev1.TopologySpreadConstraint{
			MaxSkew: take(&c.MaxSkew), TopologyKey: take(&c.TopologyKey), WhenUnsatisfiable: take(&c.WhenUnsatisfiable),
			LabelSelector: selector(take(&c.LabelSelector), []string{namespace}),
			MinDomains:    take(&c.MinDomains), NodeAffinityPolicy: take(&c.NodeAffinityPolicy), NodeTaintsPolicy: take(&c.NodeTaintsPolicy),
		})
		take(&c.MatchLabelKeys) // The virtual API server has merged them into the selector.
		t.leftovers(p, c)
	}
	for _, ref := range take(&in.ImagePullSecrets) {
		if ref.Name != "" {
			out.ImagePullSecrets = append(out.ImagePullSecrets, corev1.LocalObjectReference{Name: t.secret(ref.Name)})
		}
	}
	for i, v := range take(&in.Volumes) {
		out.Volumes = append(out.Volumes, t.volume(path.Child("volumes").Index(i), v))
	}

	links := in.EnableServiceLinks == nil || *in.EnableServiceLinks
	take(&in.EnableServiceLinks)
	env := t.injectedEnv()
	for i, c := range take(&in.InitContainers) {
		p := path.Child("initContainers").Index(i)
		resources := t.resources(p.Child("resources"), take(&c.Resources))
		host := t.container(p, c, env, links)
		host.Resources = resources
		out.InitContainers = append(out.InitContainers, host)
	}
	for i, c := range take(&in.Containers) {
		p := path.Child("containers").Index(i)
		resources := t.resources(p.Child("resources"), take(&c.Resources))
		host := t.container(p, c, env, links)
		host.Resources = resources
		out.Containers = append(out.Containers, host)
	}
	for i, c := range take(&in.EphemeralContainers) {
		p := path.Child("ephemeralContainers").Index(i)
		out.EphemeralContainers = append(out.EphemeralContainers, corev1.EphemeralContainer{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon(t.container(p, corev1.Container(c.EphemeralContainerCommon), env, links)),
			TargetContainerName:      c.TargetContainerName,
		})
	}
	t.leftovers(path, in)
	return out
}

// defaultHostname cuts the Pod name as the kubelet does.
func defaultHostname(name string) string {
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-.")
	}
	return strings.ReplaceAll(name, ".", "-")
}

// priority never reaches the host, where it would let one cluster push out another. The virtual admission plugins write
// it into Pods whose authors did not ask for it, so it is not an error.
func (t *translator) priority(path *field.Path, class string, value *int32, preemption *corev1.PreemptionPolicy) {
	switch {
	case class != "":
		t.ignore(path.Child("priorityClassName"))
	case value != nil && *value != 0:
		t.ignore(path.Child("priority"))
	}
	if preemption != nil && *preemption != corev1.PreemptLowerPriority {
		t.ignore(path.Child("preemptionPolicy"))
	}
}

// tolerations never reach the host. Without them a Pod can run on fewer nodes, never on more. Those that the DaemonSet
// controller and admission add are not worth a warning.
func (t *translator) tolerations(path *field.Path, in []corev1.Toleration) {
	for i, toleration := range in {
		usual := false
		switch toleration.Key {
		case corev1.TaintNodeNotReady, corev1.TaintNodeUnreachable:
			usual = toleration.Effect == corev1.TaintEffectNoExecute
		case corev1.TaintNodeDiskPressure, corev1.TaintNodeMemoryPressure, corev1.TaintNodePIDPressure, corev1.TaintNodeUnschedulable:
			usual = toleration.Effect == corev1.TaintEffectNoSchedule
		}
		if !usual {
			t.ignore(path.Index(i))
		}
	}
}

// dns never uses the resolver of the node. The limits are those of the host API, and the kubelet cuts lists the same way.
func (t *translator) dns(path *field.Path, policy corev1.DNSPolicy, in *corev1.PodDNSConfig) (corev1.DNSPolicy, *corev1.PodDNSConfig) {
	out := &corev1.PodDNSConfig{}
	if in != nil {
		rest := *in
		out = &corev1.PodDNSConfig{Nameservers: take(&rest.Nameservers), Searches: take(&rest.Searches), Options: take(&rest.Options)}
		t.leftovers(path.Child("dnsConfig"), rest)
	}
	domain := t.opts.ClusterDomain
	switch policy {
	case corev1.DNSNone:
		return corev1.DNSNone, out
	case corev1.DNSDefault:
	case corev1.DNSClusterFirst, corev1.DNSClusterFirstWithHostNet, "":
		out.Searches = append([]string{t.virtual.Namespace + ".svc." + domain, "svc." + domain, domain}, out.Searches...)
		if !slices.ContainsFunc(out.Options, func(o corev1.PodDNSConfigOption) bool { return o.Name == "ndots" }) {
			out.Options = append([]corev1.PodDNSConfigOption{{Name: "ndots", Value: new("5")}}, out.Options...)
		}
	default:
		t.deny(path.Child("dnsPolicy"), "not allowed")
	}
	out.Nameservers = append([]string{t.opts.DNSAddress}, out.Nameservers...)
	out.Nameservers = out.Nameservers[:min(len(out.Nameservers), maxNameservers)]
	out.Searches = out.Searches[:min(len(out.Searches), maxSearches)]
	for len(strings.Join(out.Searches, " ")) > maxSearchLength {
		out.Searches = out.Searches[:len(out.Searches)-1]
	}
	return corev1.DNSNone, out
}

func (t *translator) nodeSelector(path *field.Path, in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		if !slices.Contains(NodeLabels, k) {
			t.deny(path.Key(k), "virtual nodes do not have this label")
		}
		out[k] = v
	}
	maps.Copy(out, t.opts.NodeSelector)
	if len(out) == 0 {
		return nil
	}
	return out
}

func (t *translator) topologyKey(path *field.Path, key string) {
	if !slices.Contains(NodeLabels, key) {
		t.deny(path.Child("topologyKey"), "virtual nodes do not have this label")
	}
}

func (t *translator) affinity(path *field.Path, in *corev1.Affinity) *corev1.Affinity {
	if in == nil {
		return nil
	}
	rest, out := *in, &corev1.Affinity{}
	if node := take(&rest.NodeAffinity); node != nil {
		p := path.Child("nodeAffinity")
		if required := node.RequiredDuringSchedulingIgnoredDuringExecution; required != nil {
			for i, term := range required.NodeSelectorTerms {
				t.nodeTerm(p.Child("requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms").Index(i), term)
			}
		}
		for i, term := range node.PreferredDuringSchedulingIgnoredDuringExecution {
			t.nodeTerm(p.Child("preferredDuringSchedulingIgnoredDuringExecution").Index(i).Child("preference"), term.Preference)
		}
		out.NodeAffinity = node.DeepCopy()
	}
	if pod := take(&rest.PodAffinity); pod != nil {
		p := path.Child("podAffinity")
		out.PodAffinity = &corev1.PodAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution:  t.podTerms(p, pod.RequiredDuringSchedulingIgnoredDuringExecution),
			PreferredDuringSchedulingIgnoredDuringExecution: t.weightedTerms(p, pod.PreferredDuringSchedulingIgnoredDuringExecution),
		}
	}
	if pod := take(&rest.PodAntiAffinity); pod != nil {
		p := path.Child("podAntiAffinity")
		out.PodAntiAffinity = &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution:  t.podTerms(p, pod.RequiredDuringSchedulingIgnoredDuringExecution),
			PreferredDuringSchedulingIgnoredDuringExecution: t.weightedTerms(p, pod.PreferredDuringSchedulingIgnoredDuringExecution),
		}
	}
	t.leftovers(path, rest)
	return out
}

func (t *translator) nodeTerm(path *field.Path, term corev1.NodeSelectorTerm) {
	for i, e := range term.MatchExpressions {
		if !slices.Contains(NodeLabels, e.Key) {
			t.deny(path.Child("matchExpressions").Index(i).Child("key"), "virtual nodes do not have this label")
		}
	}
	for i, e := range term.MatchFields {
		t.denyIf(e.Key != metav1.ObjectNameField, path.Child("matchFields").Index(i).Child("key"))
	}
}

func (t *translator) podTerms(path *field.Path, in []corev1.PodAffinityTerm) []corev1.PodAffinityTerm {
	var out []corev1.PodAffinityTerm
	for i, term := range in {
		out = append(out, t.podTerm(path.Child("requiredDuringSchedulingIgnoredDuringExecution").Index(i), term))
	}
	return out
}

func (t *translator) weightedTerms(path *field.Path, in []corev1.WeightedPodAffinityTerm) []corev1.WeightedPodAffinityTerm {
	var out []corev1.WeightedPodAffinityTerm
	for i, term := range in {
		p := path.Child("preferredDuringSchedulingIgnoredDuringExecution").Index(i).Child("podAffinityTerm")
		out = append(out, corev1.WeightedPodAffinityTerm{Weight: term.Weight, PodAffinityTerm: t.podTerm(p, term.PodAffinityTerm)})
	}
	return out
}

// podTerm keeps the match inside the host namespace and expresses virtual namespaces as labels.
func (t *translator) podTerm(path *field.Path, in corev1.PodAffinityTerm) corev1.PodAffinityTerm {
	t.topologyKey(path, in.TopologyKey)
	namespaces := take(&in.Namespaces)
	if ns := take(&in.NamespaceSelector); ns != nil {
		if len(ns.MatchLabels)+len(ns.MatchExpressions) > 0 {
			t.deny(path.Child("namespaceSelector"), "only the empty selector is supported")
		}
		namespaces = nil // Every namespace of the virtual cluster.
	} else if len(namespaces) == 0 {
		namespaces = []string{t.virtual.Namespace}
	}
	out := corev1.PodAffinityTerm{
		TopologyKey:   take(&in.TopologyKey),
		LabelSelector: selector(take(&in.LabelSelector), namespaces),
	}
	// The virtual API server has merged both into the selector.
	take(&in.MatchLabelKeys)
	take(&in.MismatchLabelKeys)
	t.leftovers(path, in)
	return out
}

func (t *translator) podSecurityContext(path *field.Path, in *corev1.PodSecurityContext) *corev1.PodSecurityContext {
	var rest corev1.PodSecurityContext
	if in != nil {
		rest = *in
	}
	out := &corev1.PodSecurityContext{
		RunAsUser: take(&rest.RunAsUser), RunAsGroup: take(&rest.RunAsGroup), RunAsNonRoot: take(&rest.RunAsNonRoot),
		SupplementalGroups: take(&rest.SupplementalGroups), SupplementalGroupsPolicy: take(&rest.SupplementalGroupsPolicy),
		FSGroup: take(&rest.FSGroup), FSGroupChangePolicy: take(&rest.FSGroupChangePolicy),
		SeccompProfile:  t.seccomp(path, take(&rest.SeccompProfile)),
		AppArmorProfile: t.appArmor(path, take(&rest.AppArmorProfile)),
	}
	if out.SeccompProfile == nil {
		out.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	}
	for i, s := range take(&rest.Sysctls) {
		t.denyIf(!slices.Contains(sysctls, s.Name), path.Child("sysctls").Index(i))
		out.Sysctls = append(out.Sysctls, corev1.Sysctl{Name: s.Name, Value: s.Value})
	}
	t.leftovers(path, rest)
	return out
}

func (t *translator) seccomp(path *field.Path, in *corev1.SeccompProfile) *corev1.SeccompProfile {
	if in == nil {
		return nil
	}
	t.denyIf(in.Type != corev1.SeccompProfileTypeRuntimeDefault, path.Child("seccompProfile", "type"))
	return &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
}

func (t *translator) appArmor(path *field.Path, in *corev1.AppArmorProfile) *corev1.AppArmorProfile {
	if in == nil {
		return nil
	}
	t.denyIf(in.Type != corev1.AppArmorProfileTypeRuntimeDefault, path.Child("appArmorProfile", "type"))
	return &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeRuntimeDefault}
}

func (t *translator) securityContext(path *field.Path, in *corev1.SecurityContext) *corev1.SecurityContext {
	if in == nil {
		return nil
	}
	rest := *in
	out := &corev1.SecurityContext{
		RunAsUser: take(&rest.RunAsUser), RunAsGroup: take(&rest.RunAsGroup), RunAsNonRoot: take(&rest.RunAsNonRoot),
		ReadOnlyRootFilesystem: take(&rest.ReadOnlyRootFilesystem), AllowPrivilegeEscalation: take(&rest.AllowPrivilegeEscalation),
		SeccompProfile:  t.seccomp(path, take(&rest.SeccompProfile)),
		AppArmorProfile: t.appArmor(path, take(&rest.AppArmorProfile)),
	}
	if c := take(&rest.Capabilities); c != nil {
		for i, add := range c.Add {
			t.denyIf(!slices.Contains(capabilities, add), path.Child("capabilities", "add").Index(i))
		}
		out.Capabilities = &corev1.Capabilities{Add: c.Add, Drop: c.Drop}
	}
	if p := take(&rest.Privileged); p != nil {
		t.denyIf(*p, path.Child("privileged"))
	}
	if m := take(&rest.ProcMount); m != nil {
		t.denyIf(*m != corev1.DefaultProcMount, path.Child("procMount"))
	}
	t.leftovers(path, rest)
	return out
}

// container translates everything except resources, which ephemeral containers cannot have.
func (t *translator) container(path *field.Path, in corev1.Container, env []corev1.EnvVar, links bool) corev1.Container {
	out := corev1.Container{
		Name: take(&in.Name), Image: take(&in.Image), Command: take(&in.Command), Args: take(&in.Args), WorkingDir: take(&in.WorkingDir),
		ImagePullPolicy: take(&in.ImagePullPolicy), Stdin: take(&in.Stdin), StdinOnce: take(&in.StdinOnce), TTY: take(&in.TTY),
		TerminationMessagePath: take(&in.TerminationMessagePath), TerminationMessagePolicy: take(&in.TerminationMessagePolicy),
		RestartPolicy: take(&in.RestartPolicy), RestartPolicyRules: take(&in.RestartPolicyRules),
		VolumeDevices:   take(&in.VolumeDevices),
		SecurityContext: t.securityContext(path.Child("securityContext"), take(&in.SecurityContext)),
		LivenessProbe:   t.probe(path.Child("livenessProbe"), take(&in.LivenessProbe)),
		ReadinessProbe:  t.probe(path.Child("readinessProbe"), take(&in.ReadinessProbe)),
		StartupProbe:    t.probe(path.Child("startupProbe"), take(&in.StartupProbe)),
		Lifecycle:       t.lifecycle(path.Child("lifecycle"), take(&in.Lifecycle)),
	}
	for i, port := range take(&in.Ports) {
		out.Ports = append(out.Ports, corev1.ContainerPort{
			Name: take(&port.Name), ContainerPort: take(&port.ContainerPort), Protocol: take(&port.Protocol),
		})
		t.leftovers(path.Child("ports").Index(i), port)
	}
	for i, m := range take(&in.VolumeMounts) {
		p := path.Child("volumeMounts").Index(i)
		mount := corev1.VolumeMount{
			Name: take(&m.Name), ReadOnly: take(&m.ReadOnly), RecursiveReadOnly: take(&m.RecursiveReadOnly), MountPath: take(&m.MountPath),
			SubPath: take(&m.SubPath), SubPathExpr: take(&m.SubPathExpr), MountPropagation: take(&m.MountPropagation),
		}
		if mount.MountPropagation != nil {
			t.denyIf(*mount.MountPropagation == corev1.MountPropagationBidirectional, p.Child("mountPropagation"))
		}
		t.leftovers(p, m)
		out.VolumeMounts = append(out.VolumeMounts, mount)
	}
	for i, r := range take(&in.ResizePolicy) {
		if r.RestartPolicy != corev1.NotRequired {
			t.ignore(path.Child("resizePolicy").Index(i)) // Resizing is refused by the virtual API server.
		}
	}
	// The developer's variables come last and win, as they do over the kubelet's.
	out.Env = slices.Clone(env)
	for i, v := range take(&in.Env) {
		out.Env = append(out.Env, t.env(path.Child("env").Index(i), v))
	}
	if links && t.opts.ServiceLinks != "" {
		// Later sources win, so a service link never replaces a variable of the developer.
		out.EnvFrom = append(out.EnvFrom, corev1.EnvFromSource{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: t.opts.ServiceLinks},
		}})
	}
	for i, source := range take(&in.EnvFrom) {
		out.EnvFrom = append(out.EnvFrom, t.envFrom(path.Child("envFrom").Index(i), source))
	}
	t.leftovers(path, in)
	return out
}

func (t *translator) env(path *field.Path, in corev1.EnvVar) corev1.EnvVar {
	out := corev1.EnvVar{Name: take(&in.Name), Value: take(&in.Value)}
	if from := take(&in.ValueFrom); from != nil {
		rest, p := *from, path.Child("valueFrom")
		out.ValueFrom = &corev1.EnvVarSource{ResourceFieldRef: take(&rest.ResourceFieldRef)}
		if ref := take(&rest.FieldRef); ref != nil {
			out.ValueFrom.FieldRef = t.fieldRef(p.Child("fieldRef"), ref)
		}
		if ref := take(&rest.ConfigMapKeyRef); ref != nil {
			out.ValueFrom.ConfigMapKeyRef = &corev1.ConfigMapKeySelector{LocalObjectReference: t.configMap(ref.Name), Key: ref.Key, Optional: ref.Optional}
		}
		if ref := take(&rest.SecretKeyRef); ref != nil {
			out.ValueFrom.SecretKeyRef = &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: t.secret(ref.Name)}, Key: ref.Key, Optional: ref.Optional}
		}
		if ref := take(&rest.FileKeyRef); ref != nil {
			file := *ref
			out.ValueFrom.FileKeyRef = &corev1.FileKeySelector{
				VolumeName: take(&file.VolumeName), Path: take(&file.Path), Key: take(&file.Key), Optional: take(&file.Optional),
			}
			t.leftovers(p.Child("fileKeyRef"), file)
		}
		t.leftovers(p, rest)
	}
	t.leftovers(path, in)
	return out
}

func (t *translator) envFrom(path *field.Path, in corev1.EnvFromSource) corev1.EnvFromSource {
	out := corev1.EnvFromSource{Prefix: take(&in.Prefix)}
	if ref := take(&in.ConfigMapRef); ref != nil {
		out.ConfigMapRef = &corev1.ConfigMapEnvSource{LocalObjectReference: t.configMap(ref.Name), Optional: ref.Optional}
	}
	if ref := take(&in.SecretRef); ref != nil {
		out.SecretRef = &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: t.secret(ref.Name)}, Optional: ref.Optional}
	}
	t.leftovers(path, in)
	return out
}

// injectedEnv points clients at the virtual API. The kubelet adds the host's values even without service links,
// but variables of the container take precedence.
func (t *translator) injectedEnv() []corev1.EnvVar {
	host := t.opts.APIAddress
	url := "tcp://" + host + ":443"
	if strings.Contains(host, ":") {
		url = "tcp://[" + host + "]:443"
	}
	return []corev1.EnvVar{
		{Name: "KUBERNETES_SERVICE_HOST", Value: host},
		{Name: "KUBERNETES_SERVICE_PORT", Value: "443"},
		{Name: "KUBERNETES_SERVICE_PORT_HTTPS", Value: "443"},
		{Name: "KUBERNETES_PORT", Value: url},
		{Name: "KUBERNETES_PORT_443_TCP", Value: url},
		{Name: "KUBERNETES_PORT_443_TCP_PROTO", Value: "tcp"},
		{Name: "KUBERNETES_PORT_443_TCP_PORT", Value: "443"},
		{Name: "KUBERNETES_PORT_443_TCP_ADDR", Value: host},
	}
}

func (t *translator) grace(path *field.Path, seconds *int64) {
	if seconds != nil && *seconds > MaxGracePeriod {
		t.deny(path.Child("terminationGracePeriodSeconds"), "must not exceed 1 hour")
	}
}

func (t *translator) probe(path *field.Path, in *corev1.Probe) *corev1.Probe {
	if in == nil {
		return nil
	}
	rest := *in
	out := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: take(&rest.Exec), GRPC: take(&rest.GRPC),
			HTTPGet: t.httpGet(path, take(&rest.HTTPGet)), TCPSocket: take(&rest.TCPSocket),
		},
		InitialDelaySeconds: take(&rest.InitialDelaySeconds), TimeoutSeconds: take(&rest.TimeoutSeconds), PeriodSeconds: take(&rest.PeriodSeconds),
		SuccessThreshold: take(&rest.SuccessThreshold), FailureThreshold: take(&rest.FailureThreshold),
		TerminationGracePeriodSeconds: take(&rest.TerminationGracePeriodSeconds),
	}
	t.grace(path, out.TerminationGracePeriodSeconds)
	if out.TCPSocket != nil {
		t.denyIf(out.TCPSocket.Host != "", path.Child("tcpSocket", "host"))
	}
	t.leftovers(path, rest)
	return out
}

// httpGet refuses a host, because the kubelet would connect to it from the node.
func (t *translator) httpGet(path *field.Path, in *corev1.HTTPGetAction) *corev1.HTTPGetAction {
	if in != nil {
		t.denyIf(in.Host != "", path.Child("httpGet", "host"))
	}
	return in
}

func (t *translator) lifecycle(path *field.Path, in *corev1.Lifecycle) *corev1.Lifecycle {
	if in == nil {
		return nil
	}
	rest := *in
	hook := func(name string, h *corev1.LifecycleHandler) *corev1.LifecycleHandler {
		if h == nil {
			return nil
		}
		p, rest := path.Child(name), *h
		out := &corev1.LifecycleHandler{Exec: take(&rest.Exec), Sleep: take(&rest.Sleep), HTTPGet: t.httpGet(p, take(&rest.HTTPGet))}
		t.leftovers(p, rest)
		return out
	}
	out := &corev1.Lifecycle{
		PostStart:  hook("postStart", take(&rest.PostStart)),
		PreStop:    hook("preStop", take(&rest.PreStop)),
		StopSignal: take(&rest.StopSignal),
	}
	t.leftovers(path, rest)
	return out
}

func (t *translator) secret(name string) string {
	t.secrets[name] = true
	return HostName(t.virtual.Namespace, name)
}

func (t *translator) configMap(name string) corev1.LocalObjectReference {
	t.configMaps[name] = true
	return corev1.LocalObjectReference{Name: HostName(t.virtual.Namespace, name)}
}

func (t *translator) claim(name string) string {
	t.claims[name] = true
	return HostName(t.virtual.Namespace, name)
}

func (t *translator) volume(path *field.Path, in corev1.Volume) corev1.Volume {
	out := corev1.Volume{Name: take(&in.Name)}
	switch {
	case in.ConfigMap != nil:
		v := *take(&in.ConfigMap)
		out.ConfigMap = &corev1.ConfigMapVolumeSource{LocalObjectReference: t.configMap(take(&v.Name)), Items: take(&v.Items), DefaultMode: take(&v.DefaultMode), Optional: take(&v.Optional)}
		t.leftovers(path.Child("configMap"), v)
	case in.Secret != nil:
		v := *take(&in.Secret)
		out.Secret = &corev1.SecretVolumeSource{SecretName: t.secret(take(&v.SecretName)), Items: take(&v.Items), DefaultMode: take(&v.DefaultMode), Optional: take(&v.Optional)}
		t.leftovers(path.Child("secret"), v)
	case in.EmptyDir != nil:
		v := *take(&in.EmptyDir)
		p := path.Child("emptyDir")
		out.EmptyDir = &corev1.EmptyDirVolumeSource{Medium: take(&v.Medium), SizeLimit: take(&v.SizeLimit)}
		t.denyIf(out.EmptyDir.Medium != corev1.StorageMediumDefault && out.EmptyDir.Medium != corev1.StorageMediumMemory, p.Child("medium"))
		t.leftovers(p, v)
	case in.Image != nil:
		v := *take(&in.Image)
		out.Image = &corev1.ImageVolumeSource{Reference: take(&v.Reference), PullPolicy: take(&v.PullPolicy)}
		t.leftovers(path.Child("image"), v)
	case in.DownwardAPI != nil:
		v := *take(&in.DownwardAPI)
		out.DownwardAPI = &corev1.DownwardAPIVolumeSource{Items: t.downwardItems(path.Child("downwardAPI", "items"), take(&v.Items)), DefaultMode: take(&v.DefaultMode)}
		t.leftovers(path.Child("downwardAPI"), v)
	case in.PersistentVolumeClaim != nil:
		v := *take(&in.PersistentVolumeClaim)
		out.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{ClaimName: t.claim(take(&v.ClaimName)), ReadOnly: take(&v.ReadOnly)}
		t.leftovers(path.Child("persistentVolumeClaim"), v)
	case in.Ephemeral != nil:
		take(&in.Ephemeral)
		// The virtual ephemeral volume controller creates this claim.
		out.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{ClaimName: t.claim(t.virtual.Name + "-" + out.Name)}
	case in.Projected != nil:
		v := *take(&in.Projected)
		out.Projected = &corev1.ProjectedVolumeSource{DefaultMode: take(&v.DefaultMode)}
		for i, source := range take(&v.Sources) {
			out.Projected.Sources = append(out.Projected.Sources, t.projection(path.Child("projected", "sources").Index(i), out.Name, i, source))
		}
		t.leftovers(path.Child("projected"), v)
	}
	t.leftovers(path, in)
	return out
}

func (t *translator) projection(path *field.Path, volume string, index int, in corev1.VolumeProjection) corev1.VolumeProjection {
	var out corev1.VolumeProjection
	if s := take(&in.Secret); s != nil {
		out.Secret = &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: t.secret(s.Name)}, Items: s.Items, Optional: s.Optional}
	}
	if c := take(&in.ConfigMap); c != nil {
		out.ConfigMap = &corev1.ConfigMapProjection{LocalObjectReference: t.configMap(c.Name), Items: c.Items, Optional: c.Optional}
	}
	if d := take(&in.DownwardAPI); d != nil {
		out.DownwardAPI = &corev1.DownwardAPIProjection{Items: t.downwardItems(path.Child("downwardAPI", "items"), d.Items)}
	}
	if s := take(&in.ServiceAccountToken); s != nil {
		rest := *s
		token := Token{Key: volume + "." + strconv.Itoa(index), Audience: take(&rest.Audience), ExpirationSeconds: 3600}
		if seconds := take(&rest.ExpirationSeconds); seconds != nil {
			token.ExpirationSeconds = *seconds
		}
		t.tokens = append(t.tokens, token)
		out.Secret = &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: TokenSecretName(t.name)},
			Items:                []corev1.KeyToPath{{Key: token.Key, Path: take(&rest.Path), Mode: t.tokenMode()}},
		}
		t.leftovers(path.Child("serviceAccountToken"), rest)
	}
	t.leftovers(path, in)
	return out
}

// tokenMode lets a container that is not root read its token, whatever the default mode of the volume.
func (t *translator) tokenMode() *int32 {
	if sc := t.virtual.Spec.SecurityContext; sc != nil && sc.FSGroup != nil {
		return new(int32(0o440))
	}
	return new(int32(0o444))
}

func (t *translator) downwardItems(path *field.Path, in []corev1.DownwardAPIVolumeFile) []corev1.DownwardAPIVolumeFile {
	var out []corev1.DownwardAPIVolumeFile
	for i, item := range in {
		file := corev1.DownwardAPIVolumeFile{Path: take(&item.Path), Mode: take(&item.Mode), ResourceFieldRef: take(&item.ResourceFieldRef)}
		if ref := take(&item.FieldRef); ref != nil {
			file.FieldRef = t.fieldRef(path.Index(i).Child("fieldRef"), ref)
		}
		t.leftovers(path.Index(i), item)
		out = append(out, file)
	}
	return out
}

// fieldRef stores virtual metadata in a host annotation and points the reference at it. Values never become part of
// the host Pod spec, so the developer's text is not subject to $(VAR) expansion.
func (t *translator) fieldRef(path *field.Path, in *corev1.ObjectFieldSelector) *corev1.ObjectFieldSelector {
	meta, p := t.virtual.ObjectMeta, in.FieldPath
	var value string
	switch {
	case p == "status.podIP", p == "status.podIPs", p == "status.hostIP", p == "status.hostIPs", p == "spec.nodeName":
		return &corev1.ObjectFieldSelector{FieldPath: p}
	case p == "metadata.name":
		value = meta.Name
	case p == "metadata.namespace":
		value = meta.Namespace
	case p == "metadata.uid":
		value = string(meta.UID)
	case p == "spec.serviceAccountName":
		value = t.virtual.Spec.ServiceAccountName
	case p == "metadata.labels":
		value = formatMap(meta.Labels)
	case p == "metadata.annotations":
		value = formatMap(meta.Annotations)
	case strings.HasPrefix(p, "metadata.labels['") && strings.HasSuffix(p, "']"):
		value = meta.Labels[p[len("metadata.labels['"):len(p)-2]]
	case strings.HasPrefix(p, "metadata.annotations['") && strings.HasSuffix(p, "']"):
		value = meta.Annotations[p[len("metadata.annotations['"):len(p)-2]]
	default:
		t.deny(path.Child("fieldPath"), "not allowed")
		return nil
	}
	key := downwardPrefix + hash(p)
	t.annotations[key] = value
	return &corev1.ObjectFieldSelector{FieldPath: fmt.Sprintf("metadata.annotations['%s']", key)}
}

// formatMap writes labels or annotations the way the kubelet does in a downward API file.
func formatMap(m map[string]string) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(&b, "%s=%s\n", k, strconv.Quote(m[k]))
	}
	return strings.TrimSuffix(b.String(), "\n")
}
