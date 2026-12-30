package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccAccessPersonPinsDestination(t *testing.T) {
	for _, mode := range []string{"create", "update"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newAccessFixture()
			cli := newAccessCLI(t, fixture)
			if mode == "update" {
				fixture.users["user-a"]["groupIds"] = []string{"group-a"}
				cli.config(t, reviewPerson)
				cli.run(t, 0, "init")
				cli.run(t, 0, "apply", "-auto-approve")
			} else {
				fixture.users["user-a"] = fixtureUser("user-a", "member@example.test", nil, []string{"CC-GUEST"})
				cli.config(t, strings.Split(reviewPerson, "import {")[0])
				cli.run(t, 0, "init")
			}
			person := strings.Split(reviewPerson, "import {")[0]
			cli.config(t, strings.Replace(person, `["operators"]`, `["operators", "viewers"]`, 1))
			cli.run(t, 0, "plan", "-out=review.tfplan")
			fixture.mu.Lock()
			fixture.groups["group-b"]["groupName"] = "old-viewers"
			fixture.groups["replacement"] = fixtureGroup("replacement", "viewers")
			fixture.mu.Unlock()
			output := cli.run(t, 1, "apply", "review.tfplan")
			if !strings.Contains(strings.Join(strings.Fields(output), " "), "review a new plan") {
				t.Fatalf("missing destination change diagnostic\n%s", output)
			}
			assertNoAccessWrites(t, fixture)
		})
	}
}

func TestAccAccessPersonGroupCreatedInSameRun(t *testing.T) {
	fixture := newAccessFixture()
	fixture.users["user-a"] = fixtureUser("user-a", "member@example.test", nil, []string{"CC-GUEST"})
	cli := newAccessCLI(t, fixture)
	group := accessRoleGroup[strings.Index(accessRoleGroup, `resource "facets_access_group"`):]
	group = strings.Replace(group, `name = "operators"`, `name = "first-run"`, 1)
	person := strings.Replace(strings.Split(reviewPerson, "import {")[0], `["operators"]`, `["operators", facets_access_group.operators.name]`, 1)
	cli.config(t, group+person)
	cli.run(t, 0, "init")
	cli.run(t, 0, "plan", "-out=group-and-person.tfplan")
	cli.run(t, 0, "apply", "group-and-person.tfplan")

	// Restore the old endpoint-only value to verify a person from rc.2 still has an empty plan.
	path := filepath.Join(cli.dir, "terraform.tfstate")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range state["resources"].([]any) {
		resource := item.(map[string]any)
		if resource["type"] != "facets_access_person" {
			continue
		}
		attributes := resource["instances"].([]any)[0].(map[string]any)["attributes"].(map[string]any)
		if attributes["create_context"] == "" || attributes["reviewed_groups"] == nil {
			t.Fatal("missing person review fingerprints")
		}
		delete(attributes, "reviewed_groups")
		found = true
		break
	}
	if !found {
		t.Fatal("person resource missing from state")
	}
	raw, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cli.run(t, 0, "plan", "-detailed-exitcode")
}

func TestAccAccessPersonReadbackFailure(t *testing.T) {
	fixture := newAccessFixture()
	fixture.users["user-a"] = fixtureUser("user-a", "member@example.test", nil, []string{"CC-GUEST"})
	fixture.failPersonReadback = true
	cli := newAccessCLI(t, fixture)
	cli.config(t, strings.Split(reviewPerson, "import {")[0])
	cli.run(t, 0, "init")
	output := cli.run(t, 1, "apply", "-auto-approve")
	if !strings.Contains(output, "access may already be stored") || !strings.Contains(output, "before retrying") {
		t.Fatalf("missing successful-write readback warning\n%s", output)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.writes != 1 {
		t.Errorf("expected one write, got %d", fixture.writes)
	}
}
