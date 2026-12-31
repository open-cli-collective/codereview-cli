package root

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/open-cli-collective/cli-common/profile"
	"github.com/open-cli-collective/cli-common/profile/profilecmd"
	"github.com/spf13/cobra"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/cmderr"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/prref"
)

// Bin is the binary's name in profile messages.
const Bin = "cr"

const createsProfileAnnotation = "cr/creates-profile"

// CreatesProfile marks cmd as able to create the profile --profile names, so
// the guard accepts a valid name that is not configured yet. Returns cmd.
func CreatesProfile(cmd *cobra.Command) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[createsProfileAnnotation] = "true"
	return cmd
}

// ResolveConfigPath returns the config path the command uses.
func (o *Options) ResolveConfigPath() (string, error) {
	if o != nil && o.ConfigPath != "" {
		return o.ConfigPath, nil
	}
	return config.Path()
}

// requireProfile refuses a command that touches an account without a
// configured --profile, before the command does anything. It reads config.yml
// only, never a credential.
func requireProfile(cmd *cobra.Command, args []string, opts *Options) error {
	// cr's command groups do nothing but print their help.
	if cmd.HasSubCommands() {
		return nil
	}
	var index config.ProfileIndex
	given := profilecmd.Given(cmd)
	_, err := profilecmd.Check(cmd, profilecmd.Options{
		Bin: Bin,
		Configured: func() ([]string, error) {
			path, err := opts.ResolveConfigPath()
			if err != nil {
				return nil, exitcode.AuthConfig(err)
			}
			index, err = config.LoadProfileIndex(path)
			if err != nil {
				return nil, cmderr.Config(err)
			}
			if given != "" && cmd.Annotations[createsProfileAnnotation] != "" {
				return append(slices.Clone(index.Names), given), nil
			}
			return index.Names, nil
		},
	})
	var usage *profile.UsageError
	if !errors.As(err, &usage) {
		return err
	}
	if given == "" {
		return withMappedProfile(usage, index.Routes, args)
	}
	if slices.Contains(index.Names, given) {
		// Configured before names were checked: nothing but a rename is needed.
		return &profile.UsageError{
			Msg:    usage.Msg,
			Remedy: fmt.Sprintf("rename it with `%s profiles rename %q <name>`; its credentials keep their names", Bin, given),
		}
	}
	return err
}

// RecheckProfile fails when the --profile that the guard accepted is gone. A
// command calls it after waiting for its profile lock: a rename or removal may
// have finished meanwhile.
func RecheckProfile(opts *Options) error {
	path, err := opts.ResolveConfigPath()
	if err != nil {
		return exitcode.AuthConfig(err)
	}
	index, err := config.LoadProfileIndex(path)
	if err != nil {
		return cmderr.Config(err)
	}
	if slices.Contains(index.Names, opts.Profile) {
		return nil
	}
	err = profile.Unknown(opts.Profile, index.Names, Bin)
	var usage *profile.UsageError
	if len(index.Names) > 0 && errors.As(err, &usage) {
		// Not profiles add: that would make a new profile with the old name.
		usage.Remedy = "it was renamed or removed while this command was starting; pass the new name, or another profile, to --profile"
	}
	return err
}

// withMappedProfile tells a caller that relied on repository routing that
// repository_profiles no longer selects a profile, and which one it names.
func withMappedProfile(usage *profile.UsageError, routes []config.RepositoryProfile, args []string) error {
	for _, arg := range args {
		ref, _, err := prref.ParsePullURL(arg)
		if err != nil {
			continue
		}
		names := config.MappedProfileNames(routes, config.RepositoryTarget{Host: ref.Host, Namespace: ref.Owner, Repo: ref.Repo})
		if len(names) == 0 {
			break
		}
		return &profile.UsageError{
			Msg: fmt.Sprintf("%s; repository_profiles maps %s/%s/%s to %s but no longer selects a profile",
				usage.Msg, ref.Host, ref.Owner, ref.Repo, strings.Join(names, ", ")),
			Remedy: usage.Remedy,
		}
	}
	return usage
}

// NoteMappedProfile writes a note when repository_profiles maps target to
// profiles other than the one given. --profile always wins.
func NoteMappedProfile(opts *Options, cfg config.File, profileName string, target config.RepositoryTarget) {
	names := config.MappedProfileNames(cfg.RepositoryProfiles, target)
	if len(names) == 0 || slices.Contains(names, profileName) || opts.Quiet {
		return
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	fmt.Fprintf(stderr, "note: repository_profiles maps %s/%s/%s to %s; acting as %s, named by --profile\n",
		target.Host, target.Namespace, target.Repo, strings.Join(names, ", "), profileName)
}
