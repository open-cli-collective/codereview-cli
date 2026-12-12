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
	"github.com/open-cli-collective/codereview-cli/internal/modelcatalog"
)

// AddFunc configures a new profile with the defaults of `cr init`.
type AddFunc func(opts *root.Options, name string) error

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
	return h.add(h.opts, name)
}

// Rename renames a profile and the repository routes that name it. Its
// credentials keep their names.
func (h *host) Rename(from, to string) error {
	return h.edit(func(cfg *config.File) error {
		if _, ok := cfg.Profiles[from]; !ok {
			return unknown(from, *cfg)
		}
		if _, ok := cfg.Profiles[to]; ok {
			return &profile.UsageError{Msg: fmt.Sprintf("profile %q exists already", to)}
		}
		renamed, _, err := configedit.RenameProfile(*cfg, from, to)
		*cfg = renamed
		return err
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
	removed, ok := cfg.Profiles[name]
	if !ok {
		return unknown(name, cfg)
	}
	locations, err := declaredLocations(removed)
	if err != nil {
		return cmderr.Config(err)
	}
	kept := keptLocations(cfg, name)
	for _, location := range locations {
		if kept[location] {
			fmt.Fprintf(h.opts.Stderr, "kept credential %s in store %s: something else in the config uses it\n", location.Name, location.Store)
			continue
		}
		if err := h.deleteCredential(cfg, location); err != nil {
			return fmt.Errorf("profile %q is still configured: %w", name, err)
		}
	}
	return h.edit(func(cfg *config.File) error {
		current, ok := cfg.Profiles[name]
		if !ok {
			return nil
		}
		now, err := declaredLocations(current)
		if err != nil {
			return err
		}
		if !slices.Equal(now, locations) {
			return fmt.Errorf("profile %q changed its credentials while it was being removed; run the command again", name)
		}
		forgetIdentities(cfg, current, kept)
		delete(cfg.Profiles, name)
		cfg.RepositoryProfiles = configedit.PruneRepositoryProfileRoutes(cfg.RepositoryProfiles, name)
		return nil
	})
}

func (h *host) deleteCredential(cfg config.File, location config.CredentialLocation) error {
	ref, err := credentials.ParseRef(location.Name)
	if err != nil {
		return cmderr.Credential(err)
	}
	resolved, err := credentials.ResolveCredentialStore(cfg, location.Store)
	if err != nil {
		return cmderr.Config(err)
	}
	store, err := credentials.OpenResolvedStore(h.opts.Backend, cmderr.BackendFlagChanged(h.root), cfg, resolved)
	if err != nil {
		return cmderr.Classify(err)
	}
	defer store.Close()
	if _, err := store.DeleteBundle(ref.Profile); err != nil {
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

// declaredLocations returns the distinct credentials p names, in order.
func declaredLocations(p config.Profile) ([]config.CredentialLocation, error) {
	refs, err := config.CredentialRefs(p)
	if err != nil {
		return nil, err
	}
	var locations []config.CredentialLocation
	for _, ref := range refs {
		location := config.CredentialLocation{Store: ref.Store, Name: ref.Ref}
		if !slices.Contains(locations, location) {
			locations = append(locations, location)
		}
	}
	return locations, nil
}

// keptLocations returns the credentials that must survive removing profile
// name: those of every other profile, and of every definition name does not use.
func keptLocations(cfg config.File, name string) map[config.CredentialLocation]bool {
	kept := map[config.CredentialLocation]bool{}
	removed := cfg.Profiles[name]
	for other, p := range cfg.Profiles {
		if other == name {
			continue
		}
		kept[p.Git.Credential] = true
		kept[p.LLM.Credential] = true
		if p.ReviewerCredentials != nil {
			kept[p.ReviewerCredentials.Credential] = true
		}
	}
	for id, access := range cfg.RepositoryAccess {
		if id != removed.RepositoryAccess {
			kept[access.Git.Credential] = true
		}
	}
	for id, entity := range cfg.ReviewerEntities {
		if id != removed.Reviewer.Entity {
			kept[entity.Credential] = true
		}
	}
	for id, runtime := range cfg.LLMRuntimes {
		if id != removed.LLMRuntime {
			kept[runtime.Credential] = true
		}
	}
	return kept
}

// forgetIdentities clears the cached account names of the definitions whose
// credentials were deleted with p; the definitions themselves stay reusable.
func forgetIdentities(cfg *config.File, p config.Profile, kept map[config.CredentialLocation]bool) {
	if access, ok := cfg.RepositoryAccess[p.RepositoryAccess]; ok && !kept[access.Git.Credential] {
		access.Git.IdentityCache = ""
		cfg.RepositoryAccess[p.RepositoryAccess] = access
	}
	if entity, ok := cfg.ReviewerEntities[p.Reviewer.Entity]; ok && !kept[entity.Credential] {
		entity.IdentityCache = ""
		cfg.ReviewerEntities[p.Reviewer.Entity] = entity
	}
}
