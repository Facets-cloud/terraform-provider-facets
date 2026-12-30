package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
)

// The CLI starts a fresh copy of this test executable as its local provider.
func TestAccessProviderProcess(t *testing.T) {
	if os.Getenv("FACETS_TEST_PROVIDER_PROCESS") != "1" {
		return
	}
	ca, err := os.ReadFile(os.Getenv("FACETS_TEST_CA"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid test CA")
	}
	http.DefaultTransport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
	if err := providerserver.Serve(context.Background(), New("0.0.1"), providerserver.ServeOpts{
		Address: "registry.terraform.io/facets-cloud/facets",
	}); err != nil {
		t.Fatal(err)
	}
}

type accessFixture struct {
	mu                 sync.Mutex
	role               map[string]any
	groups             map[string]map[string]any
	users              map[string]map[string]any
	current            map[string]any
	listReads          int
	writes             int
	groupPosts         int
	unclearPost        bool
	loseGroup          bool
	failPersonReadback bool
}

func fixtureGroup(id, name string) map[string]any {
	return map[string]any{
		"id": id, "groupName": name, "baseRole": "VIEWER",
		"stackNames": []string{"project"}, "clusterIds": []string{"env"},
		"accounts": []string{}, "associatedResourceGroups": []string{},
	}
}

func fixtureUser(id, email string, groups, roles []string) map[string]any {
	return map[string]any{
		"id": id, "userName": email, "roles": roles, "groupIds": groups,
		"description": "Keep this description", "picture": "keep-picture",
		"clusterIds": []string{"keep-env"}, "teams": []string{"keep-team"}, "serviceAccount": false,
	}
}

func newAccessFixture() *accessFixture {
	return &accessFixture{
		role: map[string]any{
			"roleName": "project-role", "roleType": "USER_DEFINED", "raptorMode": "CUSTOM",
			"k8sRole": "namespace-view", "k8sClusterRole": "cluster-view",
			"entities": []map[string]string{{"key": "READ"}},
		},
		groups: map[string]map[string]any{"group-a": fixtureGroup("group-a", "operators"), "group-b": fixtureGroup("group-b", "viewers")},
		users: map[string]map[string]any{
			"user-a": fixtureUser("user-a", "member@example.test", []string{"group-a", "group-b"}, []string{"VIEWER"}),
			"user-b": fixtureUser("user-b", "direct@example.test", nil, []string{"project-role"}),
		},
		current: fixtureUser("runner", "runner@example.test", nil, []string{"CC-ADMIN"}),
	}
}

func (f *accessFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	user, token, ok := r.BasicAuth()
	if !ok || user != "runner@example.test" || token != "test-access-token" {
		http.Error(w, "test-access-token", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		f.writes++
	}
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/cc-ui/v1/users/current-user":
		send(f.current)
		return
	case "/cc-ui/v1/users/":
		f.listReads++
		users := make([]map[string]any, 0, len(f.users))
		for _, user := range f.users {
			users = append(users, user)
		}
		send(users)
		return
	case "/cc-ui/v1/custom-role/project-role":
		if f.role != nil {
			send(f.role)
			return
		}
	case "/cc-ui/v1/custom-role/roles":
		send([]map[string]any{{"roleName": "VIEWER", "baseRole": true}, {"roleName": "CC-GUEST", "baseRole": true}, {"roleName": "project-role"}, {"roleName": "CC-ADMIN"}})
		return
	case "/cc-ui/v1/user-groups/":
		if r.Method == http.MethodGet {
			groups := make([]map[string]any, 0, len(f.groups))
			for _, group := range f.groups {
				groups = append(groups, group)
			}
			send(groups)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid fixture request", 400)
			return
		}
		if !f.loseGroup || r.Method != http.MethodPost {
			f.groups[body["id"].(string)] = body
		}
		if r.Method == http.MethodPost {
			f.groupPosts++
			if f.unclearPost {
				// Persist the group, then lose the successful HTTP response.
				http.Error(w, "test-access-token", 500)
				return
			}
		}
		send(body)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/cc-ui/v1/user-groups/") {
		id := strings.TrimPrefix(r.URL.Path, "/cc-ui/v1/user-groups/")
		if group := f.groups[id]; group != nil {
			if r.Method == http.MethodDelete {
				delete(f.groups, id)
				return
			}
			send(group)
			return
		}
	}
	if strings.HasPrefix(r.URL.Path, "/cc-ui/v1/users/") {
		if f.failPersonReadback && f.writes != 0 {
			http.Error(w, "test-access-token", 503)
			return
		}
		if user := f.users[strings.TrimPrefix(r.URL.Path, "/cc-ui/v1/users/")]; user != nil {
			send(user)
			return
		}
	}
	if strings.HasPrefix(r.URL.Path, "/api/users/") && r.Method == http.MethodPut {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid fixture request", 400)
			return
		}
		f.users[strings.TrimPrefix(r.URL.Path, "/api/users/")] = body
		send(body)
		return
	}
	http.Error(w, "test-access-token", 404)
}

type accessCLI struct {
	dir, executable, providerConfig string
	env                             []string
}

func newAccessCLI(t *testing.T, fixture *accessFixture) accessCLI {
	t.Helper()
	if os.Getenv("TF_ACC") != "1" {
		t.Skip("set TF_ACC=1 to run the access CLI test")
	}
	binary := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if binary == "" {
		binary = "terraform"
	}
	executable, err := exec.LookPath(binary)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(fixture)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	write := func(path, contents string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
	}
	ca := filepath.Join(dir, "ca.pem")
	write(ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})), 0600)
	bin := filepath.Join(dir, "mirror", "registry.terraform.io", "facets-cloud", "facets", "0.0.1", runtime.GOOS+"_"+runtime.GOARCH)
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	write(filepath.Join(bin, "terraform-provider-facets_v0.0.1"),
		"#!/bin/sh\nexec "+quote(testBinary)+" -test.run '^TestAccessProviderProcess$' -- \"$@\"\n", 0700)
	cliConfig := filepath.Join(dir, "cli.tfrc")
	write(cliConfig, fmt.Sprintf("provider_installation {\n filesystem_mirror {\n path = %q\n }\n}\n", filepath.Join(dir, "mirror")), 0600)
	return accessCLI{
		dir: dir, executable: executable,
		env: append(os.Environ(), "TF_CLI_CONFIG_FILE="+cliConfig, "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1",
			"FACETS_TEST_PROVIDER_PROCESS=1", "FACETS_TEST_CA="+ca),
		providerConfig: fmt.Sprintf(`
terraform {
  required_providers {
    facets = {
      source = "registry.terraform.io/facets-cloud/facets"
      version = "0.0.1"
    }
  }
}
provider "facets" {
  control_plane_url = %q
  control_plane_username = "runner@example.test"
  control_plane_token = "test-access-token"
}
`, server.URL),
	}
}

func (cli accessCLI) config(t *testing.T, config string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cli.dir, "main.tf"), []byte(cli.providerConfig+config), 0600); err != nil {
		t.Fatal(err)
	}
}

func (cli accessCLI) run(t *testing.T, code int, args ...string) string {
	t.Helper()
	cmd := exec.Command(cli.executable, append(args, "-no-color")...)
	cmd.Dir, cmd.Env = cli.dir, cli.env
	out, err := cmd.CombinedOutput()
	exit := 0
	if failure, ok := err.(*exec.ExitError); ok {
		exit = failure.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	output := string(out)
	if strings.Contains(output, "test-access-token") {
		t.Fatal("credential in CLI output")
	}
	if exit != code {
		t.Fatalf("%v exited %d, want %d\n%s", args, exit, code, output)
	}
	return output
}

const accessImports = `
import {
  to = facets_access_role.project
  id = "project-role"
}
import {
  to = facets_access_group.operators
  id = "group-a"
}
import {
  to = facets_access_person.member
  id = "user-a"
}
import {
  to = facets_access_person.direct
  id = "user-b"
}
`

const accessRoleGroup = `
resource "facets_access_role" "project" {
  name = "project-role"
  permissions = ["READ"]
  k8s_role = "namespace-view"
  k8s_cluster_role = "cluster-view"
}
resource "facets_access_group" "operators" {
  name = "operators"
  base_role = "VIEWER"
  projects = ["project"]
  environment_ids = ["env"]
  accounts = []
  resource_group_ids = []
  allow_unrestricted_scope = true
}
`

const accessPeople = `
resource "facets_access_person" "member" {
  email = "member@example.test"
  groups = [%s]
}
resource "facets_access_person" "direct" {
  email = "direct@example.test"
  groups = []
  %s
}
`

func TestAccAccessImportDriftAndPerson(t *testing.T) {
	fixture := newAccessFixture()
	cli := newAccessCLI(t, fixture)
	grouped := fmt.Sprintf(accessPeople, `"operators", "viewers"`, `direct_roles = ["project-role"]`)
	cli.config(t, accessRoleGroup+grouped+accessImports)
	cli.run(t, 0, "init")
	cli.run(t, 0, "apply", "-auto-approve")
	cli.run(t, 0, "plan", "-detailed-exitcode")
	fixture.mu.Lock()
	if fixture.writes != 0 || fixture.listReads != 0 {
		t.Errorf("import issued %d writes and %d collection user reads", fixture.writes, fixture.listReads)
	}
	fixture.groups["group-a"]["additionalRoles"] = []string{"project-role"}
	fixture.groups["group-a"]["clusterRoleBindings"] = map[string]string{"env": "project-role"}
	fixture.mu.Unlock()
	output := cli.run(t, 2, "plan", "-detailed-exitcode")
	for _, field := range []string{"additional_roles", "environment_roles"} {
		if !strings.Contains(output, field) {
			t.Errorf("plan did not show %s drift", field)
		}
	}
	cli.run(t, 0, "apply", "-auto-approve")
	cli.run(t, 0, "plan", "-detailed-exitcode")
	fixture.mu.Lock()
	fixture.users["user-a"]["groupId"] = "group-a"
	fixture.mu.Unlock()
	cli.config(t, accessRoleGroup+fmt.Sprintf(accessPeople, `"viewers", "operators"`, `direct_roles = ["project-role"]`))
	cli.run(t, 0, "apply", "-auto-approve")
	fixture.mu.Lock()
	member := fixture.users["user-a"]
	expected := fixtureUser("user-a", "member@example.test", []string{"group-b", "group-a"}, []string{"VIEWER"})
	expected["groupId"] = nil
	actualJSON, _ := json.Marshal(member)
	expectedJSON, _ := json.Marshal(expected)
	fixture.mu.Unlock()
	if string(actualJSON) != string(expectedJSON) {
		t.Errorf("person replacement did not preserve its other fields and requested group order\ngot %s\nwant %s", actualJSON, expectedJSON)
	}
}

func TestAccAccessPendingClearAndCreateRecovery(t *testing.T) {
	fixture := newAccessFixture()
	delete(fixture.users, "user-a")
	delete(fixture.users, "user-b")
	fixture.unclearPost = true
	cli := newAccessCLI(t, fixture)
	group := strings.Replace(accessRoleGroup[strings.Index(accessRoleGroup, `resource "facets_access_group"`):], `name = "operators"`, `name = "new-group"`, 1)
	people := fmt.Sprintf(accessPeople, "facets_access_group.operators.name", "")
	cli.config(t, group+people)
	cli.run(t, 0, "init")
	output := cli.run(t, 0, "apply", "-auto-approve")
	if !strings.Contains(output, "Facets person is pending") {
		t.Fatal("missing pending warning")
	}
	fixture.mu.Lock()
	if fixture.groupPosts != 1 || fixture.listReads != 1 {
		t.Errorf("expected one group POST and one user discovery, got %d and %d", fixture.groupPosts, fixture.listReads)
	}
	fixture.users["user-a"] = fixtureUser("user-a", "member@example.test", nil, []string{"CC-GUEST"})
	fixture.users["user-b"] = fixtureUser("user-b", "direct@example.test", nil, []string{"CC-GUEST"})
	fixture.mu.Unlock()
	cli.run(t, 0, "apply", "-auto-approve")
	output = cli.run(t, 1, "destroy", "-auto-approve", "-target=facets_access_person.member")
	if !strings.Contains(output, "set groups to []") {
		t.Fatalf("unsafe destroy was not refused as expected\n%s", output)
	}
	fixture.mu.Lock()
	fixture.users["user-a"]["roles"] = []string{"VIEWER"}
	fixture.mu.Unlock()
	cli.config(t, group+fmt.Sprintf(accessPeople, "", ""))
	output = cli.run(t, 2, "plan", "-detailed-exitcode")
	if !strings.Contains(output, "CC-GUEST") {
		t.Fatalf("plan did not show guest role\n%s", output)
	}
	cli.run(t, 0, "apply", "-auto-approve")
	fixture.mu.Lock()
	user := fixture.users["user-a"]
	roles, _ := user["roles"].([]any)
	groups, _ := user["groupIds"].([]any)
	if !reflect.DeepEqual(roles, []any{"CC-GUEST"}) || len(groups) != 0 || user["groupId"] != nil {
		t.Error("clearing a binding did not persist an empty group list and Guest")
	}
	fixture.mu.Unlock()
	cli.run(t, 0, "destroy", "-auto-approve", "-target=facets_access_person.member", "-target=facets_access_person.direct")
}

func TestAccAccessLockoutGuards(t *testing.T) {
	fixture := newAccessFixture()
	cli := newAccessCLI(t, fixture)
	grouped := fmt.Sprintf(accessPeople, `"operators", "viewers"`, `direct_roles = ["project-role"]`)
	config := accessRoleGroup + grouped + accessImports
	cli.config(t, config)
	cli.run(t, 0, "init")
	checkPlan := func(message string) {
		t.Helper()
		if output := cli.run(t, 1, "plan"); !strings.Contains(output, message) {
			t.Fatalf("expected %q\n%s", message, output)
		}
	}
	mutate := func(change func()) {
		t.Helper()
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		change()
	}

	t.Run("signed-in person", func(t *testing.T) {
		mutate(func() { fixture.current = fixture.users["user-a"] })
		checkPlan("cannot manage the signed-in identity")
		mutate(func() { fixture.current = fixtureUser("runner", "runner@example.test", nil, []string{"CC-ADMIN"}) })
	})
	t.Run("signed-in group", func(t *testing.T) {
		mutate(func() { fixture.current["groupIds"] = []string{"group-a"} })
		checkPlan("cannot manage a group of the signed-in identity")
		mutate(func() { fixture.current["groupIds"] = nil })
	})
	t.Run("signed-in role", func(t *testing.T) {
		mutate(func() { fixture.current["roles"] = []string{"PROJECT-ROLE"} })
		checkPlan("cannot manage a role of the signed-in identity")
		mutate(func() { fixture.current["roles"] = []string{"CC-ADMIN"} })
	})
	t.Run("current admins group", func(t *testing.T) {
		mutate(func() { fixture.groups["group-b"]["groupName"] = "AdMiNs" })
		checkPlan("cannot manage a person with an admin group")
		mutate(func() { fixture.groups["group-b"]["groupName"] = "viewers" })
	})
	t.Run("current admin role", func(t *testing.T) {
		mutate(func() { fixture.users["user-b"]["roles"] = []string{"cc-admin"} })
		checkPlan("cannot manage a groupless person with direct admin access")
		mutate(func() { fixture.users["user-b"]["roles"] = []string{"project-role"} })
	})
	for _, field := range []string{"baseRole", "additionalRoles", "clusterRoleBindings"} {
		t.Run(field+" admin grant", func(t *testing.T) {
			var grant any = "CC-ADMIN"
			switch field {
			case "additionalRoles":
				grant = []string{"CC-ADMIN"}
			case "clusterRoleBindings":
				grant = map[string]string{"env": "CC-ADMIN"}
			}
			mutate(func() { fixture.groups["group-b"][field] = grant })
			checkPlan("cannot manage a person with an admin group")
			mutate(func() { fixture.groups["group-b"] = fixtureGroup("group-b", "viewers") })
		})
	}

	cli.run(t, 0, "apply", "-auto-approve")
	mutate(func() {
		fixture.groups["admin-group"] = fixtureGroup("admin-group", "different-admins")
		fixture.groups["admin-group"]["clusterRoleBindings"] = map[string]string{"env": "CC-ADMIN"}
	})
	for _, example := range []struct{ group, diagnostic string }{
		{"different-admins", "cannot manage a person with an admin group"},
		{"AdMiNs", "cannot assign a person to the admins group"},
		{"missing-group", "release the group first"},
	} {
		cli.config(t, accessRoleGroup+fmt.Sprintf(accessPeople, fmt.Sprintf("%q", example.group), `direct_roles = ["project-role"]`))
		if output := cli.run(t, 1, "apply", "-auto-approve"); !strings.Contains(output, example.diagnostic) {
			t.Fatalf("expected %q\n%s", example.diagnostic, output)
		}
	}
	cli.config(t, accessRoleGroup+fmt.Sprintf(accessPeople, `"operators", "viewers"`, `direct_roles = ["CC-ADMIN"]`))
	checkPlan("Admin access is protected")
	cli.config(t, accessRoleGroup+fmt.Sprintf(accessPeople, `"operators", "viewers"`, `direct_roles = ["project-role"]`)+`
resource "facets_access_person" "invalid" {
  email = "new@example.test"
  groups = ["operators"]
  direct_roles = ["VIEWER"]
}
`)
	checkPlan("Direct roles require no groups")

	for _, name := range []string{"Developer", "developers", "viewers"} {
		mutate(func() { fixture.groups["seeded"] = fixtureGroup("seeded", name) })
		seeded := accessRoleGroup[strings.Index(accessRoleGroup, `resource "facets_access_group"`):]
		seeded = strings.Replace(seeded, `"operators" {`, `"seeded" {`, 1)
		seeded = strings.Replace(seeded, `name = "operators"`, fmt.Sprintf("name = %q", name), 1)
		cli.config(t, config+seeded+`
import {
  to = facets_access_group.seeded
  id = "seeded"
}
`)
		cli.run(t, 0, "apply", "-auto-approve", "-target=facets_access_group.seeded")
		output := cli.run(t, 1, "destroy", "-auto-approve", "-target=facets_access_group.seeded")
		if !strings.Contains(output, "bootstrap groups cannot be deleted") {
			t.Fatalf("expected seeded group deletion to fail\n%s", output)
		}
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.writes != 0 {
		t.Errorf("guarded operations made %d writes", fixture.writes)
	}
}

func TestAccAccessFailedCreate(t *testing.T) {
	fixture := newAccessFixture()
	fixture.unclearPost, fixture.loseGroup = true, true
	cli := newAccessCLI(t, fixture)
	group := accessRoleGroup[strings.Index(accessRoleGroup, `resource "facets_access_group"`):]
	cli.config(t, group)
	cli.run(t, 0, "init")
	if output := cli.run(t, 1, "apply", "-auto-approve"); !strings.Contains(output, "import it") {
		t.Fatalf("existing group was not refused\n%s", output)
	}
	group = strings.Replace(group, `name = "operators"`, `name = "new-group"`, 1)
	cli.config(t, group)
	if output := cli.run(t, 1, "apply", "-auto-approve"); !strings.Contains(output, "could not confirm the group create") {
		t.Fatalf("ambiguous failed create was not reported\n%s", output)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.groupPosts != 1 {
		t.Errorf("expected exactly one attempted POST, got %d", fixture.groupPosts)
	}
}

func TestAccAccessPersonCreateChecksLiveAccess(t *testing.T) {
	for _, tc := range []struct {
		name              string
		groups            []string
		legacy            string
		roles             []string
		wantWrites        int
		wantImport        bool
		customizedDefault bool
	}{
		{name: "existing group access requires import", groups: []string{"group-a", "group-b"}, roles: []string{"VIEWER"}, wantImport: true},
		{name: "existing direct access requires import", roles: []string{"VIEWER"}, wantImport: true},
		{name: "matching access needs no write", groups: []string{"group-a"}, legacy: "group-a", roles: []string{"VIEWER"}},
		{name: "first sign-in without a group", roles: []string{"CC-GUEST"}, wantWrites: 1},
		{name: "first sign-in with no stored roles", wantWrites: 1},
		{name: "first sign-in with the default group", legacy: "default", roles: []string{"CC-GUEST"}, wantWrites: 1},
		{name: "customized default group requires import", legacy: "default", roles: []string{"CC-GUEST"}, customizedDefault: true, wantImport: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newAccessFixture()
			fixture.groups["default"] = map[string]any{"id": "default", "groupName": "DEFAULT_GROUP", "baseRole": "VIEWER"}
			if tc.customizedDefault {
				fixture.groups["default"]["stackNames"] = []string{"different-project"}
			}
			user := fixtureUser("user-a", "member@example.test", tc.groups, tc.roles)
			if tc.legacy != "" {
				user["groupId"] = tc.legacy
			}
			fixture.users["user-a"] = user
			cli := newAccessCLI(t, fixture)
			cli.config(t, `
resource "facets_access_person" "member" {
  email = "member@example.test"
  groups = ["operators"]
}
`)
			cli.run(t, 0, "init")
			if tc.wantImport {
				output := cli.run(t, 1, "apply", "-auto-approve")
				if !strings.Contains(strings.Join(strings.Fields(output), " "), "import the person by user ID") {
					t.Fatalf("expected an import diagnostic\n%s", output)
				}
			} else {
				cli.run(t, 0, "apply", "-auto-approve")
				cli.run(t, 0, "plan", "-detailed-exitcode")
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if fixture.writes != tc.wantWrites {
				t.Errorf("API writes = %d, want %d", fixture.writes, tc.wantWrites)
			}
		})
	}
}
