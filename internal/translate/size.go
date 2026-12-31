// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

const (
	// MaxPodSize limits what one version of a host Pod takes in the database of the host, without its status. It is also the
	// longest text that Linux takes as one argument or variable of a program.
	MaxPodSize = 128 << 10
	// podSlack is for what the host itself adds to a Pod, such as the node and tolerations.
	podSlack = 16 << 10
	// tokenSize is what a ServiceAccount token takes in its Secret, with a share of the entry in the database.
	tokenSize = 4 << 10
)

// TooLarge names the largest part of a Pod that is too large to be created. Running Pods are not measured: some are from
// a version without this limit.
func (p *Pod) TooLarge() *field.Error {
	labels, annotations, spec := parts(p.Host)
	tokens := len(p.Tokens) * tokenSize
	if labels+annotations+cost(spec)+tokens <= MaxPodSize {
		return nil
	}
	path, most := field.NewPath("metadata", "labels"), labels
	larger := func(p *field.Path, size int) {
		if size > most {
			path, most = p, size
		}
	}
	larger(field.NewPath("metadata", "annotations"), annotations)
	at := field.NewPath("spec")
	for name, value := range spec {
		containers, _ := value.([]any)
		if name != "containers" && name != "initContainers" {
			size := cost(value)
			if name == "volumes" {
				size += tokens
			}
			larger(at.Child(name), size)
			continue
		}
		for i, c := range containers {
			for part, value := range c.(map[string]any) {
				larger(at.Child(name).Index(i).Child(part), cost(value))
			}
		}
	}
	return field.Forbidden(path, fmt.Sprintf("a Pod takes at most %d KiB on the host, and this is its largest part; put long texts into a ConfigMap", MaxPodSize>>10))
}

// Grows reports whether a change makes a running Pod larger than any new one. A Pod that is larger already may change.
func Grows(host, updated *corev1.Pod) bool {
	return podSize(updated) > MaxPodSize+podSlack && podSize(host) <= MaxPodSize+podSlack
}

func podSize(p *corev1.Pod) int {
	labels, annotations, spec := parts(p)
	return labels + annotations + cost(spec)
}

func parts(p *corev1.Pod) (labels, annotations int, spec map[string]any) {
	data, err := json.Marshal(p.Spec)
	if err == nil {
		err = json.Unmarshal(data, &spec)
	}
	if err != nil {
		return MaxPodSize, 0, nil
	}
	return cost(texts(p.Labels)), cost(texts(p.Annotations)), spec
}

func texts(m map[string]string) map[string]any {
	out := map[string]any{}
	for key, value := range m {
		out[key] = value
	}
	return out
}

// listKeys are the fields that name an entry of a list in the managed fields.
var listKeys = []string{"name", "mountPath", "devicePath", "containerPort", "protocol", "ip", "topologyKey", "whenUnsatisfiable"}

// cost is the size of a value together with its managed fields, a list of all field names that the API server keeps with
// every object. For many small fields the list is much longer than the values.
func cost(value any) int {
	switch v := value.(type) {
	case map[string]any:
		size := 2
		for key, child := range v {
			size += quoted(key) + 10 + cost(child)
		}
		return size
	case []any:
		size := 2
		for _, child := range v {
			size += 2 + cost(child)
			if entry, ok := child.(map[string]any); ok {
				size += 14
				for key, value := range entry {
					if slices.Contains(listKeys, key) {
						size += quoted(key) + quoted(fmt.Sprint(value))
					}
				}
			}
		}
		return size
	case string:
		return len(v) + 3
	default:
		return 6
	}
}

// quoted is the length of a text in a JSON text that is a JSON text itself.
func quoted(s string) int {
	once, _ := json.Marshal(s)
	twice, _ := json.Marshal(string(once))
	return len(twice)
}
