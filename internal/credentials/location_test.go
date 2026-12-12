package credentials

import (
	"errors"
	"reflect"
	"testing"

	"github.com/open-cli-collective/cli-common/credstore"

	"github.com/open-cli-collective/codereview-cli/internal/config"
)

// locationStores has two ids for one file store, and 1Password stores that
// reach one vault by different routes.
func locationStores() config.SecretsConfig {
	store := func(kind credstore.Backend, vaultID string) config.SecretsStore {
		backend := config.SecretsStoreBackend{Kind: config.SecretsBackendKind(kind)}
		if config.IsOnePasswordSecretsBackend(backend.Kind) {
			backend.OnePassword = &config.SecretsStoreOnePasswordConfig{VaultID: vaultID, VaultName: "Team"}
		}
		return config.SecretsStore{Backend: backend}
	}
	return config.SecretsConfig{Stores: map[string]config.SecretsStore{
		"file-a":     store(credstore.BackendFile, ""),
		"file-b":     store(credstore.BackendFile, ""),
		"keychain-a": store(credstore.BackendKeychain, ""),
		"keychain-b": store(credstore.BackendKeychain, ""),
		"op-desktop": store(credstore.BackendOPDesktop, "vault-1"),
		"op-service": store(credstore.BackendOP, "vault-1"),
		"op-other":   store(credstore.BackendOP, "vault-2"),
		"op-by-name": store(credstore.BackendOP, ""),
	}}
}

func TestCompareLocations(t *testing.T) {
	cfg := config.File{Secrets: locationStores()}
	const name = "codereview/team"
	for _, tt := range []struct {
		storeA, nameA, storeB, nameB string
		want                         sameness
	}{
		{"file-a", name, "file-a", name, same},
		{"file-a", name, "file-b", name, same},
		{"file-a", name, "file-b", "codereview/other", different},
		{"file-a", name, "file-b", "codereview/Team", unclear},
		{"keychain-a", name, "keychain-b", name, same},
		{"keychain-a", name, "keychain-b", "codereview/Team", different},
		{"file-a", name, "keychain-a", name, different},
		{"op-desktop", name, "op-service", name, same},
		{"op-desktop", name, "op-other", name, different},
		{"op-desktop", name, "op-by-name", name, unclear},
		{"op-desktop", name, "file-a", name, different},
		{"file-a", name, "removed-store", name, unclear},
		{"removed-store", name, "removed-store", name, same},
	} {
		a := config.CredentialLocation{Store: tt.storeA, Name: tt.nameA}
		b := config.CredentialLocation{Store: tt.storeB, Name: tt.nameB}
		if got := compareLocations(cfg, a, b); got != tt.want {
			t.Errorf("compareLocations(%v, %v) = %d, want %d", a, b, got, tt.want)
		}
		if got := compareLocations(cfg, b, a); got != tt.want {
			t.Errorf("compareLocations(%v, %v) = %d, want %d", b, a, got, tt.want)
		}
	}
}

func TestLocalOSIsTheSameStorageAsAStoreOnThatBackend(t *testing.T) {
	local, err := ResolveCredentialStore(config.File{}, config.LocalOSCredentialStoreID)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.File{Secrets: config.SecretsConfig{Stores: map[string]config.SecretsStore{
		"mine": {Backend: config.SecretsStoreBackend{Kind: config.SecretsBackendKind(local.Backend)}},
	}}}
	a := config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/team"}
	b := config.CredentialLocation{Store: "mine", Name: "codereview/team"}
	if got := compareLocations(cfg, a, b); got != same {
		t.Errorf("compareLocations(%v, %v) = %d, want %d", a, b, got, same)
	}
}

func profileAt(store, name string) config.Profile {
	p := planningBasicProfile("unused")
	p.Git.Credential = config.CredentialLocation{Store: store, Name: name}
	return p
}

func TestCredentialChecksFollowTheStorageNotTheStoreID(t *testing.T) {
	cfg := config.File{
		Secrets: locationStores(),
		Profiles: map[string]config.Profile{
			"work":  profileAt("file-a", "codereview/team"),
			"home":  profileAt("file-a", "codereview/home"),
			"vault": profileAt("op-desktop", "codereview/vault"),
		},
		RepositoryAccess: map[string]config.RepositoryAccessConfig{
			"spare": {Git: profileAt("file-a", "codereview/spare").Git},
		},
	}
	for _, tt := range []struct {
		selected, store, name string
		owner, overwrite      bool
	}{
		{"work", "file-a", "codereview/team", true, true},
		{"home", "file-a", "codereview/team", false, true},
		{"home", "file-b", "codereview/team", false, false},
		{"work", "file-b", "codereview/team", true, false},
		{"home", "op-by-name", "codereview/vault", false, false},
		{"home", "op-other", "codereview/vault", true, true},
		{"home", "file-b", "codereview/spare", true, false},
		{"home", "file-b", "codereview/new", true, true},
	} {
		location := config.CredentialLocation{Store: tt.store, Name: tt.name}
		check := func(what string, err error, allowed bool) {
			t.Helper()
			if (err == nil) != allowed || (err != nil && !errors.Is(err, config.ErrInvalid)) {
				t.Errorf("%s(%s, %v) = %v, want allowed %v", what, tt.selected, location, err, allowed)
			}
		}
		check("CheckOwner", CheckOwner(cfg, tt.selected, location), tt.owner)
		check("CheckOverwrite", CheckOverwrite(cfg, location), tt.overwrite)
	}
	missing := config.CredentialLocation{Store: "removed-store", Name: "codereview/new"}
	if err := CheckOwner(cfg, "home", missing); !errors.Is(err, config.ErrSecretsStoreNotFound) {
		t.Errorf("CheckOwner in an unknown store = %v, want ErrSecretsStoreNotFound", err)
	}
}

func TestRemovableLocationsKeepsWhatAnythingElseMayUse(t *testing.T) {
	work := profileAt("file-a", "codereview/team")
	work.ReviewerCredentials = &config.ReviewerCredentials{
		AuthMode:   config.GitAuthModePAT,
		Credential: config.CredentialLocation{Store: "file-a", Name: "codereview/bot"},
	}
	work.LLM.Auth = config.LLMAuthAPIKey
	work.LLM.Adapter = config.LLMAdapterAnthropicAPI
	work.LLM.Credential = config.CredentialLocation{Store: "file-a", Name: "codereview/llm"}

	for _, tt := range []struct {
		name  string
		other config.Profile
		kept  string
	}{
		{"nothing shared", profileAt("file-a", "codereview/home"), ""},
		{"one location", profileAt("file-a", "codereview/team"), "codereview/team"},
		{"another store id", profileAt("file-b", "codereview/team"), "codereview/team"},
		{"another slot", profileAt("file-b", "codereview/bot"), "codereview/bot"},
		{"a store that does not resolve", profileAt("removed-store", "codereview/llm"), "codereview/llm"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.File{Secrets: locationStores(), Profiles: map[string]config.Profile{"work": work, "home": tt.other}}
			removable, kept, err := RemovableLocations(cfg, "work")
			if err != nil {
				t.Fatal(err)
			}
			var wantRemovable, wantKept []config.CredentialLocation
			for _, name := range []string{"codereview/team", "codereview/bot", "codereview/llm"} {
				location := config.CredentialLocation{Store: "file-a", Name: name}
				if name == tt.kept {
					wantKept = append(wantKept, location)
				} else {
					wantRemovable = append(wantRemovable, location)
				}
			}
			if !reflect.DeepEqual(removable, wantRemovable) || !reflect.DeepEqual(kept, wantKept) {
				t.Errorf("removable %v, kept %v; want %v and %v", removable, kept, wantRemovable, wantKept)
			}
		})
	}

	t.Run("an unselected definition", func(t *testing.T) {
		cfg := config.File{
			Secrets:          locationStores(),
			Profiles:         map[string]config.Profile{"work": profileAt("file-a", "codereview/team")},
			ReviewerEntities: map[string]config.ReviewerEntity{"bot": {Host: "github.com", AuthMode: config.GitAuthModePAT, Credential: config.CredentialLocation{Store: "file-b", Name: "codereview/team"}}},
		}
		removable, kept, err := RemovableLocations(cfg, "work")
		if err != nil || len(removable) != 0 || len(kept) != 1 {
			t.Errorf("removable %v, kept %v, %v; want the credential kept", removable, kept, err)
		}
	})
}

func TestStaleReviewerCleanupLeavesABundleGitAccessReads(t *testing.T) {
	reviewer := config.CredentialLocation{Store: "file-a", Name: "codereview/bot"}
	app := profileAt("file-a", "codereview/app")
	app.ReviewerCredentials = &config.ReviewerCredentials{
		AuthMode: config.GitAuthModeGitHubApp, GitHubApp: &config.GitHubAppConfig{AppID: "12345"}, Credential: reviewer,
	}
	for _, other := range []config.Profile{profileAt("file-a", reviewer.Name), profileAt("file-b", reviewer.Name)} {
		cfg := config.File{Secrets: locationStores(), Profiles: map[string]config.Profile{"app": app, "git": other}}
		resolved, err := ResolveCredentialStore(cfg, reviewer.Store)
		if err != nil {
			t.Fatal(err)
		}
		ref := config.CredentialRef{Purpose: "reviewer_credentials", Store: reviewer.Store, Ref: reviewer.Name, Mode: string(config.GitAuthModeGitHubApp)}
		previous := ref
		previous.Mode = string(config.GitAuthModePAT)
		groups, err := GroupStaleReviewerCredentialCleanupsByStore(cfg, []PlanEntry{{
			Ref: ref, PreviousRef: &previous, SecretsStore: resolved, State: PlanStateKeepExisting,
		}})
		if err != nil || len(groups) != 0 {
			t.Errorf("groups with Git access in store %s = %#v, %v; want no cleanup", other.Git.Credential.Store, groups, err)
		}
	}
}
