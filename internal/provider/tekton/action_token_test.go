package tekton

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestActionTokens_ExtraPaths(t *testing.T) {
	const azure = "/var/run/secrets/facets/azure/token"
	for _, tc := range []struct {
		name  string
		paths []string
		ok    bool
	}{
		{"none", nil, true},
		{"own directory", []string{azure}, true},
		{"two directories", []string{azure, "/var/run/secrets/facets/other/token"}, true},
		{"name prefix is not nesting", []string{"/var/run/secrets/facets/actions-2/token"}, true},
		{"duplicate", []string{azure, azure}, false},
		{"same directory", []string{azure, "/var/run/secrets/facets/azure/token2"}, false},
		{"nested", []string{azure, "/var/run/secrets/facets/azure/sub/token"}, false},
		{"default token", []string{ActionTokenPath}, false},
		{"beside the GCP token", []string{"/var/run/secrets/facets/gcp/other"}, false},
		{"parent of the defaults", []string{"/var/run/secrets/facets/token"}, false},
		{"kubernetes", []string{"/var/run/secrets/kubernetes.io/serviceaccount/x"}, false},
		{"eks", []string{"/var/run/secrets/eks.amazonaws.com/serviceaccount/x"}, false},
		{"root itself", []string{"/var/run/secrets/token"}, false},
		{"outside", []string{"/etc/token"}, false},
		{"relative", []string{"token"}, false},
		{"dot dot", []string{"/var/run/secrets/facets/../../../../etc/token"}, false},
		{"trailing slash", []string{"/var/run/secrets/facets/azure/"}, false},
		{"file kubernetes refuses", []string{"/var/run/secrets/facets/azure/..token"}, false},
		{"tekton variable", []string{"/var/run/secrets/$(params.x)/token"}, false},
		{"empty", []string{""}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var extra []TokenMount
			for _, p := range tc.paths {
				extra = append(extra, TokenMount{Audience: "a", Path: p})
			}
			got, err := ActionTokens(extra)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if tc.ok && len(got) != 2+len(extra) {
				t.Errorf("got %d tokens, want %d", len(got), 2+len(extra))
			}
		})
	}
	if _, err := ActionTokens([]TokenMount{{Path: azure}}); err == nil {
		t.Error("empty audience accepted")
	}
}

func TestBuildTask_Tokens(t *testing.T) {
	bare := BuildTask(TaskSpec{TaskName: "t", Namespace: "n"}, nil, nil)
	for _, field := range []string{"volumes", "stepTemplate"} {
		if _, found, _ := unstructured.NestedFieldNoCopy(bare.Object, "spec", field); found {
			t.Errorf("Task without tokens has spec.%s", field)
		}
	}

	tokens, err := ActionTokens([]TokenMount{{Audience: "api://AzureADTokenExchange", Path: "/var/run/secrets/facets/azure/token"}})
	if err != nil {
		t.Fatal(err)
	}
	task := BuildTask(TaskSpec{TaskName: "t", Namespace: "n", Tokens: tokens}, []interface{}{}, []interface{}{})
	task = task.DeepCopy() // panics on a type the API machinery cannot carry

	want := map[string]string{
		"/var/run/secrets/facets/actions/token": "facets-actions",
		"/var/run/secrets/facets/gcp/token":     "facets-gcp-wif",
		"/var/run/secrets/facets/azure/token":   "api://AzureADTokenExchange",
	}
	if got := MountedTokens(task); !reflect.DeepEqual(got, want) {
		t.Errorf("mounted = %v, want %v", got, want)
	}

	volumes, _, _ := unstructured.NestedSlice(task.Object, "spec", "volumes")
	for _, v := range volumes {
		sources, _, _ := unstructured.NestedSlice(v.(map[string]interface{}), "projected", "sources")
		exp, _, _ := unstructured.NestedInt64(sources[0].(map[string]interface{}), "serviceAccountToken", "expirationSeconds")
		if exp != 3600 {
			t.Errorf("expirationSeconds = %d, want 3600", exp)
		}
	}
	mounts, _, _ := unstructured.NestedSlice(task.Object, "spec", "stepTemplate", "volumeMounts")
	for _, m := range mounts {
		if m.(map[string]interface{})["readOnly"] != true {
			t.Errorf("mount %v is writable", m)
		}
	}

	// A volume no step mounts gives no step a token.
	unstructured.RemoveNestedField(task.Object, "spec", "stepTemplate")
	if got := MountedTokens(task); len(got) != 0 {
		t.Errorf("unmounted volumes reported as mounted: %v", got)
	}
}
