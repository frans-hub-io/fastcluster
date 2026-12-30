// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// TestCharts runs common charts, rendered by hack/chart-fixtures.sh, through the translator. The golden files show what
// the host would get. Run with -update after a review.
func TestCharts(t *testing.T) {
	files, err := filepath.Glob("testdata/charts/*.yaml")
	if err != nil || len(files) != 4 {
		t.Fatalf("%v %v", files, err)
	}
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".yaml"), func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
			for {
				raw := map[string]any{}
				if err := decoder.Decode(&raw); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if len(raw) > 0 {
					translateManifest(t, &out, raw)
				}
			}
			golden := strings.TrimSuffix(file, ".yaml") + ".golden"
			if *update {
				if err := os.WriteFile(golden, out.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want, out.Bytes()) {
				t.Errorf("the host objects changed; review and run: go test ./internal/translate -update\n%s", out.String())
			}
		})
	}
}

func translateManifest(t *testing.T, out *bytes.Buffer, raw map[string]any) {
	t.Helper()
	into := func(obj any) {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(raw, obj, true); err != nil {
			t.Fatal(err)
		}
	}
	show := func(name string, ignored []string, host any) {
		text, err := sigsyaml.Marshal(host)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(out, "--- %v %s, ignored %q\n%s", raw["kind"], name, ignored, text)
	}
	var meta metav1.ObjectMeta
	var template corev1.PodTemplateSpec
	switch raw["kind"] {
	case "Deployment":
		var d appsv1.Deployment
		into(&d)
		meta, template = d.ObjectMeta, d.Spec.Template
	case "StatefulSet":
		var s appsv1.StatefulSet
		into(&s)
		meta, template = s.ObjectMeta, s.Spec.Template
	case "DaemonSet":
		var d appsv1.DaemonSet
		into(&d)
		meta, template = d.ObjectMeta, d.Spec.Template
	case "Job":
		var j batchv1.Job
		into(&j)
		meta, template = j.ObjectMeta, j.Spec.Template
	case "Service":
		var s corev1.Service
		into(&s)
		host, ignored := Service(&s, options())
		show(s.Name, ignored, host)
		return
	default:
		t.Fatalf("unexpected kind %v", raw["kind"])
	}
	virtual := &corev1.Pod{ObjectMeta: template.ObjectMeta, Spec: template.Spec}
	virtual.Namespace, virtual.Name, virtual.UID = meta.Namespace, meta.Name+"-0", "u1"
	pod, problems := TranslatePod(virtual, options())
	if len(problems) > 0 {
		t.Errorf("%s is refused: %v", meta.Name, problems.ToAggregate())
		return
	}
	show(meta.Name, pod.Ignored, pod.Host)
}
