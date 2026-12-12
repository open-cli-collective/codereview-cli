package credentials

import (
	"fmt"
	"slices"
	"strings"

	"github.com/open-cli-collective/cli-common/credstore"

	"github.com/open-cli-collective/codereview-cli/internal/config"
)

// sameness says whether two credential locations are one stored item. Two
// store ids can open the same storage: local-os is built in, and a configured
// store may name the same backend or the same 1Password vault.
type sameness int

const (
	different sameness = iota
	// unclear means the config does not say. A caller that would delete or
	// overwrite treats it as the same item.
	unclear
	same
)

// compareLocations compares the storage two locations resolve to, then the
// credential name.
func compareLocations(cfg config.File, a, b config.CredentialLocation) sameness {
	if !strings.EqualFold(a.Name, b.Name) {
		return different
	}
	storage, backend := compareStores(cfg, a.Store, b.Store)
	if storage == different || a.Name == b.Name {
		return storage
	}
	// The names differ in case only. These backends may ignore it.
	if backend == credstore.BackendWinCred || backend == credstore.BackendFile {
		return unclear
	}
	return different
}

// compareStores compares the storage of two store ids. The backend is that of
// a; it is empty when a does not resolve.
func compareStores(cfg config.File, a, b string) (sameness, credstore.Backend) {
	storeA, errA := ResolveCredentialStore(cfg, a)
	backendA := credstore.Backend(storeA.Backend)
	if strings.TrimSpace(a) == strings.TrimSpace(b) {
		return same, backendA
	}
	storeB, errB := ResolveCredentialStore(cfg, b)
	if errA != nil || errB != nil {
		return unclear, backendA
	}
	onePasswordA := config.IsOnePasswordSecretsBackend(config.SecretsBackendKind(storeA.Backend))
	onePasswordB := config.IsOnePasswordSecretsBackend(config.SecretsBackendKind(storeB.Backend))
	switch {
	case onePasswordA && onePasswordB:
		// Desktop, service-account and Connect access can reach one vault, and
		// a vault id is unique across accounts. Without an id the vault
		// depends on the account.
		vaultA, vaultB := onePasswordVaultID(cfg, a), onePasswordVaultID(cfg, b)
		switch {
		case vaultA == "" || vaultB == "":
			return unclear, backendA
		case strings.EqualFold(vaultA, vaultB):
			return same, backendA
		default:
			return different, backendA
		}
	case storeA.Backend == storeB.Backend:
		// The other backends have no settings, so one kind is one storage.
		return same, backendA
	default:
		return different, backendA
	}
}

func onePasswordVaultID(cfg config.File, storeID string) string {
	backend := cfg.Secrets.Stores[strings.TrimSpace(storeID)].Backend
	if backend.OnePassword == nil {
		return ""
	}
	return strings.TrimSpace(backend.OnePassword.VaultID)
}

// CheckOwner refuses a credential that other profiles declare and selected does
// not, so a command acting for one profile never reads or writes another's. A
// credential no profile declares, such as a judge's API key, is allowed. An
// empty selected refuses every credential a profile declares.
func CheckOwner(cfg config.File, selected string, location config.CredentialLocation) error {
	if _, err := ResolveCredentialStore(cfg, location.Store); err != nil {
		return err
	}
	uses, err := config.CredentialUses(cfg)
	if err != nil {
		return err
	}
	var owners []string
	for _, use := range uses {
		match := compareLocations(cfg, location, use.Location())
		if use.Profile == "" || match == different {
			continue
		}
		if use.Profile != selected {
			owners = append(owners, use.Profile)
		} else if match == same {
			return nil
		}
	}
	if len(owners) == 0 {
		return nil
	}
	err = fmt.Errorf("%w: credential %q in store %q belongs to profile %s",
		config.ErrInvalid, location.Name, location.Store, strings.Join(slices.Compact(owners), ", "))
	if selected != "" {
		err = fmt.Errorf("%w, not to %q", err, selected)
	}
	return err
}

// CheckOverwrite refuses to write a credential that the config also names
// through another store id, because the write could replace a secret that
// something else reads. Naming one store id and one name in both places says
// the credential is shared, and is allowed.
func CheckOverwrite(cfg config.File, location config.CredentialLocation) error {
	uses, err := config.CredentialUses(cfg)
	if err != nil {
		return err
	}
	for _, use := range uses {
		other := use.Location()
		if other == location || compareLocations(cfg, location, other) == different {
			continue
		}
		user := "profile " + use.Profile
		if use.Profile == "" {
			user = use.Definition
		}
		return fmt.Errorf("%w: credential %q in store %q may be the same stored item as %q in store %q, used by %s; use one store id and name for both to share it, or give one of them another name",
			config.ErrInvalid, location.Name, location.Store, other.Name, other.Store, user)
	}
	return nil
}

// RemovableLocations splits the credentials profile name declares into those
// that may be deleted when the profile goes and those something else in the
// config may still use: another profile, or a definition no profile selects.
func RemovableLocations(cfg config.File, name string) (removable, kept []config.CredentialLocation, err error) {
	if _, ok := cfg.Profiles[name]; !ok {
		return nil, nil, fmt.Errorf("%w: %s", config.ErrProfileNotFound, name)
	}
	uses, err := config.CredentialUses(cfg)
	if err != nil {
		return nil, nil, err
	}
	var own, others []config.CredentialLocation
	for _, use := range uses {
		location := use.Location()
		if use.Profile != name {
			others = append(others, location)
		} else if !slices.Contains(own, location) {
			own = append(own, location)
		}
	}
	for _, location := range own {
		if slices.ContainsFunc(others, func(other config.CredentialLocation) bool {
			return compareLocations(cfg, location, other) != different
		}) {
			kept = append(kept, location)
		} else {
			removable = append(removable, location)
		}
	}
	return removable, kept, nil
}

// OpenLocation opens the store of location and returns the item's name in it.
func OpenLocation(flagSet bool, cfg config.File, location config.CredentialLocation) (*credstore.Store, string, error) {
	ref, err := ParseRef(location.Name)
	if err != nil {
		return nil, "", err
	}
	resolved, err := ResolveCredentialStore(cfg, location.Store)
	if err != nil {
		return nil, "", err
	}
	store, err := OpenResolvedStore("", flagSet, cfg, resolved)
	if err != nil {
		return nil, "", err
	}
	return store, ref.Profile, nil
}

// CheckCovers refuses profile other when it declares a credential that
// selected does not, so work done for --profile selected stays on the
// credentials that profile declares.
func CheckCovers(cfg config.File, selected, other string) error {
	if selected == other {
		return nil
	}
	_, selectedProfile, err := config.ResolveProfile(cfg, selected)
	if err != nil {
		return err
	}
	_, otherProfile, err := config.ResolveProfile(cfg, other)
	if err != nil {
		return err
	}
	declared, err := config.CredentialRefs(selectedProfile)
	if err != nil {
		return err
	}
	refs, err := config.CredentialRefs(otherProfile)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if !slices.ContainsFunc(declared, func(own config.CredentialRef) bool {
			return compareLocations(cfg, config.CredentialLocation{Store: own.Store, Name: own.Ref}, config.CredentialLocation{Store: ref.Store, Name: ref.Ref}) == same
		}) {
			return fmt.Errorf("%w: profile %q uses credential %q, which profile %q named by --profile does not declare",
				config.ErrInvalid, other, ref.Ref, selected)
		}
	}
	return nil
}
