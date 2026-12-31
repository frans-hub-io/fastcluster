// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

type auditEvent struct {
	Level, Stage, Verb, RequestURI string
	User                           struct {
		Username string
		Extra    map[string][]string
	}
	ImpersonatedUser              *struct{ Username string }
	ObjectRef                     struct{ Resource, Namespace, Name, Subresource string }
	RequestObject, ResponseObject json.RawMessage
}

// auditEvents waits for an event about the last object and returns everything about the namespace that came before.
func auditEvents(t *testing.T, namespace, last string) (events []auditEvent, text string) {
	t.Helper()
	for range 100 {
		events, text = nil, ""
		file, err := os.Open(filepath.Join(serverDir, "audit.log"))
		if err != nil {
			t.Fatalf("the virtual API server writes no audit events: %v", err)
		}
		done := false
		lines := bufio.NewScanner(file)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			var e auditEvent
			if json.Unmarshal(lines.Bytes(), &e) != nil || !strings.Contains(e.RequestURI, namespace) {
				continue
			}
			events, text = append(events, e), text+lines.Text()+"\n"
			done = done || e.ObjectRef.Name == last
		}
		_ = file.Close()
		if done {
			return events, text
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no audit event about %s", last)
	return nil, ""
}

func TestAuditEventsOfTheVirtualAPIServer(t *testing.T) {
	if !haveServers {
		t.Skip("needs API servers")
	}
	ctx := t.Context()
	namespace := fmt.Sprintf("audited-%d", time.Now().UnixNano())
	as := func(name string) *kubernetes.Clientset {
		user, err := virtualEnv.AddUser(envtest.User{Name: name, Groups: []string{"system:masters"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return kubernetes.NewForConfigOrDie(user.Config())
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	developer := as("dana")
	create, get := metav1.CreateOptions{}, metav1.GetOptions{}
	_, err := developer.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, create)
	must(err)
	_, err = developer.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "robot"}}, create)
	must(err)
	_, err = developer.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "robot"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: namespace, Name: "robot"}},
	}, create)
	must(err)
	_, err = developer.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "password"}, StringData: map[string]string{"k": "do-not-record-this"}}, create)
	must(err)
	token, err := developer.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, "robot", &authenticationv1.TokenRequest{}, create)
	must(err)
	anonymous := rest.AnonymousClientConfig(virtualConfig)
	anonymous.BearerToken = token.Status.Token
	robot := kubernetes.NewForConfigOrDie(anonymous)
	for range 100 { // The binding needs a moment.
		if _, err = robot.CoreV1().Secrets(namespace).Get(ctx, "password", get); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	must(err)

	// What the components do all the time.
	for _, name := range []string{controlplane.SyncerUser, controlplane.DNSUser, "system:kube-controller-manager", "fastcluster-operator"} {
		component := as(name)
		_, err = component.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{})
		must(err)
		_, err = component.CoreV1().Secrets(namespace).Get(ctx, "password", get)
		must(err)
	}
	_, err = as("system:kube-controller-manager").CoreV1().ServiceAccounts(namespace).CreateToken(ctx, "robot", &authenticationv1.TokenRequest{}, create)
	must(err)
	for in, name := range map[string]string{namespace: "leader", metav1.NamespaceSystem: namespace + "-component"} {
		leases := developer.CoordinationV1().Leases(in)
		lease, err := leases.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: name}}, create)
		must(err)
		lease.Annotations = map[string]string{"renewed": "1"}
		_, err = leases.Update(ctx, lease, metav1.UpdateOptions{})
		must(err)
		t.Cleanup(func() { _ = leases.Delete(context.Background(), name, metav1.DeleteOptions{}) })
	}

	// The name of a component does not hide anybody, and what a component changes is recorded.
	dressed := virtualConfigAs(t, "dana", controlplane.SyncerUser)
	_, err = dressed.CoreV1().Secrets(namespace).Get(ctx, "password", get)
	must(err)
	_, err = as(controlplane.SyncerUser).CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: names.StoreConfigMap}}, create)
	must(err)
	_, err = developer.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "last"}}, create)
	must(err)

	events, text := auditEvents(t, namespace, "last")
	if strings.Contains(text, "do-not-record-this") || strings.Contains(text, "ZG8tbm90LXJlY29yZC10aGlz") || strings.Contains(text, token.Status.Token) {
		t.Error("the content of an object is in the audit events")
	}
	found := map[string]int{}
	for _, e := range events {
		if e.Level != "Metadata" || e.Stage == "RequestReceived" || e.RequestObject != nil || e.ResponseObject != nil {
			t.Errorf("more than metadata: %+v", e)
		}
		who := e.User.Username
		if e.ImpersonatedUser != nil {
			who += " as " + e.ImpersonatedUser.Username
		}
		what := e.ObjectRef.Resource
		if e.ObjectRef.Subresource != "" {
			what += "/" + e.ObjectRef.Subresource
		}
		found[who+": "+e.Verb+" "+what]++
		if who == "system:serviceaccount:"+namespace+":robot" {
			if id := e.User.Extra["authentication.kubernetes.io/credential-id"]; len(id) != 1 || !strings.HasPrefix(id[0], "JTI=") {
				t.Errorf("the event does not name the credential: %+v", e.User)
			}
		}
	}
	for _, want := range []string{
		"dana: create secrets", "dana: create serviceaccounts/token", "dana: create rolebindings", "dana: create leases", "dana: update leases",
		"system:serviceaccount:" + namespace + ":robot: get secrets",
		"dana as " + controlplane.SyncerUser + ": get secrets",
		controlplane.SyncerUser + ": create configmaps",
	} {
		if found[want] == 0 {
			t.Errorf("no event %q", want)
		}
	}
	for _, name := range []string{controlplane.SyncerUser, controlplane.DNSUser, "system:kube-controller-manager", "fastcluster-operator"} {
		for _, routine := range []string{": get secrets", ": list secrets", ": create serviceaccounts/token"} {
			if found[name+routine] > 0 {
				t.Errorf("a routine request is recorded: %s%s", name, routine)
			}
		}
	}
	for _, e := range events {
		if e.ObjectRef.Resource == "leases" && e.Verb == "update" && e.ObjectRef.Namespace == metav1.NamespaceSystem {
			t.Error("the renewal of a Lease of a component is recorded")
		}
	}
}

func virtualConfigAs(t *testing.T, name, impersonated string) *kubernetes.Clientset {
	user, err := virtualEnv.AddUser(envtest.User{Name: name, Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	config := user.Config()
	config.Impersonate = rest.ImpersonationConfig{UserName: impersonated, Groups: []string{"system:masters"}}
	return kubernetes.NewForConfigOrDie(config)
}
