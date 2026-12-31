// Package kubeconfig reads what the program fastcluster and the console write in the way kubectl does.
package kubeconfig

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

// TestKubeconfigs takes the files that the tests of the console have written: hack/test.sh of the console runs it.
func TestKubeconfigs(t *testing.T) {
	path := os.Getenv("FASTCLUSTER_TEST_KUBECONFIGS")
	if path == "" {
		t.Skip("runs with the tests of the console")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Console string
		Cases   []struct{ Before, After, Cluster string }
	}
	if err := json.Unmarshal(data, &list); err != nil || len(list.Cases) == 0 {
		t.Fatal(err, len(list.Cases))
	}
	for _, c := range list.Cases {
		after := load(t, c.After)
		entry := "fastcluster-" + c.Cluster
		context, user, cluster := after.Contexts[entry], after.AuthInfos[entry], after.Clusters[entry]
		if after.CurrentContext != entry || context == nil || context.Cluster != entry || context.AuthInfo != entry ||
			cluster == nil || cluster.Server == "" || len(cluster.CertificateAuthorityData) == 0 {
			t.Fatalf("%s: %+v", c.After, after)
		}
		args := []string{"credential", "--console", list.Console, c.Cluster}
		if user == nil || user.Exec == nil || user.Exec.Command != "fastcluster" || !slices.Equal(user.Exec.Args, args) {
			t.Fatalf("%s: %+v", c.After, user)
		}
		before := api.NewConfig()
		if c.Before != "" {
			before = load(t, c.Before)
			if len(before.AuthInfos) == 0 {
				t.Fatalf("%s is empty", c.Before)
			}
		}
		delete(after.Contexts, entry)
		delete(after.AuthInfos, entry)
		delete(after.Clusters, entry)
		after.CurrentContext = before.CurrentContext
		if !reflect.DeepEqual(before, after) {
			t.Errorf("%s: %+v is now %+v", c.After, before, after)
		}
	}
}

func load(t *testing.T, path string) *api.Config {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config, err := clientcmd.Load(data)
	if err != nil {
		t.Fatalf("%s: %v\n%s", path, err, data)
	}
	return config
}
