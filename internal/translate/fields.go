// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"reflect"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// reported are the kinds whose refused fields reach the status of the VirtualCluster.
var reported = map[string]reflect.Type{
	"Pod":                   reflect.TypeFor[corev1.Pod](),
	"PersistentVolumeClaim": reflect.TypeFor[corev1.PersistentVolumeClaim](),
	"NetworkPolicy":         reflect.TypeFor[networkingv1.NetworkPolicy](),
	"HTTPRoute":             reflect.TypeFor[gatewayv1.HTTPRoute](),
}

var (
	pathName  = regexp.MustCompile(`^\.?([A-Za-z0-9]+)`)
	pathIndex = regexp.MustCompile(`^\[([0-9]+|\*)\]`)
	anyIndex  = regexp.MustCompile(`\[[0-9]+\]`)
)

// FieldPath returns the path as far as it names fields of the type of an object. A map key becomes [*] and ends the path.
// So the result has no text of a developer, whatever a key looks like.
func FieldPath(object any, path string) string { return fieldPath(reflect.TypeOf(object), path) }

func fieldPath(t reflect.Type, path string) string {
	out := ""
	for path != "" {
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
			continue
		}
		var match []string
		switch t.Kind() {
		case reflect.Map:
			if strings.HasPrefix(path, "[") {
				out += "[*]"
			}
			return out
		case reflect.Slice:
			if match = pathIndex.FindStringSubmatch(path); match == nil {
				return out
			}
			t = t.Elem()
		case reflect.Struct:
			if match = pathName.FindStringSubmatch(path); match == nil || strings.HasPrefix(path, ".") != (out != "") {
				return out
			}
			next, ok := fieldType(t, match[1])
			if !ok {
				return out
			}
			t = next
		default:
			return out
		}
		out += match[0]
		path = path[len(match[0]):]
	}
	return out
}

func fieldType(t reflect.Type, name string) (reflect.Type, bool) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == name {
			return f.Type, true
		}
		if tag == "" && f.Anonymous && f.Type.Kind() == reflect.Struct {
			if found, ok := fieldType(f.Type, name); ok {
				return found, true
			}
		}
	}
	return nil, false
}

// AnyIndex replaces the list indexes in a result of FieldPath by [*].
func AnyIndex(path string) string { return anyIndex.ReplaceAllString(path, "[*]") }

// IsReportedField reports whether AnyIndex can have returned this path for an object of this kind.
func IsReportedField(kind, path string) bool {
	t, ok := reported[kind]
	return ok && path != "" && AnyIndex(fieldPath(t, path)) == path
}
