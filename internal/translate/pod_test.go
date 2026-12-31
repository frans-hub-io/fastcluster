// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"flag"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

func options() Options {
	return Options{
		Namespace: "vc-a", OwnerLabels: map[string]string{"owner": "a"}, APIAddress: "198.51.100.1", DNSAddress: "198.51.100.2",
		ClusterDomain: "cluster.local",
	}
}

func pod(change func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web-0", UID: "u1", Labels: map[string]string{"app": "web"}, Annotations: map[string]string{"note": "$(HOME)"}},
		Spec: corev1.PodSpec{
			ServiceAccountName: "builder", SchedulerName: "default-scheduler", EnableServiceLinks: new(false), DNSPolicy: corev1.DNSClusterFirst,
			Priority: new(int32(0)), PreemptionPolicy: new(corev1.PreemptLowerPriority), SecurityContext: &corev1.PodSecurityContext{},
			Containers: []corev1.Container{{Name: "main", Image: "example.com/web"}},
		},
	}
	if change != nil {
		change(p)
	}
	return p
}

func mustTranslate(t *testing.T, p *corev1.Pod) *Pod {
	t.Helper()
	out, errs := TranslatePod(p, options())
	if len(errs) > 0 {
		t.Fatal(errs.ToAggregate())
	}
	return out
}

var update = flag.Bool("update", false, "rewrite testdata/podspec.golden")

// silent are the fields that have no effect on the host Pod by design. Everything else must be translated or rejected.
var silent = regexp.MustCompile(`^spec\.(` + strings.Join([]string{
	`serviceAccountName`, `serviceAccount`, `automountServiceAccountToken`, `nodeName`, `subdomain`,
	`hostUsers`, // The test sets true, the default. TestUserNamespaces covers false.
	`topologySpreadConstraints\[\]\.matchLabelKeys\[\]`,
	`affinity\.pod(Anti)?Affinity\..*\.(mis)?matchLabelKeys\[\]`,
	`(c|initC|ephemeralC)ontainers\[\]\.resizePolicy\[\]\.resourceName`,
	`volumes\[\]\.ephemeral\.volumeClaimTemplate\..*`,
}, "|") + `)$`)

// mapKey is a key at the end of a path. No list index stands there without a field after it, except in lists of values.
var mapKey = regexp.MustCompile(`\[[^\]]*[^0-9\]][^\]]*\]$`)

// TestEveryFieldHasADecision sets every field reachable from PodSpec, one at a time, and compares what happens with
// testdata/podspec.golden. A new Kubernetes version that adds a field changes the file, so somebody has to look at it.
// Run with -update after a review.
func TestEveryFieldHasADecision(t *testing.T) {
	opts := options()
	opts.ServiceLinks = "links"
	var lines []string
	walk(reflect.TypeFor[corev1.PodSpec](), "spec", nil, func(path string, steps []step) {
		p, parent := pod(nil), pod(nil)
		if !set(reflect.ValueOf(&p.Spec).Elem(), steps) {
			t.Errorf("%s: cannot set", path)
			return
		}
		set(reflect.ValueOf(&parent.Spec).Elem(), steps[:len(steps)-1])

		outcome := "translated"
		got, errs := TranslatePod(p, opts)
		base, baseErrs := TranslatePod(parent, opts)
		for _, e := range errs {
			if named := FieldPath(p, e.Field); mapKey.ReplaceAllString(e.Field, "[*]") != named {
				t.Errorf("%s is refused as %s, and a warning would say %s", path, e.Field, named)
			}
		}
		switch {
		case len(errs) > len(baseErrs) || (len(errs) > 0 && len(baseErrs) == 0):
			outcome = "rejected"
		case len(baseErrs) > 0:
			outcome = "parent rejected"
		case len(got.Ignored) > len(base.Ignored):
			outcome = "ignored"
		case silent.MatchString(path):
			outcome = "no effect"
		case equality.Semantic.DeepEqual(got, base):
			reported := slices.ContainsFunc(got.Ignored, func(ignored string) bool {
				return strings.HasPrefix(path, strings.ReplaceAll(ignored, "[0]", "[]"))
			})
			if !reported {
				t.Errorf("%s is ignored without an error", path)
			}
			outcome = "ignored"
		}
		if outcome != "parent rejected" {
			lines = append(lines, outcome+" "+path)
		}
	})
	slices.Sort(lines)
	got := strings.Join(lines, "\n") + "\n"
	const file = "testdata/podspec.golden"
	if *update {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Error("the handling of PodSpec fields changed; review and run: go test ./internal/translate -update")
	}
}

type step struct {
	field int
	elem  bool
}

func walk(typ reflect.Type, path string, steps []step, visit func(string, []step)) {
	if len(steps) > 24 {
		return
	}
	for i := range typ.NumField() {
		f := typ.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || name == "managedFields" {
			continue
		}
		p := path
		if name != "" && !strings.Contains(opts, "inline") {
			p += "." + name
		}
		s := append(slices.Clone(steps), step{field: i})
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Slice && ft.Elem().Kind() != reflect.Uint8 {
			p += "[]"
			s[len(s)-1].elem = true
			ft = ft.Elem()
		}
		if p != path && (ft.Kind() != reflect.Struct || ft.NumField() == 0 || isValue(ft)) {
			visit(p, s)
		}
		if ft.Kind() == reflect.Struct && !isValue(ft) {
			walk(ft, p, s, visit)
		}
	}
}

func isValue(t reflect.Type) bool {
	return t == reflect.TypeFor[resource.Quantity]() || t == reflect.TypeFor[metav1.Time]() || t == reflect.TypeFor[intstr.IntOrString]()
}

// set allocates everything on the way and gives the last value something that is not zero.
func set(v reflect.Value, steps []step) bool {
	for _, s := range steps {
		v = v.Field(s.field)
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		if s.elem {
			if v.Len() == 0 {
				v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			}
			v = v.Index(0)
		}
	}
	return len(steps) == 0 || fill(v)
}

func fill(v reflect.Value) bool {
	switch x := v.Addr().Interface().(type) {
	case *resource.Quantity:
		*x = resource.MustParse("7")
		return true
	case *metav1.Time:
		*x = metav1.Unix(7, 0)
		return true
	case *intstr.IntOrString:
		*x = intstr.FromInt32(7)
		return true
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("x7")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		value := reflect.New(v.Type().Elem()).Elem()
		if !fill(value) {
			return false
		}
		m.SetMapIndex(reflect.ValueOf("x7").Convert(v.Type().Key()), value)
		v.Set(m)
	case reflect.Struct:
		// Reaching an empty struct is a change by itself; its fields are visited separately.
	default:
		return false
	}
	return true
}

func TestForbidden(t *testing.T) {
	spec := map[string]func(*corev1.PodSpec){
		"spec.hostNetwork":                   func(s *corev1.PodSpec) { s.HostNetwork = true },
		"spec.hostPID":                       func(s *corev1.PodSpec) { s.HostPID = true },
		"spec.hostIPC":                       func(s *corev1.PodSpec) { s.HostIPC = true },
		"spec.runtimeClassName":              func(s *corev1.PodSpec) { s.RuntimeClassName = new("x") },
		"spec.resources":                     func(s *corev1.PodSpec) { s.Resources = &corev1.ResourceRequirements{} },
		"spec.terminationGracePeriodSeconds": func(s *corev1.PodSpec) { s.TerminationGracePeriodSeconds = new(int64(MaxGracePeriod + 1)) },
		"spec.schedulerName":                 func(s *corev1.PodSpec) { s.SchedulerName = "x" },
		"spec.nodeSelector[role]":            func(s *corev1.PodSpec) { s.NodeSelector = map[string]string{"role": "x"} },
		"spec.volumes[0].hostPath": func(s *corev1.PodSpec) {
			s.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}}
		},
		"spec.volumes[0].nfs": func(s *corev1.PodSpec) {
			s.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{NFS: &corev1.NFSVolumeSource{Server: "x", Path: "/"}}}}
		},
		"spec.volumes[0].csi": func(s *corev1.PodSpec) {
			s.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: "x"}}}}
		},
	}
	for want, change := range spec {
		_, errs := TranslatePod(pod(func(p *corev1.Pod) { change(&p.Spec) }), options())
		if len(errs) != 1 || errs[0].Field != want {
			t.Errorf("%s: got %v", want, errs)
		}
	}

	container := map[string]func(*corev1.Container){
		"securityContext.privileged": func(c *corev1.Container) { c.SecurityContext = &corev1.SecurityContext{Privileged: new(true)} },
		"securityContext.capabilities.add[0]": func(c *corev1.Container) {
			c.SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN"}}}
		},
		"securityContext.procMount": func(c *corev1.Container) {
			c.SecurityContext = &corev1.SecurityContext{ProcMount: new(corev1.UnmaskedProcMount)}
		},
		"securityContext.seccompProfile.type": func(c *corev1.Container) {
			c.SecurityContext = &corev1.SecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined}}
		},
		"ports[0].hostPort": func(c *corev1.Container) { c.Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 80}} },
		"resources.limits[nvidia.com/gpu]": func(c *corev1.Container) {
			c.Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
		},
		"livenessProbe.terminationGracePeriodSeconds": func(c *corev1.Container) {
			c.LivenessProbe = &corev1.Probe{TerminationGracePeriodSeconds: new(int64(MaxGracePeriod + 1))}
		},
		"livenessProbe.httpGet.host": func(c *corev1.Container) {
			c.LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Host: "198.51.100.9"}}}
		},
		"readinessProbe.tcpSocket.host": func(c *corev1.Container) {
			c.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Host: "198.51.100.9"}}}
		},
		"lifecycle.preStop.httpGet.host": func(c *corev1.Container) {
			c.Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Host: "198.51.100.9"}}}
		},
		"volumeMounts[0].mountPropagation": func(c *corev1.Container) {
			c.VolumeMounts = []corev1.VolumeMount{{Name: "v", MountPropagation: new(corev1.MountPropagationBidirectional)}}
		},
		"env[0].valueFrom.fieldRef.fieldPath": func(c *corev1.Container) {
			c.Env = []corev1.EnvVar{{Name: "X", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.x"}}}}
		},
	}
	for want, change := range container {
		for _, kind := range []string{"containers", "initContainers", "ephemeralContainers"} {
			c := corev1.Container{Name: "c", Image: "x"}
			change(&c)
			p := pod(func(p *corev1.Pod) {
				switch kind {
				case "containers":
					p.Spec.Containers = []corev1.Container{c}
				case "initContainers":
					p.Spec.InitContainers = []corev1.Container{c}
				default:
					p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon(c)}}
				}
			})
			full := fmt.Sprintf("spec.%s[0].%s", kind, want)
			if kind == "ephemeralContainers" && strings.HasPrefix(want, "resources") {
				full = "spec.ephemeralContainers[0].resources" // Refused as a whole.
			}
			if _, errs := TranslatePod(p, options()); len(errs) != 1 || errs[0].Field != full {
				t.Errorf("%s: got %v", full, errs)
			}
		}
	}
}

func TestIgnoredFieldsAreReportedAndNotCopied(t *testing.T) {
	p := pod(func(p *corev1.Pod) {
		p.Spec.PriorityClassName, p.Spec.Priority = "system-node-critical", new(int32(2000001000))
		p.Spec.Tolerations = []corev1.Toleration{
			{Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
			{Operator: corev1.TolerationOpExists},
		}
	})
	out := mustTranslate(t, p)
	if s := out.Host.Spec; s.Tolerations != nil || s.PriorityClassName != "" || s.Priority != nil {
		t.Error("copied to the host")
	}
	if !slices.Equal(out.Ignored, []string{"spec.priorityClassName", "spec.tolerations[1]"}) {
		t.Errorf("ignored %v", out.Ignored)
	}
}

func TestResources(t *testing.T) {
	list := func(cpu, memory string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	}
	for name, c := range map[string]struct {
		in                                               corev1.ResourceRequirements
		requestCPU, requestMemory, limitCPU, limitMemory string
	}{
		"empty":            {corev1.ResourceRequirements{}, "50m", "128Mi", "500m", "512Mi"},
		"zero limits":      {corev1.ResourceRequirements{Limits: list("0", "0"), Requests: list("0", "0")}, "50m", "128Mi", "500m", "512Mi"},
		"large requests":   {corev1.ResourceRequirements{Requests: list("2", "1Gi")}, "2", "1Gi", "2", "1Gi"},
		"small limits":     {corev1.ResourceRequirements{Limits: list("10m", "16Mi")}, "10m", "16Mi", "10m", "16Mi"},
		"developer values": {corev1.ResourceRequirements{Requests: list("1", "1Gi"), Limits: list("2", "2Gi")}, "1", "1Gi", "2", "2Gi"},
	} {
		p := pod(func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources = c.in
			p.Spec.InitContainers = []corev1.Container{{Name: "init", Resources: c.in}}
		})
		host := mustTranslate(t, p).Host.Spec
		for _, container := range append(host.Containers, host.InitContainers...) {
			r := container.Resources
			for _, v := range []struct {
				got  resource.Quantity
				want string
			}{{r.Requests[corev1.ResourceCPU], c.requestCPU}, {r.Requests[corev1.ResourceMemory], c.requestMemory}, {r.Limits[corev1.ResourceCPU], c.limitCPU}, {r.Limits[corev1.ResourceMemory], c.limitMemory}} {
				if v.got.Cmp(resource.MustParse(v.want)) != 0 {
					t.Errorf("%s, %s: got %s, want %s", name, container.Name, v.got.String(), v.want)
				}
			}
			if limit := r.Limits[corev1.ResourceEphemeralStorage]; limit.Sign() <= 0 {
				t.Errorf("%s: no ephemeral storage limit", name)
			}
		}
	}
}

func TestUserNamespaces(t *testing.T) {
	p := pod(func(p *corev1.Pod) { p.Spec.HostUsers = new(false) })
	if got := mustTranslate(t, p).Host.Spec.HostUsers; got == nil || *got {
		t.Error("hostUsers: false was lost")
	}
}

func TestDNS(t *testing.T) {
	for policy, search := range map[corev1.DNSPolicy]int{corev1.DNSClusterFirst: 3, corev1.DNSClusterFirstWithHostNet: 3, corev1.DNSDefault: 0} {
		p := pod(func(p *corev1.Pod) {
			p.Spec.DNSPolicy = policy
			p.Spec.DNSConfig = &corev1.PodDNSConfig{Nameservers: []string{"203.0.113.1", "203.0.113.2", "203.0.113.3"}}
		})
		spec := mustTranslate(t, p).Host.Spec
		if spec.DNSPolicy != corev1.DNSNone || len(spec.DNSConfig.Searches) != search {
			t.Errorf("%s: %s %+v", policy, spec.DNSPolicy, spec.DNSConfig)
		}
		if n := spec.DNSConfig.Nameservers; len(n) != 3 || n[0] != "198.51.100.2" {
			t.Errorf("%s: nameservers %v", policy, n)
		}
	}
}

func TestDeveloperVariablesWinOverServiceLinks(t *testing.T) {
	opts := options()
	opts.ServiceLinks = "links"
	p := pod(func(p *corev1.Pod) {
		p.Spec.EnableServiceLinks = nil
		p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "own"}}}}
	})
	out, errs := TranslatePod(p, opts)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	from := out.Host.Spec.Containers[0].EnvFrom
	if len(from) != 2 || from[0].ConfigMapRef == nil || from[0].ConfigMapRef.Name != "links" || from[1].SecretRef == nil {
		t.Errorf("envFrom %+v", from)
	}
}

func TestIdentityOfThePod(t *testing.T) {
	p := pod(func(p *corev1.Pod) {
		p.Labels["pod-security.kubernetes.io/enforce"] = "privileged"
		p.Labels["owner"] = "b"
		c := &p.Spec.Containers[0]
		for _, path := range []string{"metadata.name", "metadata.namespace", "metadata.annotations['note']", "status.podIP"} {
			c.Env = append(c.Env, corev1.EnvVar{Name: path, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: path}}})
		}
		p.Spec.Volumes = []corev1.Volume{{Name: "info", VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{
			Items: []corev1.DownwardAPIVolumeFile{{Path: "labels", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels"}}},
		}}}}
	})
	host := mustTranslate(t, p).Host
	if host.Labels["owner"] != "a" {
		t.Error("a virtual label replaced an owner label")
	}
	for k := range host.Labels {
		if strings.HasPrefix(k, "pod-security") {
			t.Errorf("label %s reached the host", k)
		}
	}
	resolve := func(ref *corev1.ObjectFieldSelector) string {
		key := strings.TrimSuffix(strings.TrimPrefix(ref.FieldPath, "metadata.annotations['"), "']")
		return host.Annotations[key]
	}
	got := map[string]string{}
	for _, e := range host.Spec.Containers[0].Env {
		if e.ValueFrom != nil {
			got[e.Name] = resolve(e.ValueFrom.FieldRef)
		}
	}
	if got["metadata.name"] != "web-0" || got["metadata.namespace"] != "shop" || got["metadata.annotations['note']"] != "$(HOME)" {
		t.Errorf("env %v", got)
	}
	want := "app=\"web\"\nowner=\"b\"\npod-security.kubernetes.io/enforce=\"privileged\""
	if labels := resolve(host.Spec.Volumes[0].DownwardAPI.Items[0].FieldRef); labels != want {
		t.Errorf("labels file %q", labels)
	}
	if host.Spec.Hostname != "web-0" {
		t.Errorf("hostname %q", host.Spec.Hostname)
	}
}

func TestServiceAccountToken(t *testing.T) {
	p := pod(func(p *corev1.Pod) {
		p.Spec.Volumes = []corev1.Volume{{Name: "kube-api-access", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
			{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3607))}},
			{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}}},
		}}}}}
	})
	out := mustTranslate(t, p)
	if !reflect.DeepEqual(out.Tokens, []Token{{Key: "kube-api-access.0", ExpirationSeconds: 3607}}) {
		t.Errorf("tokens %+v", out.Tokens)
	}
	spec := out.Host.Spec
	if spec.Volumes[0].Projected.Sources[0].ServiceAccountToken != nil {
		t.Error("a host token is projected")
	}
	if *spec.AutomountServiceAccountToken || spec.ServiceAccountName != "workload" {
		t.Error("host ServiceAccount settings")
	}
	if !slices.Equal(out.ConfigMaps, []string{"kube-root-ca.crt"}) {
		t.Errorf("config maps %v", out.ConfigMaps)
	}
}

func TestAffinityStaysInsideTheCluster(t *testing.T) {
	term := corev1.PodAffinityTerm{TopologyKey: corev1.LabelHostname, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}
	p := pod(func(p *corev1.Pod) {
		all := term
		all.NamespaceSelector = &metav1.LabelSelector{}
		p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{term, all}}}
	})
	host := mustTranslate(t, p).Host
	terms := host.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	for _, term := range terms {
		if term.Namespaces != nil || term.NamespaceSelector != nil {
			t.Errorf("term leaves the host namespace: %+v", term)
		}
	}
	matches := func(i int, labels map[string]string) bool {
		s, err := metav1.LabelSelectorAsSelector(terms[i].LabelSelector)
		if err != nil {
			t.Fatal(err)
		}
		return s.Matches(labelSet(labels))
	}
	other := Labels(nil, "other", map[string]string{"app": "web"})
	if !matches(0, host.Labels) || matches(0, other) || !matches(1, other) {
		t.Error("namespace scope is wrong")
	}
}

type labelSet map[string]string

func (l labelSet) Has(k string) bool              { _, ok := l[k]; return ok }
func (l labelSet) Get(k string) string            { return l[k] }
func (l labelSet) Lookup(k string) (string, bool) { v, ok := l[k]; return v, ok }

func TestHostName(t *testing.T) {
	seen := map[string]string{}
	for _, in := range [][2]string{{"a", "b-c"}, {"a-b", "c"}, {"a", "b.c"}, {"a", strings.Repeat("x", 253)}, {"a", strings.Repeat("x", 252) + "y"}, {"a", strings.Repeat("x", 45) + ".y"}} {
		got := HostName(in[0], in[1])
		if errs := validation.IsDNS1123Label(got); len(errs) > 0 {
			t.Errorf("%v: %q %v", in, got, errs)
		}
		if other, ok := seen[got]; ok {
			t.Errorf("%v collides with %s", in, other)
		}
		seen[got] = fmt.Sprint(in)
	}
}

// TestServiceNamesTellWhereTheEndpointsComeFrom looks for a Service with a selector whose name says the opposite.
func TestServiceNamesTellWhereTheEndpointsComeFrom(t *testing.T) {
	for _, name := range []string{"web", "unselected", "unselected-", "unselected-web", "unselected.web", UnselectedPrefix + strings.Repeat("x", 60), strings.Repeat("x", 63)} {
		selected, unselected := ServiceName("shop", name, true), ServiceName("shop", name, false)
		if strings.HasPrefix(selected, UnselectedPrefix) || !strings.HasPrefix(unselected, UnselectedPrefix) || selected == ServiceName("bank", name, true) {
			t.Errorf("%s: %s and %s", name, selected, unselected)
		}
		for _, got := range []string{selected, unselected} {
			if errs := validation.IsDNS1123Label(got); len(errs) > 0 {
				t.Errorf("%s: %s %v", name, got, errs)
			}
		}
	}
}
