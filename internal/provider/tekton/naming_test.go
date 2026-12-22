package tekton

import (
	"context"
	"testing"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton/testfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
)

var taskGVR = k8sschema.GroupVersionResource{Group: "tekton.dev", Version: "v1beta1", Resource: "tasks"}

// The kind is part of an action's identity: postgres/main and redis/main both
// declaring "Restart" must not hash to one Task.
func TestGenerateActionTaskName_KindIsPartOfIdentity(t *testing.T) {
	pg := GenerateActionTaskName("postgres", "main", "dev", "Restart")
	redis := GenerateActionTaskName("redis", "main", "dev", "Restart")
	if pg == redis {
		t.Fatalf("different kinds produced the same Task name %q", pg)
	}
	if pg != GenerateActionTaskName("postgres", "main", "dev", "Restart") {
		t.Error("must be deterministic")
	}
	if len(pg) != 32 {
		t.Errorf("want a 32-character hash, got %d: %q", len(pg), pg)
	}
	// GenerateNames joins with "-", so a "-" moving between fields collides.
	if GenerateActionTaskName("k", "a-b", "c", "n") == GenerateActionTaskName("k", "a", "b-c", "n") {
		t.Error("field boundaries are ambiguous")
	}
	// Existing Tasks keep the names GenerateNames gave them; new ones must not
	// accidentally reuse that scheme.
	if pg == GenerateNames("main", "dev", "Restart").TaskName {
		t.Error("new formula reproduces the legacy one")
	}
}

func TestActionTaskNameCandidate(t *testing.T) {
	base := GenerateActionTaskName("postgres", "main", "dev", "Restart")
	if got := ActionTaskNameCandidate(base, 1); got != base {
		t.Errorf("attempt 1 = %q, want the base name", got)
	}
	if got := ActionTaskNameCandidate(base, 2); got != base+"-2" {
		t.Errorf("attempt 2 = %q", got)
	}
	if got := ActionTaskNameCandidate(base, MaxActionTaskNameAttempts); len(got) > 63 {
		t.Errorf("candidate exceeds 63 characters: %q", got)
	}
	long := ActionTaskNameCandidate(string(make([]byte, 70)), 12)
	if len(long) != 63 || long[len(long)-3:] != "-12" {
		t.Errorf("over-long base must be truncated keeping the suffix, got %d chars ending %q", len(long), long[len(long)-3:])
	}
}

func ownedTask(name string, labels map[string]string, actionName *string) *unstructured.Unstructured {
	task := testfake.Task("tekton-pipelines", name, labels)
	if actionName != nil {
		task.SetAnnotations(map[string]string{ActionNameAnnotation: *actionName})
	}
	return task
}

func strp(s string) *string { return &s }

func TestActionTaskOwnedBy(t *testing.T) {
	labels := func(kind, res, env, display string) map[string]string {
		return map[string]string{
			"resource_kind": kind, "resource_name": res,
			"environment_unique_name": env, "display_name": display,
		}
	}
	tests := []struct {
		name string
		task *unstructured.Unstructured
		want bool
	}{
		{"same action, annotation", ownedTask("t", labels("postgres", "main", "dev", "Stop-DB"), strp("Stop DB")), true},
		{"same action, no annotation, display_name matches sanitized name", ownedTask("t", labels("postgres", "main", "dev", "Stop-DB"), nil), true},
		{"different kind", ownedTask("t", labels("redis", "main", "dev", "Stop-DB"), strp("Stop DB")), false},
		{"different resource", ownedTask("t", labels("postgres", "other", "dev", "Stop-DB"), strp("Stop DB")), false},
		{"different environment", ownedTask("t", labels("postgres", "main", "prod", "Stop-DB"), strp("Stop DB")), false},
		// "Stop-DB" sanitizes to the same label as "Stop DB"; the annotation
		// tells them apart.
		{"same labels, different raw name", ownedTask("t", labels("postgres", "main", "dev", "Stop-DB"), strp("Stop-DB")), false},
		{"no annotation, different display_name", ownedTask("t", labels("postgres", "main", "dev", "Start-DB"), nil), false},
		{"unlabelled Task", ownedTask("t", nil, nil), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ActionTaskOwnedBy(tt.task, "postgres", "main", "dev", "Stop DB"); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCreateOrAdopt(t *testing.T) {
	ctx := context.Background()
	desired := func() *unstructured.Unstructured {
		task := testfake.Task("tekton-pipelines", "t", map[string]string{"display_name": "mine"})
		_ = unstructured.SetNestedField(task.Object, "rendered", "spec", "description")
		return task
	}
	owns := func(existing *unstructured.Unstructured) bool { return existing.GetLabels()["display_name"] == "mine" }

	t.Run("created", func(t *testing.T) {
		c := testfake.NewClient()
		got, err := NewResourceOperations(c).CreateOrAdopt(ctx, desired(), taskGVR, owns)
		if err != nil || got != ClaimCreated {
			t.Fatalf("got %v, %v; want ClaimCreated", got, err)
		}
	})

	t.Run("adopts its own", func(t *testing.T) {
		c := testfake.NewClient(testfake.Task("tekton-pipelines", "t", map[string]string{"display_name": "mine"}))
		got, err := NewResourceOperations(c).CreateOrAdopt(ctx, desired(), taskGVR, owns)
		if err != nil || got != ClaimAdopted {
			t.Fatalf("got %v, %v; want ClaimAdopted", got, err)
		}
		obj, _ := c.Resource(taskGVR).Namespace("tekton-pipelines").Get(ctx, "t", metav1.GetOptions{})
		if d, _, _ := unstructured.NestedString(obj.Object, "spec", "description"); d != "rendered" {
			t.Errorf("adopted Task not updated to the desired spec: %q", d)
		}
	})

	t.Run("leaves another's alone", func(t *testing.T) {
		c := testfake.NewClient(testfake.Task("tekton-pipelines", "t", map[string]string{"display_name": "theirs"}))
		got, err := NewResourceOperations(c).CreateOrAdopt(ctx, desired(), taskGVR, owns)
		if err != nil || got != ClaimTaken {
			t.Fatalf("got %v, %v; want ClaimTaken", got, err)
		}
		obj, _ := c.Resource(taskGVR).Namespace("tekton-pipelines").Get(ctx, "t", metav1.GetOptions{})
		if obj.GetLabels()["display_name"] != "theirs" {
			t.Error("another action's Task was modified")
		}
		if _, found, _ := unstructured.NestedString(obj.Object, "spec", "description"); found {
			t.Error("another action's Task was overwritten")
		}
	})

	t.Run("create error surfaces", func(t *testing.T) {
		c := testfake.NewClient()
		testfake.WithError(c, "create", taskGVR, testfake.ErrInternalServer("etcd unavailable"))
		if _, err := NewResourceOperations(c).CreateOrAdopt(ctx, desired(), taskGVR, owns); err == nil {
			t.Fatal("expected the create error")
		}
	})
}
