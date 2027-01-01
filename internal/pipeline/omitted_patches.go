package pipeline

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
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
	raw, unrecovered, err := fillOmittedPatches(ctx, workbenchDeps(opts).GitCommand, prepared.artifacts.WorkbenchRepoDir, prepared.artifacts.WorkbenchDir, prepared.reviewPR.Base.SHA, prepared.reviewPR.Head.SHA, prepared.parsed.Patches)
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
// tempDir holds git's output while it is read.
func fillOmittedPatches(ctx context.Context, gitCommand func(context.Context, string, ...string) ([]byte, error), repoDir, tempDir, baseSHA, headSHA string, patches []FilePatch) (string, []unrecoveredPatch, error) {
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

	accept := func(index int, section patchSection, patch string) {
		if section.Oversized {
			fail(index, fmt.Sprintf("patch is larger than %d bytes", maxRecoveredPatchBytes))
			return
		}
		replacements[index] = patch
	}

	for start := 0; start < len(samepath); start += omittedPatchPathBatch {
		batch := samepath[start:min(start+omittedPatchPathBatch, len(samepath))]
		args := []string{mergeBase, headSHA, "--"}
		for _, index := range batch {
			args = append(args, patches[index].Path)
		}
		found, err := omittedPatchSections(ctx, command, repoDir, tempDir, args)
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		sections := make(map[string][]patchSection, len(found))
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
				accept(index, found[0], found[0].Patch)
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
			found, err := omittedPatchSections(ctx, command, repoDir, tempDir, []string{mergeBase + ":" + patch.OldPath, headSHA + ":" + patch.Path})
			if ctx.Err() != nil {
				return "", nil, ctx.Err()
			}
			switch {
			case err != nil:
				fail(index, "git diff failed")
			case len(found) != 1:
				fail(index, "file type changed")
			default:
				accept(index, found[0], renameHeader(patch.Patch)+withoutFirstLine(found[0].Patch))
			}
		}
	}
	return joinPatches(patches, replacements), unrecovered, nil
}

// patchSection is one file's part of a git diff. An oversized section keeps only
// its "diff --git" line, which still names the file.
type patchSection struct {
	FilePatch
	Oversized bool
}

// omittedPatchSections runs one git diff and splits it into per-file sections.
// Git writes to a file rather than stdout, because command returns all of stdout
// at once and one batch can hold many patches that are far over the cap.
func omittedPatchSections(ctx context.Context, command func(context.Context, string, ...string) ([]byte, error), repoDir, tempDir string, args []string) (_ []patchSection, err error) {
	output, err := os.CreateTemp(tempDir, "omitted-patches-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, output.Close(), os.Remove(output.Name()))
	}()
	withOutput := make([]string, 0, len(args)+1)
	withOutput = append(withOutput, omittedPatchDiffArgs...)
	withOutput = append(withOutput, "--output="+output.Name())
	withOutput = append(withOutput, args...)
	if _, err := command(ctx, repoDir, withOutput...); err != nil {
		return nil, err
	}
	return readPatchSections(output)
}

// readPatchSections splits a git diff into per-file sections and keeps at most
// maxRecoveredPatchBytes of each. Diff content lines start with a space, "+",
// "-", or "\", so a line starting with "diff --git " always opens a section.
func readPatchSections(diff io.Reader) ([]patchSection, error) {
	var sections []patchSection
	var text bytes.Buffer
	headerLen := 0
	oversized := false
	flush := func() error {
		if text.Len() == 0 {
			return nil
		}
		parsed, err := parseUnifiedDiff(text.String())
		if err != nil {
			return err
		}
		for _, patch := range parsed.Patches {
			sections = append(sections, patchSection{FilePatch: patch, Oversized: oversized})
		}
		text.Reset()
		headerLen = 0
		oversized = false
		return nil
	}

	reader := bufio.NewReaderSize(diff, 64<<10)
	lineStart := true
	for {
		// A line longer than the buffer arrives in pieces.
		piece, err := reader.ReadSlice('\n')
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
		if lineStart && bytes.HasPrefix(piece, []byte("diff --git ")) {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		switch {
		case oversized:
		case text.Len()+len(piece) > maxRecoveredPatchBytes:
			oversized = true
			text.Truncate(headerLen)
		default:
			text.Write(piece)
		}
		lineStart = err == nil
		if lineStart && headerLen == 0 {
			headerLen = text.Len()
		}
		if errors.Is(err, io.EOF) {
			if err := flush(); err != nil {
				return nil, err
			}
			return sections, nil
		}
	}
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
