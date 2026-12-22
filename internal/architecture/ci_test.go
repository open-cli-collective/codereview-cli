package architecture_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestPullRequestChecks(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRootFromTest(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On          map[string]any
		Permissions map[string]string
		Jobs        map[string]struct {
			Name        string
			Permissions map[string]string
			Steps       []struct {
				Uses string
				With map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if _, ok := workflow.On["pull_request"]; !ok {
		t.Error("CI must run on pull requests")
	}
	for _, id := range []string{"build", "test", "lint", "pr-title", "identity-check"} {
		job, ok := workflow.Jobs[id]
		if !ok || (job.Name != "" && job.Name != id) {
			t.Errorf("missing required check %q", id)
		}
	}
	checkPermissions := func(scope string, permissions map[string]string) {
		for resource, access := range permissions {
			if access == "write" {
				t.Errorf("%s grants write access to %s in pull request CI", scope, resource)
			}
		}
	}
	checkPermissions("workflow", workflow.Permissions)
	for id, job := range workflow.Jobs {
		checkPermissions(id, job.Permissions)
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "open-cli-collective/.github/actions/go-") && (step.With["go-version-file"] != "go.mod" || step.With["go-version"] != "") {
				t.Errorf("%s must use the Go version from go.mod", id)
			}
		}
	}
}
