package tekton

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The identity tokens mounted on every action. facets_actions_identity outputs
// ActionTokenAudience and ActionTokenPath, so what a module puts in a cloud's
// trust cannot differ from what the pod presents.
const (
	ActionTokenAudience = "facets-actions"
	ActionTokenPath     = "/var/run/secrets/facets/actions/token"

	// GCPTokenAudience is the only audience that already linked GCP pools
	// accept, and GCPTokenPath is where their stored external_account configs
	// look. Both must match the control plane's GcpCredentials and setuplinks.
	GCPTokenAudience = "facets-gcp-wif"
	GCPTokenPath     = "/var/run/secrets/facets/gcp/token"

	// int64 because unstructured objects accept no other integer type.
	tokenExpirationSeconds int64 = 3600

	tokenRoot = "/var/run/secrets/"
)

// TokenMount is one projected service account token: its audience and the
// absolute path of the token file in every step.
type TokenMount struct {
	Audience string
	Path     string
}

// Directories under tokenRoot that something else mounts: Kubernetes, and the
// EKS webhooks for IAM roles and pod identity.
var foreignSecretDirs = []string{
	tokenRoot + "kubernetes.io",
	tokenRoot + "eks.amazonaws.com",
	tokenRoot + "pods.eks.amazonaws.com",
}

var tokenPathPattern = regexp.MustCompile(`^` + tokenRoot + `[A-Za-z0-9._/-]+$`)

// ActionTokens returns the default tokens followed by extra, or an error when
// an extra path cannot be mounted beside the others.
func ActionTokens(extra []TokenMount) ([]TokenMount, error) {
	tokens := []TokenMount{
		{Audience: ActionTokenAudience, Path: ActionTokenPath},
		{Audience: GCPTokenAudience, Path: GCPTokenPath},
	}
	for _, e := range extra {
		if e.Audience == "" {
			return nil, fmt.Errorf("token_path %q has an empty audience", e.Path)
		}
		if err := checkTokenPath(e.Path, tokens); err != nil {
			return nil, err
		}
		tokens = append(tokens, e)
	}
	return tokens, nil
}

// checkTokenPath confines a token to its own directory under tokenRoot. Each
// token is a volume mounted over a whole directory, so a shared or nested one is
// rejected by Kubernetes or hides the other's files, and one outside tokenRoot
// would hide part of the step's image.
func checkTokenPath(p string, taken []TokenMount) error {
	// Kubernetes refuses a projected file named "..x", but only when the pod starts.
	if !tokenPathPattern.MatchString(p) || path.Clean(p) != p || strings.HasPrefix(path.Base(p), "..") {
		return fmt.Errorf("token_path %q must be a clean absolute file path under %s, using only letters, digits and . _ - /", p, tokenRoot)
	}
	dir := path.Dir(p)
	for _, d := range foreignSecretDirs {
		if dirsOverlap(dir, d) {
			return fmt.Errorf("token_path %q is reserved: %s is mounted by the cluster", p, d)
		}
	}
	for _, t := range taken {
		if !dirsOverlap(dir, path.Dir(t.Path)) {
			continue
		}
		if t.Path == ActionTokenPath || t.Path == GCPTokenPath {
			return fmt.Errorf("token_path %q is reserved: the provider mounts its own token at %s", p, t.Path)
		}
		return fmt.Errorf("token_path %q shares a directory with %q: give each token its own directory", p, t.Path)
	}
	return nil
}

func dirsOverlap(a, b string) bool {
	return strings.HasPrefix(a+"/", b+"/") || strings.HasPrefix(b+"/", a+"/")
}

// tokenVolumes renders the tokens as volumes and the matching volumeMounts.
func tokenVolumes(tokens []TokenMount) (volumes, mounts []interface{}) {
	for i, t := range tokens {
		name := fmt.Sprintf("facets-token-%d", i)
		volumes = append(volumes, map[string]interface{}{
			"name": name,
			"projected": map[string]interface{}{
				"sources": []interface{}{map[string]interface{}{
					"serviceAccountToken": map[string]interface{}{
						"audience":          t.Audience,
						"expirationSeconds": tokenExpirationSeconds,
						"path":              path.Base(t.Path),
					},
				}},
			},
		})
		mounts = append(mounts, map[string]interface{}{
			"name":      name,
			"mountPath": path.Dir(t.Path),
			"readOnly":  true,
		})
	}
	return volumes, mounts
}

// MountedTokens reads the tokens a live Task mounts on its steps, as token path
// => audience. A volume without its mount does not count: no step can read it.
func MountedTokens(task *unstructured.Unstructured) map[string]string {
	dirs := map[string]string{}
	mounts, _, _ := unstructured.NestedSlice(task.Object, "spec", "stepTemplate", "volumeMounts")
	for _, m := range mounts {
		if mount, ok := m.(map[string]interface{}); ok {
			name, _, _ := unstructured.NestedString(mount, "name")
			dirs[name], _, _ = unstructured.NestedString(mount, "mountPath")
		}
	}

	out := map[string]string{}
	volumes, _, _ := unstructured.NestedSlice(task.Object, "spec", "volumes")
	for _, v := range volumes {
		volume, ok := v.(map[string]interface{})
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(volume, "name")
		dir, mounted := dirs[name]
		if !mounted {
			continue
		}
		sources, _, _ := unstructured.NestedSlice(volume, "projected", "sources")
		for _, s := range sources {
			source, ok := s.(map[string]interface{})
			if !ok {
				continue
			}
			file, found, _ := unstructured.NestedString(source, "serviceAccountToken", "path")
			if !found {
				continue
			}
			out[path.Join(dir, file)], _, _ = unstructured.NestedString(source, "serviceAccountToken", "audience")
		}
	}
	return out
}
