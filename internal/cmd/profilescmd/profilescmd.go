// Package profilescmd wires the `cr profiles` command surface.
package profilescmd

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/open-cli-collective/cli-common/profile"
	"github.com/open-cli-collective/cli-common/profile/profilecmd"
	"github.com/spf13/cobra"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/cmderr"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/configedit"
	"github.com/open-cli-collective/codereview-cli/internal/credentials"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/modelcatalog"
)

// AddFunc configures a new profile with the defaults of `cr init` and the root
// flags given to rootCmd.
type AddFunc func(rootCmd *cobra.Command, opts *root.Options, name string) error

// Register returns the registration of the shared profiles command.
func Register(add AddFunc) root.RegisterFunc {
	return func(rootCmd *cobra.Command, opts *root.Options) {
		register(rootCmd, opts, add)
	}
}

func register(rootCmd *cobra.Command, opts *root.Options, add AddFunc) {
	cmd := profilecmd.Attach(rootCmd, root.Bin, &host{opts: opts, root: rootCmd, add: add})
	for _, sub := range cmd.Commands() {
		check := sub.Args
		sub.Args = func(cmd *cobra.Command, args []string) error {
			if err := check(cmd, args); err != nil {
				return exitcode.Usage(err)
			}
			return nil
		}
	}
}

// host manages the profiles of config.yml. A cr profile is a composition that
// names its credentials explicitly, so renaming one never moves a credential.
type host struct {
	opts *root.Options
	root *cobra.Command
	add  AddFunc
}

// List returns the configured profile names. It reads no credential.
func (h *host) List() ([]string, error) {
	path, err := h.opts.ResolveConfigPath()
	if err != nil {
		return nil, exitcode.AuthConfig(err)
	}
	index, err := config.LoadProfileIndex(path)
	if err != nil {
		return nil, cmderr.Config(err)
	}
	return index.Names, nil
}

// Add configures a profile with the defaults of `cr init`.
func (h *host) Add(name string) error {
	return h.add(h.root, h.opts, name)
}

// Rename renames a profile, the repository routes that name it and the local
// review state recorded under it. Its credentials keep their names.
func (h *host) Rename(from, to string) error {
	rename := func(cfg *config.File) error {
		if _, ok := cfg.Profiles[from]; !ok {
			return unknown(from, *cfg)
		}
		if _, ok := cfg.Profiles[to]; ok {
			return &profile.UsageError{Msg: fmt.Sprintf("profile %q exists already", to)}
		}
		renamed, _, err := configedit.RenameProfile(*cfg, from, to)
		*cfg = renamed
		return err
	}
	path, catalog, err := h.source()
	if err != nil {
		return err
	}
	// Review state moves only for a rename the config accepts now.
	current := func() error {
		cfg, err := config.LoadWithCatalog(path, catalog)
		if err != nil {
			return cmderr.Config(err)
		}
		return cmderr.Config(rename(&cfg))
	}
	return datalifecycle.RenameProfiles(h.root.Context(), root.NewProgressLogger(h.opts), map[string]string{from: to}, current, func() error {
		return h.edit(rename)
	})
}

// Remove deletes the credentials only this profile uses, then its entry and
// routes. Anything another profile or definition still names is kept. A failed
// delete leaves the profile configured, so the same command finishes the job.
func (h *host) Remove(name string) error {
	path, catalog, err := h.source()
	if err != nil {
		return err
	}
	cfg, err := config.LoadWithCatalog(path, catalog)
	if err != nil {
		return cmderr.Config(err)
	}
	if _, ok := cfg.Profiles[name]; !ok {
		return unknown(name, cfg)
	}
	removable, kept, err := credentials.RemovableLocations(cfg, name)
	if err != nil {
		return cmderr.Config(err)
	}
	for _, location := range kept {
		fmt.Fprintf(h.opts.Stderr, "kept credential %s in store %s: something else in the config may use it\n", location.Name, location.Store)
	}
	for _, location := range removable {
		if err := h.deleteCredential(cfg, location); err != nil {
			return fmt.Errorf("profile %q is still configured: %w", name, err)
		}
	}
	return h.edit(func(cfg *config.File) error {
		current, ok := cfg.Profiles[name]
		if !ok {
			return nil
		}
		nowRemovable, nowKept, err := credentials.RemovableLocations(*cfg, name)
		if err != nil {
			return err
		}
		if !slices.Equal(nowRemovable, removable) || !slices.Equal(nowKept, kept) {
			return fmt.Errorf("profile %q changed its credentials while it was being removed; run the command again", name)
		}
		forgetIdentities(cfg, current, removable)
		delete(cfg.Profiles, name)
		cfg.RepositoryProfiles = configedit.PruneRepositoryProfileRoutes(cfg.RepositoryProfiles, name)
		return nil
	})
}

func (h *host) deleteCredential(cfg config.File, location config.CredentialLocation) error {
	store, bundle, err := credentials.OpenLocation(cmderr.BackendFlagChanged(h.root), cfg, location)
	if err != nil {
		return cmderr.Classify(err)
	}
	defer store.Close()
	if _, err := store.DeleteBundle(bundle); err != nil {
		return cmderr.Credential(fmt.Errorf("delete credential %s in store %s: %w", location.Name, location.Store, err))
	}
	return nil
}

func (h *host) source() (string, *modelcatalog.Catalog, error) {
	path, err := h.opts.ResolveConfigPath()
	if err != nil {
		return "", nil, exitcode.AuthConfig(err)
	}
	catalog, err := h.opts.CatalogSnapshot()
	if err != nil {
		return "", nil, cmderr.Config(err)
	}
	return path, catalog, nil
}

func (h *host) edit(edit func(*config.File) error) error {
	path, catalog, err := h.source()
	if err != nil {
		return err
	}
	err = config.Edit(path, catalog, edit)
	var usage *profile.UsageError
	if errors.As(err, &usage) {
		return err
	}
	return cmderr.Config(err)
}

func unknown(name string, cfg config.File) error {
	return profile.Unknown(name, slices.Collect(maps.Keys(cfg.Profiles)), root.Bin)
}

// forgetIdentities clears the cached account names of the definitions whose
// credentials were deleted with p; the definitions themselves stay reusable.
func forgetIdentities(cfg *config.File, p config.Profile, deleted []config.CredentialLocation) {
	if access, ok := cfg.RepositoryAccess[p.RepositoryAccess]; ok && slices.Contains(deleted, access.Git.Credential) {
		access.Git.IdentityCache = ""
		cfg.RepositoryAccess[p.RepositoryAccess] = access
	}
	if entity, ok := cfg.ReviewerEntities[p.Reviewer.Entity]; ok && slices.Contains(deleted, entity.Credential) {
		entity.IdentityCache = ""
		cfg.ReviewerEntities[p.Reviewer.Entity] = entity
	}
}
