package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/review"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// omittedPatchFixture is a repository whose base branch moved after the feature
// branch was cut, so only a merge-base diff matches what a host reports.
type omittedPatchFixture struct {
	repo, base, head string
}

func newOmittedPatchFixture(t *testing.T) omittedPatchFixture {
	t.Helper()
	repo := t.TempDir()
	write := func(path, content string) { writeFile(t, filepath.Join(repo, path), content) }
	commit := func(message string) string {
		gitCommandMustSucceed(t, repo, "add", "-A")
		gitCommandMustSucceed(t, repo, "commit", "-m", message)
		return gitCommandMustSucceed(t, repo, "rev-parse", "HEAD")
	}
	gitCommandMustSucceed(t, repo, "init", "-b", "main")
	gitCommandMustSucceed(t, repo, "config", "user.name", "Omitted Patch Fixture")
	gitCommandMustSucceed(t, repo, "config", "user.email", "omitted@example.invalid")
	body := strings.Repeat("shared line\n", 20)
	write("edited.go", "package a\n\nvar value = 1\n")
	write("dir with space/naïve.txt", "before\n")
	write("removed.txt", "gone\n")
	write("moved/old.txt", body+"before\n")
	write("moved/same-old.txt", "never edited\n")
	write("logo.bin", "\x00\x01before")
	write("huge.json", "{}\n")
	if err := os.Symlink("edited.go", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	commit("merge base")
	gitCommandMustSucceed(t, repo, "checkout", "-b", "feature")
	write("edited.go", "package a\n\nvar value = 2\n")
	write("dir with space/naïve.txt", "after\n")
	write("added.py", "print('new')\n")
	write("empty.yaml", "")
	write("logo.bin", "\x00\x01after")
	write("huge.json", strings.Repeat("{\"row\": 1}\n", maxRecoveredPatchBytes/8))
	gitCommandMustSucceed(t, repo, "rm", "-q", "removed.txt")
	gitCommandMustSucceed(t, repo, "mv", "moved/old.txt", "moved/new.txt")
	write("moved/new.txt", body+"after\n")
	gitCommandMustSucceed(t, repo, "mv", "moved/same-old.txt", "moved/same-new.txt")
	if err := os.Remove(filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	write("link", "now a file\n")
	head := commit("feature")
	gitCommandMustSucceed(t, repo, "checkout", "main")
	write("edited.go", "package a\n\nvar value = 1\n\nvar baseOnly = true\n")
	return omittedPatchFixture{repo: repo, base: commit("base moved on"), head: head}
}

func patchlessEntry(path string) string {
	return "diff --git a/" + path + " b/" + path + "\nBinary files a/" + path + " and b/" + path + " differ\n"
}

func patchlessRename(oldPath, path string) string {
	return "diff --git a/" + oldPath + " b/" + path + "\nrename from " + oldPath + "\nrename to " + path + "\n"
}

func fillForTest(t *testing.T, fixture omittedPatchFixture, raw string) (map[string]FilePatch, map[string]string, string) {
	t.Helper()
	parsed, err := parseUnifiedDiff(raw)
	if err != nil {
		t.Fatal(err)
	}
	filled, unrecovered, err := fillOmittedPatches(t.Context(), nil, fixture.repo, t.TempDir(), fixture.base, fixture.head, parsed.Patches)
	if err != nil {
		t.Fatal(err)
	}
	reparsed, err := parseUnifiedDiff(filled)
	if err != nil {
		t.Fatal(err)
	}
	if len(reparsed.Patches) != len(parsed.Patches) {
		t.Fatalf("filled diff has %d entries, want %d", len(reparsed.Patches), len(parsed.Patches))
	}
	patches := make(map[string]FilePatch)
	for i, patch := range reparsed.Patches {
		if patch.Path != parsed.Patches[i].Path || patch.OldPath != parsed.Patches[i].OldPath {
			t.Fatalf("entry %d is %q from %q, want %q from %q", i, patch.Path, patch.OldPath, parsed.Patches[i].Path, parsed.Patches[i].OldPath)
		}
		patches[patch.Path] = patch
	}
	reasons := make(map[string]string)
	for _, patch := range unrecovered {
		reasons[patch.Path] = patch.Reason
	}
	return patches, reasons, filled
}

func TestFillOmittedPatches(t *testing.T) {
	fixture := newOmittedPatchFixture(t)
	hostPatch := "diff --git a/kept.go b/kept.go\n--- a/kept.go\n+++ b/kept.go\n@@ -1 +1 @@\n-host\n+text\n"
	patches, reasons, filled := fillForTest(t, fixture, hostPatch+
		patchlessEntry("edited.go")+patchlessEntry("dir with space/naïve.txt")+patchlessEntry("added.py")+
		patchlessEntry("empty.yaml")+patchlessEntry("logo.bin")+patchlessEntry("huge.json")+patchlessEntry("link")+
		patchlessEntry("not-in-repo.txt")+
		"diff --git a/removed.txt b/removed.txt\n--- a/removed.txt\n+++ /dev/null\n"+
		patchlessRename("moved/old.txt", "moved/new.txt")+patchlessRename("moved/same-old.txt", "moved/same-new.txt"))

	if !strings.HasPrefix(filled, hostPatch) {
		t.Fatal("a patch the host supplied was rewritten")
	}
	for path, want := range map[string]string{
		"edited.go":                "-var value = 1\n+var value = 2\n",
		"dir with space/naïve.txt": "-before\n+after\n",
		"added.py":                 "+print('new')\n",
		"removed.txt":              "-gone\n",
		"moved/new.txt":            "-before\n+after\n",
	} {
		if patch := patches[path]; patch.Binary || len(patch.Hunks) == 0 || !strings.Contains(patch.Patch, want) {
			t.Errorf("%s was not recovered: %+v", path, patch)
		}
	}
	if strings.Contains(filled, "baseOnly") {
		t.Error("diff used the base tip instead of the merge base")
	}
	if !patches["added.py"].Added || !patches["removed.txt"].Deleted {
		t.Error("recovered patches lost their added or deleted status")
	}
	if patch := patches["empty.yaml"]; patch.Binary || !patch.Added {
		t.Errorf("empty added file = %+v, want a non-binary added file", patch)
	}
	if !patches["logo.bin"].Binary {
		t.Error("a real binary file is no longer marked binary")
	}
	if patch := patches["moved/same-new.txt"]; len(patch.Hunks) != 0 || patch.Binary {
		t.Errorf("unedited rename = %+v, want its header only", patch)
	}
	want := map[string]string{
		"huge.json":       "patch is larger than 1048576 bytes",
		"link":            "file type changed",
		"not-in-repo.txt": "no change found in the local checkout",
	}
	if len(reasons) != len(want) {
		t.Errorf("unrecovered = %v, want %v", reasons, want)
	}
	for path, reason := range want {
		if reasons[path] != reason {
			t.Errorf("%s reason = %q, want %q", path, reasons[path], reason)
		}
		if !patches[path].Binary {
			t.Errorf("%s lost the host's header-only entry", path)
		}
	}
}

// repeatReader yields one line over and over without holding the whole text.
type repeatReader struct {
	line   string
	offset int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.line[r.offset]
		r.offset = (r.offset + 1) % len(r.line)
	}
	return len(p), nil
}

func TestReadPatchSectionsBoundsOversizedSections(t *testing.T) {
	const small = "diff --git a/small.go b/small.go\n--- a/small.go\n+++ b/small.go\n@@ -1 +1 @@\n-before\n+after\n"
	const hugeHeader = "diff --git a/dir/huge file.json b/dir/huge file.json\n"
	const hugeBytes = 64 << 20
	for name, line := range map[string]string{
		"many lines":    "+diff --git a/fake b/fake\n",
		"one long line": "+++++++++++++++",
	} {
		t.Run(name, func(t *testing.T) {
			input := io.MultiReader(
				strings.NewReader(hugeHeader+"--- a/dir/huge file.json\n+++ b/dir/huge file.json\n@@ -0,0 +1,9 @@\n"),
				io.LimitReader(&repeatReader{line: line}, hugeBytes), strings.NewReader("\n"+small))
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			sections, err := readPatchSections(input)
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatal(err)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > hugeBytes/4 {
				t.Errorf("reading a %d-byte section allocated %d bytes", hugeBytes, allocated)
			}
			if len(sections) != 2 {
				t.Fatalf("got %d sections, want 2", len(sections))
			}
			if huge := sections[0]; !huge.Oversized || huge.Path != "dir/huge file.json" || huge.Patch != hugeHeader {
				t.Errorf("oversized section = %+v, want only its first line kept", huge)
			}
			if got := sections[1]; got.Oversized || got.Path != "small.go" || got.Patch != small {
				t.Errorf("section after the oversized one = %+v, want it intact", got)
			}
		})
	}
}

func TestReadPatchSectionsCapIsInclusive(t *testing.T) {
	header := "diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -0,0 +1 @@\n+"
	for extra, want := range map[int]bool{0: false, 1: true} {
		diff := header + strings.Repeat("x", maxRecoveredPatchBytes-len(header)-1+extra) + "\n"
		sections, err := readPatchSections(strings.NewReader(diff))
		if err != nil || len(sections) != 1 || sections[0].Oversized != want {
			t.Errorf("%d bytes: got %d sections, err %v, want one with Oversized=%t", len(diff), len(sections), err, want)
		}
	}
}

// The git command returns all of stdout in memory, so patches must not go there.
func TestFillOmittedPatchesKeepsPatchesOffStdout(t *testing.T) {
	fixture := newOmittedPatchFixture(t)
	temp := t.TempDir()
	git := gitCommandOrDefault(nil)
	diffs := 0
	command := func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		out, err := git(ctx, dir, args...)
		if slices.Contains(args, "diff") {
			diffs++
			if len(out) != 0 {
				t.Errorf("git diff returned %d bytes on stdout", len(out))
			}
		}
		return out, err
	}
	parsed, err := parseUnifiedDiff(patchlessEntry("huge.json") + patchlessEntry("edited.go") + patchlessRename("moved/old.txt", "moved/new.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fillOmittedPatches(t.Context(), command, fixture.repo, temp, fixture.base, fixture.head, parsed.Patches); err != nil {
		t.Fatal(err)
	}
	if diffs != 2 {
		t.Errorf("ran %d git diffs, want 2", diffs)
	}
	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Errorf("temporary files left behind: %v, err %v", left, err)
	}
}

func TestFillOmittedPatchesIgnoresGitConfiguration(t *testing.T) {
	fixture := newOmittedPatchFixture(t)
	for key, value := range map[string]string{
		"diff.noprefix": "true", "diff.external": "false", "color.ui": "always", "diff.context": "0", "core.quotePath": "false",
	} {
		gitCommandMustSucceed(t, fixture.repo, "config", key, value)
	}
	patches, reasons, _ := fillForTest(t, fixture, patchlessEntry("edited.go")+patchlessEntry("dir with space/naïve.txt"))
	if len(reasons) != 0 || !strings.Contains(patches["edited.go"].Patch, " package a\n") {
		t.Fatalf("patches = %+v, unrecovered = %v", patches, reasons)
	}
}

func TestFillOmittedPatchesBatchesPaths(t *testing.T) {
	fixture := newOmittedPatchFixture(t)
	var raw strings.Builder
	for range omittedPatchPathBatch {
		raw.WriteString(patchlessEntry("added.py"))
	}
	raw.WriteString(patchlessEntry("edited.go"))
	patches, reasons, _ := fillForTest(t, fixture, raw.String())
	if len(reasons) != 0 || len(patches["edited.go"].Hunks) == 0 {
		t.Fatalf("entry after the first batch was not recovered: %v", reasons)
	}
}

func TestFillOmittedPatchesGitFailures(t *testing.T) {
	patches := []FilePatch{{OldPath: "a.go", Path: "a.go", Patch: patchlessEntry("a.go"), Binary: true}}
	failing := func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("git broke") }
	raw, unrecovered, err := fillOmittedPatches(t.Context(), failing, "", "", "base", "head", patches)
	if err != nil || raw != patches[0].Patch || len(unrecovered) != 1 {
		t.Fatalf("git failure: raw %q unrecovered %v err %v, want the host's entry reported", raw, unrecovered, err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := fillOmittedPatches(canceled, failing, "", "", "base", "head", patches); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v, want context.Canceled", err)
	}
}

func TestOmittedPatchWarning(t *testing.T) {
	if got := omittedPatchWarning(nil); got != "" {
		t.Fatalf("warning with nothing missing = %q", got)
	}
	var many []unrecoveredPatch
	for _, name := range strings.Split("l k j i h g f e d c b a", " ") {
		many = append(many, unrecoveredPatch{Path: name, Reason: "why"})
	}
	got := omittedPatchWarning(many)
	if !strings.Contains(got, `12 changed file(s)`) || !strings.Contains(got, `"a" (why), "b" (why)`) || !strings.HasSuffix(got, "and 2 more") {
		t.Fatalf("warning = %q", got)
	}
}

func TestReviewRecoversOmittedPatches(t *testing.T) {
	const missing = "not-in-repo.txt"
	for _, tc := range []struct {
		name          string
		reconstructed bool
	}{
		{"reconstructed diff is filled", true},
		{"complete host diff is untouched", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, req := dryRunHarness(t)
			raw := patchlessEntry("main.go") + patchlessEntry(missing)
			provider.diff = gitprovider.UnifiedDiff{Raw: raw, Reconstructed: tc.reconstructed}
			adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
			adapter.Queue(fakeLLMResult("selection", selectionJSON("harness:reviewer", "main.go"), 1, 1))
			adapter.Queue(fakeLLMResult("reviewer", coverageOnlyJSON("harness:reviewer", []string{"main.go"}, nil), 1, 1))
			adapter.Queue(fakeLLMResult("rollup", rollupJSON("comment", nil), 1, 1))
			store := openPipelineStore(t)
			defer closeStore(t, store)
			var warnings bytes.Buffer
			result, err := dryRunForTest(t.Context(), Options{
				Provider: provider, Adapter: adapter, Store: store, Warnings: &warnings,
				Layout: statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
				NewRunID: func() string { return "omitted-patches" }, NewSessionRowID: sequence("session"),
				NewFindingID: findingSequence("finding"), NewActionID: actionSequence(), MaxConcurrency: 1,
			}, req)
			if err != nil {
				t.Fatal(err)
			}
			diff, err := os.ReadFile(result.Artifacts.DiffPatch)
			if err != nil {
				t.Fatal(err)
			}
			changedFilesPath, err := result.Artifacts.DossierRawPath("changed-files.json")
			if err != nil {
				t.Fatal(err)
			}
			var files []struct {
				Path      string `json:"path"`
				Binary    bool   `json:"binary"`
				Additions int    `json:"additions"`
			}
			if err := readJSONFile(changedFilesPath, &files); err != nil {
				t.Fatal(err)
			}
			if len(files) != 2 || files[0].Path != "main.go" {
				t.Fatalf("changed files = %+v", files)
			}
			if !tc.reconstructed {
				if string(diff) != raw || !files[0].Binary || strings.Contains(warnings.String(), "omitted the patch") {
					t.Fatalf("host diff was changed: %q files %+v warnings %q", diff, files, warnings.String())
				}
				return
			}
			if !strings.Contains(string(diff), "-var changed = false\n+var changed = true\n") {
				t.Fatalf("reviewer diff lacks the recovered change:\n%s", diff)
			}
			if files[0].Binary || files[0].Additions != 1 {
				t.Fatalf("dossier still describes the omitted patch: %+v", files[0])
			}
			if got := warnings.String(); !strings.Contains(got, "omitted the patch for 1 changed file(s)") || !strings.Contains(got, missing) {
				t.Fatalf("warnings = %q, want only %s named", got, missing)
			}
		})
	}
}

func TestSelectionOnlyReturnsRecoveredPatches(t *testing.T) {
	provider, req := dryRunHarness(t)
	provider.diff = gitprovider.UnifiedDiff{Raw: patchlessEntry("main.go"), Reconstructed: true}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection", selectionJSON("harness:reviewer", "main.go"), 1, 1))
	result, err := selectionOnlyForTest(t.Context(), Options{Provider: provider, Adapter: adapter, Now: fixedNow}, selectionRequestFromReview(req, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if patch := result.ParsedDiff.Patches[0]; patch.Binary || len(patch.Hunks) == 0 {
		t.Fatalf("selection result still carries the omitted patch: %+v", patch)
	}
}

func TestFindingOnRecoveredPatchStaysInRollup(t *testing.T) {
	for _, tc := range []struct {
		name string
		diff gitprovider.UnifiedDiff
		want review.Anchoring
	}{
		{"recovered", gitprovider.UnifiedDiff{Raw: patchlessEntry("main.go"), Reconstructed: true}, review.AnchoringRollupOnly},
		{"served by the host", gitprovider.UnifiedDiff{Raw: smallDiff("main.go"), Reconstructed: true}, review.AnchoringInline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, req := dryRunHarness(t)
			provider.diff = tc.diff
			adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
			adapter.Queue(fakeLLMResult("selection", selectionJSON("harness:reviewer", "main.go"), 1, 1))
			adapter.Queue(fakeLLMResult("reviewer", `{"schema_version":1,"agent_id":"harness:reviewer","inspected_files":["main.go"],"skipped_files":[],"constraints":[],"findings":[{"severity":"major","file_path":"main.go","anchor":{"kind":"line","side":"RIGHT","line":1},"body":"Example finding."}]}`, 1, 1))
			adapter.Queue(fakeLLMResult("rollup", rollupJSON("comment", []string{"finding-1"}), 1, 1))
			store := openPipelineStore(t)
			defer closeStore(t, store)
			result, err := dryRunForTest(t.Context(), Options{
				Provider: provider, Adapter: adapter, Store: store,
				Layout: statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
				NewRunID: func() string { return "recovered-anchor" }, NewSessionRowID: sequence("session"),
				NewFindingID: findingSequence("finding"), NewActionID: actionSequence(), MaxConcurrency: 1,
			}, req)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Plan.AnchoredFindings) != 1 || result.Plan.AnchoredFindings[0].Anchoring != tc.want {
				t.Fatalf("findings = %+v, want one anchored %q", result.Plan.AnchoredFindings, tc.want)
			}
		})
	}
}
