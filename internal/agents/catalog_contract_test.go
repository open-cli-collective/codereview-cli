package agents

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/review"
)

func TestRepositoryReviewersLoadStrictly(t *testing.T) {
	// The remote loader can skip malformed definitions. Catch those before merge.
	catalog, err := Load(context.Background(), LoadOptions{ProfileDirs: []string{"../../.codereview/agents"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range catalog.Agents {
		if strings.TrimSpace(a.Prompt) == "" {
			t.Errorf("%s has an empty prompt", a.ID)
		}
	}
	a, ok := catalog.Find("catalog:starter-agents")
	if !ok || !a.RequiredOnMatch {
		t.Fatal("starter catalog changes must get catalog review")
	}
	globs, err := CompileFileGlobs(a.FileGlobs)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"starter-agents/README.md", "starter-agents/go/index.yaml", "starter-agents/go/implementation-tests/prompt.md"} {
		if !globs.Matches(path) {
			t.Errorf("%s misses %s", a.ID, path)
		}
	}
	if globs.Matches("cmd/cr/main.go") {
		t.Errorf("%s matches unrelated Go changes", a.ID)
	}
}

func TestStarterPromptContracts(t *testing.T) {
	catalog, err := Load(context.Background(), LoadOptions{ProfileDirs: []string{starterCatalogDir}})
	if err != nil {
		t.Fatal(err)
	}
	var sharedBar, source string
	for _, a := range catalog.Agents {
		sections := map[string]string{}
		for _, part := range strings.Split(a.Prompt, "\n## ")[1:] {
			title, body, _ := strings.Cut(part, "\n")
			if _, exists := sections[title]; exists {
				t.Errorf("%s repeats %q", a.ID, title)
			}
			sections[title] = strings.TrimSpace(body)
		}
		for _, section := range []string{"Review bar", "What not to report", "Severity", "Finding format"} {
			if sections[section] == "" {
				t.Errorf("%s missing %q", a.ID, section)
			}
		}
		if source == "" {
			sharedBar, source = sections["Review bar"], a.ID
		}
		if sections["Review bar"] != sharedBar {
			t.Errorf("%s and %s disagree on the review bar", source, a.ID)
		}
		var levels []review.Severity
		for line := range strings.SplitSeq(sections["Severity"], "\n") {
			if label, ok := strings.CutPrefix(line, "- `"); ok {
				name, _, _ := strings.Cut(label, "`")
				levels = append(levels, review.Severity(name))
			}
		}
		if !slices.Equal(levels, review.SeverityOrder()) {
			t.Errorf("%s severity scale %v, want %v", a.ID, levels, review.SeverityOrder())
		}
	}
}
