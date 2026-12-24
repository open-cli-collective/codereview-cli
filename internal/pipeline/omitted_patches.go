package pipeline

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/dossier"
)

const (
	// maxRecoveredPatchBytes bounds one recovered patch, so a huge fixture or
	// data file cannot dominate the diff every reviewer reads.
	maxRecoveredPatchBytes = 1 << 20
	// omittedPatchPathBatch keeps one git invocation inside the Windows
	// command-line limit.
	omittedPatchPathBatch = 50
	// maxOmittedPatchWarningPaths bounds the paths one warning lists.
	maxOmittedPatchWarningPaths = 10
)

// omittedPatchDiffArgs pins the output format against repository and user git
// configuration, because parseUnifiedDiff reads it. Renames stay off so that
// each path gets its own section; renamed files are compared blob to blob.
var omittedPatchDiffArgs = []string{
	"--literal-pathspecs", "-c", "core.quotePath=true", "diff",
	"--no-color", "--no-ext-diff", "--no-textconv", "--no-renames",
	"--src-prefix=a/", "--dst-prefix=b/", "--unified=3", "--submodule=short",
}

// unrecoveredPatch is a changed file whose patch is still missing, and why.
type unrecoveredPatch struct {
	Path   string
	Reason string
}

// recoverOmittedPatches fills in patches the host left out of a reconstructed
// diff, using the pinned workbench checkout. A file it cannot recover keeps the
// host's header-only entry and is named in a warning. It must run after the
// workbench is prepared and before anything reads the prepared patches.
func recoverOmittedPatches(ctx context.Context, opts Options, prepared *preparedSelectionContext) error {
	if !prepared.reconstructed {
		return nil
	}
	raw, unrecovered, err := fillOmittedPatches(ctx, workbenchDeps(opts).GitCommand, prepared.artifacts.WorkbenchRepoDir, prepared.reviewPR.Base.SHA, prepared.reviewPR.Head.SHA, prepared.parsed.Patches)
	if err != nil {
		return err
	}
	opts.emitWarning(omittedPatchWarning(unrecovered))
	parsed, err := parseUnifiedDiff(raw)
	if err != nil {
		return err
	}
	// Filling replaces entries one for one, so indexes still line up.
	for i, patch := range prepared.parsed.Patches {
		if len(patch.Hunks) == 0 && len(parsed.Patches[i].Hunks) > 0 {
			parsed.PlanDiff.Files[i].HostPatchOmitted = true
		}
	}
	prepared.rawDiff = raw
	prepared.parsed = parsed
	return dossier.WriteChangedFiles(prepared.artifacts, dossierChangedFiles(parsed.Patches))
}

// fillOmittedPatches returns the unified diff for patches with every entry that
// has no hunks replaced by what git reports for that file between the merge base
// and head, which is the range hosts diff. Git's answer also settles whether an
// entry really is binary, empty, or a mode change. Git failures leave entries
// unrecovered instead of failing the review; only a canceled context is an error.
func fillOmittedPatches(ctx context.Context, gitCommand func(context.Context, string, ...string) ([]byte, error), repoDir, baseSHA, headSHA string, patches []FilePatch) (string, []unrecoveredPatch, error) {
	command := gitCommandOrDefault(gitCommand)
	replacements := make(map[int]string)
	var unrecovered []unrecoveredPatch
	fail := func(index int, reason string) {
		unrecovered = append(unrecovered, unrecoveredPatch{Path: patches[index].Path, Reason: reason})
	}

	var samepath, renamed []int
	for i, patch := range patches {
		switch {
		case len(patch.Hunks) > 0:
		case patch.OldPath != patch.Path:
			renamed = append(renamed, i)
		default:
			samepath = append(samepath, i)
		}
	}
	if len(samepath)+len(renamed) == 0 {
		return joinPatches(patches, nil), nil, nil
	}

	mergeBaseOutput, err := command(ctx, repoDir, "merge-base", baseSHA, headSHA)
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	mergeBase := strings.TrimSpace(string(mergeBaseOutput))
	if err != nil || !fullCommitOID(mergeBase) {
		for _, index := range append(samepath, renamed...) {
			fail(index, "no merge base in the local checkout")
		}
		return joinPatches(patches, nil), unrecovered, nil
	}

	accept := func(index int, patch string) {
		if len(patch) > maxRecoveredPatchBytes {
			fail(index, fmt.Sprintf("patch is larger than %d bytes", maxRecoveredPatchBytes))
			return
		}
		replacements[index] = patch
	}

	for start := 0; start < len(samepath); start += omittedPatchPathBatch {
		batch := samepath[start:min(start+omittedPatchPathBatch, len(samepath))]
		args := append(append([]string(nil), omittedPatchDiffArgs...), mergeBase, headSHA, "--")
		for _, index := range batch {
			args = append(args, patches[index].Path)
		}
		found, err := omittedPatchSections(ctx, command, repoDir, args)
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		sections := make(map[string][]FilePatch, len(found))
		for _, section := range found {
			sections[section.Path] = append(sections[section.Path], section)
		}
		for _, index := range batch {
			found := sections[patches[index].Path]
			switch {
			case err != nil:
				fail(index, "git diff failed")
			case len(found) == 0:
				fail(index, "no change found in the local checkout")
			case len(found) > 1:
				// Git splits a type change, such as a symlink becoming a file, into a
				// deletion and an addition. Using both would mark the path deleted and
				// drop it from reviewer coverage.
				fail(index, "file type changed")
			default:
				accept(index, found[0].Patch)
			}
		}
	}

	if len(renamed) > 0 {
		base, baseErr := omittedPatchTree(ctx, command, repoDir, mergeBase)
		head, headErr := omittedPatchTree(ctx, command, repoDir, headSHA)
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		for _, index := range renamed {
			patch := patches[index]
			oldEntry, oldExists := base[patch.OldPath]
			newEntry, newExists := head[patch.Path]
			switch {
			case baseErr != nil || headErr != nil:
				fail(index, "git ls-tree failed")
				continue
			case !oldExists || !newExists:
				fail(index, "file not found in the local checkout")
				continue
			case oldEntry.OID == newEntry.OID:
				// The rename metadata already describes the whole change.
				continue
			}
			args := append(append([]string(nil), omittedPatchDiffArgs...), mergeBase+":"+patch.OldPath, headSHA+":"+patch.Path)
			found, err := omittedPatchSections(ctx, command, repoDir, args)
			if ctx.Err() != nil {
				return "", nil, ctx.Err()
			}
			switch {
			case err != nil:
				fail(index, "git diff failed")
			case len(found) != 1:
				fail(index, "file type changed")
			default:
				accept(index, renameHeader(patch.Patch)+withoutFirstLine(found[0].Patch))
			}
		}
	}
	return joinPatches(patches, replacements), unrecovered, nil
}

// omittedPatchSections runs one git diff and splits it into per-file sections.
func omittedPatchSections(ctx context.Context, command func(context.Context, string, ...string) ([]byte, error), repoDir string, args []string) ([]FilePatch, error) {
	out, err := command(ctx, repoDir, args...)
	if err != nil {
		return nil, err
	}
	parsed, err := parseUnifiedDiff(string(out))
	return parsed.Patches, err
}

func omittedPatchTree(ctx context.Context, command func(context.Context, string, ...string) ([]byte, error), repoDir, sha string) (map[string]treeEntry, error) {
	out, err := command(ctx, repoDir, "ls-tree", "-r", "-z", "--full-tree", sha)
	if err != nil {
		return nil, err
	}
	return parseTreeInventory(out)
}

// renameHeader keeps the host's header lines, which carry the rename that a
// blob-to-blob diff does not state.
func renameHeader(patch string) string {
	var header strings.Builder
	for _, line := range splitLines(patch) {
		if !strings.HasPrefix(line, "Binary files ") {
			header.WriteString(line)
		}
	}
	return header.String()
}

func withoutFirstLine(patch string) string {
	_, rest, _ := strings.Cut(patch, "\n")
	return rest
}

func joinPatches(patches []FilePatch, replacements map[int]string) string {
	var raw strings.Builder
	for i, patch := range patches {
		text, ok := replacements[i]
		if !ok {
			text = patch.Patch
		}
		raw.WriteString(text)
		if text != "" && !strings.HasSuffix(text, "\n") {
			raw.WriteByte('\n')
		}
	}
	return raw.String()
}

// omittedPatchWarning names the files reviewers will see without their changes.
func omittedPatchWarning(unrecovered []unrecoveredPatch) string {
	if len(unrecovered) == 0 {
		return ""
	}
	sorted := append([]unrecoveredPatch(nil), unrecovered...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	listed := make([]string, 0, maxOmittedPatchWarningPaths)
	for _, patch := range sorted[:min(len(sorted), maxOmittedPatchWarningPaths)] {
		listed = append(listed, fmt.Sprintf("%q (%s)", patch.Path, patch.Reason))
	}
	more := ""
	if extra := len(sorted) - len(listed); extra > 0 {
		more = fmt.Sprintf(" and %d more", extra)
	}
	return fmt.Sprintf("warning: the host omitted the patch for %d changed file(s) and cr could not recover it, so reviewers do not see what changed in them: %s%s", len(sorted), strings.Join(listed, ", "), more)
}
