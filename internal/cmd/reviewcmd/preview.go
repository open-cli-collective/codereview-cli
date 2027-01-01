package reviewcmd

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/open-cli-collective/cli-common/profile/profilecmd"
	"github.com/spf13/cobra"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/view"
)

// RegisterPreview attaches a replay-only command with no review runtime.
func RegisterPreview(rootCmd *cobra.Command, opts *root.Options) {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "preview <report.json|->",
		Short: "Explain a saved review decision offline",
		Long: "Read JSON from review --dry-run or preflight, or a recorded approval gate. " +
			"Use - to read stdin. No account, model, hooks, or network access are required.",
		Args: exitcode.ExactArgs(1, "preview requires a JSON report path or -"),
		RunE: func(_ *cobra.Command, args []string) error {
			reader := opts.Stdin
			if args[0] != "-" {
				// #nosec G304 -- the only file read is the explicit command argument.
				file, err := os.Open(args[0])
				if err != nil {
					return fmt.Errorf("open review report: %w", err)
				}
				defer file.Close()
				reader = file
			}
			const limit = 16 << 20
			data, err := io.ReadAll(io.LimitReader(reader, limit+1))
			if err != nil {
				return fmt.Errorf("read review report: %w", err)
			}
			if len(data) > limit {
				return exitcode.Usage(errors.New("preview requires a report of at most 16 MiB"))
			}
			p, err := view.DecodePreview(data)
			if err != nil {
				return exitcode.Usage(fmt.Errorf("preview: %w", err))
			}
			if err := view.Render(opts.Stdout, asJSON, p, func(w io.Writer) error { return view.RenderPreviewText(w, p) }); err != nil {
				return err
			}
			if p.SourceOutcome == "incomplete" {
				return exitcode.With(exitcode.Failure, errors.New("recorded preflight was incomplete"))
			}
			if p.FailOnTriggered {
				return exitcode.With(exitcode.Failure, errors.New("recorded --fail-on threshold reached"))
			}
			return nil
		},
	}
	root.AddJSONFlag(cmd, &asJSON)
	rootCmd.AddCommand(profilecmd.NoProfile(cmd))
}
