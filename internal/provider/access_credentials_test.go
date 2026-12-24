package provider

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccAccessFileCredentials(t *testing.T) {
	if os.Getenv("TF_ACC") != "1" {
		t.Skip("set TF_ACC=1 to run the access CLI test")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.json")
	testBinary := filepath.Join(dir, "provider.test")
	// Override the unexported path only in this test binary.
	build := exec.Command("go", "test", "-c", "-o", testBinary, "-ldflags",
		"-X github.com/facets-cloud/terraform-provider-facets/internal/access.credentialsFile="+path)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build test provider: %v\n%s", err, out)
	}

	for _, tc := range []struct {
		name, diagnostic string
		contents         func(string) string
		explicit         bool
	}{
		{name: "file login", contents: func(origin string) string {
			return fmt.Sprintf(`{"url":%q,"username":"runner@example.test","token":"test-access-token"}`, origin+"/")
		}},
		{name: "different origin", diagnostic: "url does not match", contents: func(string) string {
			return `{"url":"https://different.example.test","username":"runner@example.test","token":"test-access-token"}`
		}},
		{name: "different username", diagnostic: "username does not match", contents: func(origin string) string {
			return fmt.Sprintf(`{"url":%q,"username":"different@example.test","token":"test-access-token"}`, origin)
		}},
		{name: "missing file", diagnostic: "file is missing"},
		{name: "bad JSON", diagnostic: "invalid JSON", contents: func(string) string {
			return `{"token":"test-access-token"`
		}},
		{name: "missing token field", diagnostic: "token is missing or empty", contents: func(origin string) string {
			return fmt.Sprintf(`{"url":%q,"username":"runner@example.test"}`, origin)
		}},
		{name: "unexpected field", diagnostic: "unexpected field", contents: func(origin string) string {
			return fmt.Sprintf(`{"url":%q,"username":"runner@example.test","token":"test-access-token","test-access-token":"unexpected"}`, origin)
		}},
		{name: "explicit token", explicit: true, contents: func(string) string {
			return "this file must be ignored"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newAccessFixture()
			cli := newAccessCLIWithBinary(t, fixture, testBinary)
			var origin string
			for _, line := range strings.Split(cli.providerConfig, "\n") {
				if value, ok := strings.CutPrefix(strings.TrimSpace(line), "control_plane_url = "); ok {
					origin = strings.Trim(value, `"`)
				}
			}
			if origin == "" {
				t.Fatal("missing fixture origin")
			}
			if tc.contents != nil {
				if err := os.WriteFile(path, []byte(tc.contents(origin)), 0600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Remove(path); err != nil {
						t.Error(err)
					}
				})
			}
			if !tc.explicit {
				cli.providerConfig = strings.Replace(cli.providerConfig, `control_plane_token = "test-access-token"`, "", 1)
			}
			cli.config(t, `
resource "facets_actions" "example" {
  name                 = "Example"
  facets_resource_name = "example"
  facets_environment   = { unique_name = "example" }
  facets_resource      = { kind = "example" }
  steps = [{
    name = "example"
    image = "example"
    script = "echo example"
  }]
}
`)
			cli.run(t, 0, "init")
			cli.run(t, 0, "plan")
			cli.config(t, reviewPerson)
			if tc.diagnostic != "" {
				output := cli.run(t, 1, "plan", "-out=file.tfplan")
				if !strings.Contains(output, "credentials.json") || !strings.Contains(output, tc.diagnostic) {
					t.Fatalf("expected credential file diagnostic, got\n%s", output)
				}
				fixture.mu.Lock()
				defer fixture.mu.Unlock()
				if fixture.requests != 0 {
					t.Errorf("credential failure made %d requests", fixture.requests)
				}
				return
			}
			cli.run(t, 0, "plan", "-out=file.tfplan")
			if !tc.explicit {
				show := exec.Command(cli.executable, "show", "-json", "file.tfplan")
				show.Dir, show.Env = cli.dir, cli.env
				plan, err := show.Output()
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(plan), "test-access-token") {
					t.Fatal("token in saved plan")
				}
			}
			cli.run(t, 0, "apply", "file.tfplan")
			state, err := os.ReadFile(filepath.Join(cli.dir, "terraform.tfstate"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(state), "test-access-token") {
				t.Fatal("token in state")
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if fixture.writes != 1 {
				t.Errorf("expected one authenticated binding write, got %d", fixture.writes)
			}
		})
	}
}
