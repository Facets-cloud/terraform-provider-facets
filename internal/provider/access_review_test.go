package provider

import (
	"os/exec"
	"strings"
	"testing"
)

const reviewPerson = `
resource "facets_access_person" "member" {
  email = "member@example.test"
  groups = ["operators"]
}
import {
  to = facets_access_person.member
  id = "user-a"
}
`

func TestAccAccessPersonSavedPlanDrift(t *testing.T) {
	for _, field := range []string{"groupIds", "roles"} {
		t.Run(field, func(t *testing.T) {
			fixture := newAccessFixture()
			fixture.users["user-a"]["groupIds"] = []string{"group-a"}
			fixture.groups["auditors"] = fixtureGroup("auditors", "auditors")
			cli := newAccessCLI(t, fixture)
			cli.config(t, reviewPerson)
			cli.run(t, 0, "init")
			cli.run(t, 0, "apply", "-auto-approve")
			cli.config(t, strings.Replace(reviewPerson, `["operators"]`, `["operators", "viewers"]`, 1))
			cli.run(t, 0, "plan", "-out=review.tfplan")
			fixture.mu.Lock()
			if field == "groupIds" {
				fixture.users["user-a"][field] = []string{"group-a", "auditors"}
			} else {
				fixture.users["user-a"][field] = []string{"project-role"}
			}
			fixture.mu.Unlock()
			out := cli.run(t, 1, "apply", "review.tfplan")
			if !strings.Contains(out, "access changed since the plan") {
				t.Fatalf("expected drift refusal\n%s", out)
			}
			assertNoAccessWrites(t, fixture)
		})
	}
}

func TestAccAccessPersonSavedPlanEndpoint(t *testing.T) {
	planFixture := newAccessFixture()
	applyFixture := newAccessFixture()
	applyFixture.users["user-a"] = fixtureUser("user-a", "member@example.test", nil, []string{"CC-GUEST"})
	cli := newAccessCLI(t, planFixture)
	other := newAccessCLI(t, applyFixture)

	endpointLine := func(config string) string {
		for _, line := range strings.Split(config, "\n") {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "control_plane_url = ") {
				return line
			}
		}
		t.Fatal("test endpoint not present")
		return ""
	}
	planEndpoint := endpointLine(cli.providerConfig)
	applyEndpoint := endpointLine(other.providerConfig)
	cli.providerConfig = strings.Replace(cli.providerConfig, planEndpoint, "control_plane_url = var.endpoint", 1)
	cli.providerConfig = strings.Replace(cli.providerConfig, `control_plane_token = "test-access-token"`, "control_plane_token = var.token", 1) + `
variable "endpoint" {
  type = string
  ephemeral = true
}
variable "token" {
  type = string
  sensitive = true
  ephemeral = true
}
`
	cli.env = append(cli.env, "TF_VAR_token=test-access-token")
	cli.config(t, strings.Split(reviewPerson, "import {")[0])
	cli.run(t, 0, "init")
	asVariable := func(line string) string {
		return "-var=endpoint=" + strings.Trim(strings.TrimPrefix(line, "control_plane_url = "), `"`)
	}
	cli.run(t, 0, "plan", asVariable(planEndpoint), "-out=review.tfplan")
	show := exec.Command(cli.executable, "show", "-json", "review.tfplan")
	show.Dir, show.Env = cli.dir, cli.env
	saved, err := show.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "test-access-token") {
		t.Fatal("the ephemeral token was stored in the saved plan")
	}
	cli.run(t, 1, "apply", asVariable(applyEndpoint), "review.tfplan")
	planFixture.mu.Lock()
	defer planFixture.mu.Unlock()
	applyFixture.mu.Lock()
	defer applyFixture.mu.Unlock()
	if planFixture.writes != 0 || applyFixture.writes != 0 || applyFixture.listReads != 0 {
		t.Fatalf("unexpected write counts: plan endpoint %d, apply endpoint %d", planFixture.writes, applyFixture.writes)
	}
}

func TestAccAccessPersonPendingPlanSkipsInventory(t *testing.T) {
	fixture := newAccessFixture()
	cli := newAccessCLI(t, fixture)
	cli.config(t, strings.Replace(strings.Split(reviewPerson, "import {")[0], "member@example.test", "pending@example.test", 1))
	cli.run(t, 0, "init")
	cli.run(t, 0, "apply", "-auto-approve")
	fixture.mu.Lock()
	fixture.listReads = 0
	fixture.writes = 0
	fixture.mu.Unlock()
	out := cli.run(t, 2, "plan", "-detailed-exitcode")
	if !strings.Contains(out, "pending") || !strings.Contains(out, "updated in-place") {
		t.Fatalf("expected pending update\n%s", out)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.listReads != 0 || fixture.writes != 0 {
		t.Fatalf("expected zero inventory GETs and zero explicit writes, got %d and %d", fixture.listReads, fixture.writes)
	}
}

func assertNoAccessWrites(t *testing.T, fixture *accessFixture) {
	t.Helper()
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.writes != 0 {
		t.Errorf("expected zero API writes, got %d", fixture.writes)
	}
}

func TestAccAccessAdminWriteGuards(t *testing.T) {
	fixture := newAccessFixture()
	cli := newAccessCLI(t, fixture)
	group := accessRoleGroup[strings.Index(accessRoleGroup, `resource "facets_access_group"`):]
	cli.config(t, strings.Replace(group, `base_role = "VIEWER"`, `base_role = "CC-ADMIN"`, 1))
	cli.run(t, 0, "init")
	cli.run(t, 1, "plan")
	role := accessRoleGroup[:strings.Index(accessRoleGroup, `resource "facets_access_group"`)]
	cli.config(t, strings.Replace(role, `["READ"]`, `["READ", "USER_WRITE"]`, 1))
	cli.run(t, 1, "plan")

	fixture.mu.Lock()
	fixture.groups["group-a"]["baseRole"] = "CC-ADMIN"
	fixture.role["entities"] = []map[string]string{{"key": "READ"}, {"key": "USER_WRITE"}}
	fixture.mu.Unlock()
	config := strings.Replace(accessRoleGroup, `["READ"]`, `["READ", "USER_WRITE"]`, 1)
	config = strings.Replace(config, `base_role = "VIEWER"`, `base_role = "CC-ADMIN"`, 1)
	imports := accessImports[:strings.Index(accessImports, `import {
  to = facets_access_person`)]
	cli.config(t, config+imports)
	cli.run(t, 0, "apply", "-auto-approve")
	cli.run(t, 0, "plan", "-detailed-exitcode")
	cli.run(t, 1, "plan", "-destroy", "-target=facets_access_group.operators")
	cli.run(t, 1, "plan", "-destroy", "-target=facets_access_role.project")
	cli.config(t, accessRoleGroup)
	cli.run(t, 1, "plan", "-target=facets_access_group.operators")
	cli.run(t, 1, "plan", "-target=facets_access_role.project")
	assertNoAccessWrites(t, fixture)
}

func TestAccAccessPersonAdminAndDirectRoleGuards(t *testing.T) {
	fixture := newAccessFixture()
	fixture.users["user-a"]["roles"] = []string{"USER_ADMIN"}
	fixture.users["user-a"]["groupIds"] = []string{"group-a"}
	cli := newAccessCLI(t, fixture)
	cli.config(t, reviewPerson)
	cli.run(t, 0, "init")
	cli.run(t, 1, "plan")
	fixture.mu.Lock()
	fixture.users["user-a"]["roles"] = []string{"CC-ADMIN"}
	fixture.mu.Unlock()
	cli.run(t, 0, "apply", "-auto-approve")
	cli.config(t, strings.Replace(reviewPerson, `["operators"]`, "[]", 1))
	cli.run(t, 1, "plan")
	cli.config(t, strings.Replace(reviewPerson, `["operators"]`, `[]
  direct_roles = ["USER_ADMIN"]`, 1))
	cli.run(t, 1, "plan")
	fixture.mu.Lock()
	fixture.users["user-a"]["roles"] = []string{"VIEWER"}
	fixture.mu.Unlock()
	cli.config(t, strings.Replace(reviewPerson, `["operators"]`, `[]
  direct_roles = ["viewre"]`, 1))
	out := cli.run(t, 1, "apply", "-auto-approve")
	if !strings.Contains(out, "role catalog") {
		t.Fatalf("expected catalog validation\n%s", out)
	}
	assertNoAccessWrites(t, fixture)
}

func TestAccAccessGroupRenameGuards(t *testing.T) {
	fixture := newAccessFixture()
	cli := newAccessCLI(t, fixture)
	group := accessRoleGroup[strings.Index(accessRoleGroup, `resource "facets_access_group"`):]
	importGroup := `
import {
  to = facets_access_group.operators
  id = "group-b"
}
`
	cli.config(t, strings.Replace(group, `name = "operators"`, `name = "viewers"`, 1)+importGroup)
	cli.run(t, 0, "init")
	cli.run(t, 0, "apply", "-auto-approve")
	cli.config(t, strings.Replace(group, `name = "operators"`, `name = "readers"`, 1))
	cli.run(t, 1, "apply", "-auto-approve")
	fixture.mu.Lock()
	fixture.groups["group-b"]["groupName"] = "auditors"
	fixture.mu.Unlock()
	cli.config(t, strings.Replace(group, `name = "operators"`, `name = "Operators"`, 1))
	cli.run(t, 1, "apply", "-auto-approve")
	assertNoAccessWrites(t, fixture)
}
