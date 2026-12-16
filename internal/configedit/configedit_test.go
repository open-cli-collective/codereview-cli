package configedit_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/config/configtest"
	"github.com/open-cli-collective/codereview-cli/internal/configedit"
)

func TestNormalizeRepositoryRouteSpecNormalizesDomainInputs(t *testing.T) {
	spec, err := configedit.NormalizeRepositoryRouteSpec(configedit.RepositoryRouteSpec{
		Host:      "https://github.com/",
		Namespace: " rianjs ",
		Repos:     []string{" baz ", "bar", "bar"},
	})
	if err != nil {
		t.Fatalf("NormalizeRepositoryRouteSpec: %v", err)
	}
	want := configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
		Repos:     []string{"bar", "baz"},
	}
	if !reflect.DeepEqual(spec, want) {
		t.Fatalf("spec = %#v, want %#v", spec, want)
	}
	if got := configedit.FormatRepositoryRouteSpec(spec); got != "github.com/rianjs [bar, baz]" {
		t.Fatalf("FormatRepositoryRouteSpec = %q, want formatted route", got)
	}
}

func TestNormalizeRepositoryRouteSpecRejectsMissingFields(t *testing.T) {
	tests := []struct {
		name string
		host string
		ns   string
		repo []string
		want error
	}{
		{name: "host", host: " ", ns: "rianjs", want: configedit.ErrRouteHostRequired},
		{name: "namespace", host: "github.com", ns: " ", want: configedit.ErrRouteNamespaceRequired},
		{name: "repo", host: "github.com", ns: "rianjs", repo: []string{" "}, want: configedit.ErrRouteRepoRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := configedit.NormalizeRepositoryRouteSpec(configedit.RepositoryRouteSpec{
				Host:      tt.host,
				Namespace: tt.ns,
				Repos:     tt.repo,
			})
			if !errors.Is(err, tt.want) {
				t.Fatalf("NormalizeRepositoryRouteSpec error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRepositoryRouteHelpersSetShareUnsetAndCanonicalize(t *testing.T) {
	routes := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "https://github.com/",
				Namespace: "rianjs",
				Repos:     []string{"baz", "bar"},
			},
		},
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "open-cli-collective",
			},
		},
	}

	moved, err := configedit.SetRepositoryRoutes(routes, "work", configedit.RepositoryRouteSpec{
		Host:      "https://github.com/",
		Namespace: " rianjs ",
		Repos:     []string{" baz "},
	})
	if err != nil {
		t.Fatalf("SetRepositoryRoutes: %v", err)
	}
	wantMoved := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "open-cli-collective",
			},
		},
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
				Repos:     []string{"bar", "baz"},
			},
		},
		{
			Profile: "work",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
				Repos:     []string{"baz"},
			},
		},
	}
	if !reflect.DeepEqual(moved, wantMoved) {
		t.Fatalf("SetRepositoryRoutes = %#v, want %#v", moved, wantMoved)
	}

	pruned, changed, err := configedit.UnsetRepositoryRoutesForProfile(moved, "work", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
		Repos:     []string{"baz"},
	})
	if err != nil {
		t.Fatalf("UnsetRepositoryRoutesForProfile: %v", err)
	}
	if !changed {
		t.Fatal("UnsetRepositoryRoutesForProfile changed = false, want true")
	}
	wantPruned := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "open-cli-collective",
			},
		},
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
				Repos:     []string{"bar", "baz"},
			},
		},
	}
	if !reflect.DeepEqual(pruned, wantPruned) {
		t.Fatalf("UnsetRepositoryRoutesForProfile = %#v, want %#v", pruned, wantPruned)
	}

	again, changed, err := configedit.UnsetRepositoryRoutesForProfile(pruned, "home", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
		Repos:     []string{"missing"},
	})
	if err != nil {
		t.Fatalf("UnsetRepositoryRoutesForProfile idempotent: %v", err)
	}
	if changed {
		t.Fatal("UnsetRepositoryRoutesForProfile changed = true, want false")
	}
	if !reflect.DeepEqual(again, pruned) {
		t.Fatalf("idempotent unset = %#v, want %#v", again, pruned)
	}
}

func TestRepositoryRouteHelpersUnsetForProfile(t *testing.T) {
	routes := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
				Repos:     []string{"bar", "baz"},
			},
		},
		{
			Profile: "work",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
				Repos:     []string{"baz"},
			},
		},
	}

	got, changed, err := configedit.UnsetRepositoryRoutesForProfile(routes, "work", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
		Repos:     []string{"baz"},
	})
	if err != nil {
		t.Fatalf("UnsetRepositoryRoutesForProfileForProfile: %v", err)
	}
	if !changed {
		t.Fatal("UnsetRepositoryRoutesForProfileForProfile changed = false, want true")
	}
	want := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
				Repos:     []string{"bar", "baz"},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("UnsetRepositoryRoutesForProfileForProfile = %#v, want %#v", got, want)
	}

	again, changed, err := configedit.UnsetRepositoryRoutesForProfile(got, "work", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
		Repos:     []string{"baz"},
	})
	if err != nil {
		t.Fatalf("UnsetRepositoryRoutesForProfileForProfile idempotent: %v", err)
	}
	if changed {
		t.Fatal("UnsetRepositoryRoutesForProfileForProfile changed = true, want false")
	}
	if !reflect.DeepEqual(again, got) {
		t.Fatalf("idempotent scoped unset = %#v, want %#v", again, got)
	}
}

func TestRepositoryRouteHelpersShareNamespaceRoutes(t *testing.T) {
	routes := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
			},
		},
	}

	shared, err := configedit.SetRepositoryRoutes(routes, "work", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
	})
	if err != nil {
		t.Fatalf("SetRepositoryRoutes namespace: %v", err)
	}
	wantShared := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
			},
		},
		{
			Profile: "work",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
			},
		},
	}
	if !reflect.DeepEqual(shared, wantShared) {
		t.Fatalf("SetRepositoryRoutes namespace = %#v, want %#v", shared, wantShared)
	}

	homeOnly, changed, err := configedit.UnsetRepositoryRoutesForProfile(shared, "work", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
	})
	if err != nil {
		t.Fatalf("UnsetRepositoryRoutesForProfileForProfile namespace: %v", err)
	}
	if !changed {
		t.Fatal("UnsetRepositoryRoutesForProfileForProfile namespace changed = false, want true")
	}
	if !reflect.DeepEqual(homeOnly, routes) {
		t.Fatalf("UnsetRepositoryRoutesForProfileForProfile namespace = %#v, want %#v", homeOnly, routes)
	}
}

func TestRepositoryRouteHelpersScopedUnsetPrunesLastOwnerAndPreservesAbsentSiblings(t *testing.T) {
	routes := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
			},
		},
	}

	unchanged, changed, err := configedit.UnsetRepositoryRoutesForProfile(routes, "work", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
	})
	if err != nil {
		t.Fatalf("UnsetRepositoryRoutesForProfileForProfile absent owner: %v", err)
	}
	if changed {
		t.Fatal("UnsetRepositoryRoutesForProfileForProfile absent owner changed = true, want false")
	}
	if !reflect.DeepEqual(unchanged, routes) {
		t.Fatalf("absent owner unset = %#v, want %#v", unchanged, routes)
	}

	pruned, changed, err := configedit.UnsetRepositoryRoutesForProfile(routes, "home", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
	})
	if err != nil {
		t.Fatalf("UnsetRepositoryRoutesForProfileForProfile last owner: %v", err)
	}
	if !changed {
		t.Fatal("UnsetRepositoryRoutesForProfileForProfile last owner changed = false, want true")
	}
	if len(pruned) != 0 {
		t.Fatalf("last owner unset = %#v, want empty routes", pruned)
	}
}

func TestRepositoryRouteMutatorsValidateDirectSpecs(t *testing.T) {
	if _, err := configedit.SetRepositoryRoutes(nil, "work", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
		Repos:     []string{" "},
	}); !errors.Is(err, configedit.ErrRouteRepoRequired) {
		t.Fatalf("SetRepositoryRoutes error = %v, want ErrRouteRepoRequired", err)
	}
	if _, _, err := configedit.UnsetRepositoryRoutesForProfile(nil, "work", configedit.RepositoryRouteSpec{
		Host:      " ",
		Namespace: "rianjs",
	}); !errors.Is(err, configedit.ErrRouteHostRequired) {
		t.Fatalf("UnsetRepositoryRoutesForProfile error = %v, want ErrRouteHostRequired", err)
	}
	if _, _, err := configedit.UnsetRepositoryRoutesForProfile(nil, " ", configedit.RepositoryRouteSpec{
		Host:      "github.com",
		Namespace: "rianjs",
	}); !errors.Is(err, configedit.ErrProfileNameRequired) {
		t.Fatalf("UnsetRepositoryRoutesForProfileForProfile error = %v, want ErrProfileNameRequired", err)
	}
}

func TestAgentSourceHelpersNormalizePreserveAndReset(t *testing.T) {
	existing := []string{" ./agents/../agents/team/ "}
	got, changed, err := configedit.AddAgentSource(existing, "./agents/../agents/team")
	if err != nil {
		t.Fatalf("AddAgentSource duplicate: %v", err)
	}
	if changed {
		t.Fatal("AddAgentSource duplicate changed = true, want false")
	}
	if !reflect.DeepEqual(got, existing) {
		t.Fatalf("AddAgentSource duplicate = %#v, want preserved existing source", got)
	}

	got, changed, err = configedit.AddAgentSource(existing, " ./shared/../team/agents/ ")
	if err != nil {
		t.Fatalf("AddAgentSource new: %v", err)
	}
	if !changed {
		t.Fatal("AddAgentSource new changed = false, want true")
	}
	want := []string{" ./agents/../agents/team/ ", "team/agents"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AddAgentSource new = %#v, want %#v", got, want)
	}

	got, changed, err = configedit.RemoveAgentSource(got, " ./team/agents ")
	if err != nil {
		t.Fatalf("RemoveAgentSource: %v", err)
	}
	if !changed {
		t.Fatal("RemoveAgentSource changed = false, want true")
	}
	if !reflect.DeepEqual(got, existing) {
		t.Fatalf("RemoveAgentSource = %#v, want %#v", got, existing)
	}

}

func TestAgentSourceHelpersRejectBlankPath(t *testing.T) {
	if _, _, err := configedit.AddAgentSource(nil, " "); !errors.Is(err, configedit.ErrAgentSourcePathRequired) {
		t.Fatalf("AddAgentSource error = %v, want ErrAgentSourcePathRequired", err)
	}
	if _, _, err := configedit.RemoveAgentSource([]string{"agents"}, " "); !errors.Is(err, configedit.ErrAgentSourcePathRequired) {
		t.Fatalf("RemoveAgentSource error = %v, want ErrAgentSourcePathRequired", err)
	}
}

func TestRenameProfileUpdatesRoutesAndPreservesProfileValues(t *testing.T) {
	cfg := testConfig()

	got, changed, err := configedit.RenameProfile(cfg, "work", "office")
	if err != nil {
		t.Fatalf("RenameProfile: %v", err)
	}
	if !changed {
		t.Fatal("RenameProfile changed = false, want true")
	}
	if _, ok := got.Profiles["work"]; ok {
		t.Fatal("old profile still exists after rename")
	}
	office := got.Profiles["office"]
	if office.Git.Credential.Name != "codereview/custom-work" || office.Git.IdentityCache != "work-user" {
		t.Fatalf("git fields = %#v, want preserved credential ref and identity cache", office.Git)
	}
	if office.ReviewerCredentials == nil ||
		office.ReviewerCredentials.Credential.Name != "codereview/custom-reviewer" ||
		office.ReviewerCredentials.IdentityCache != "review-bot" {
		t.Fatalf("reviewer credentials = %#v, want preserved refs/cache", office.ReviewerCredentials)
	}
	if office.LLM.Credential.Name != "codereview/custom-llm" {
		t.Fatalf("llm credential ref = %q, want preserved custom ref", office.LLM.Credential.Name)
	}
	wantRoutes := []config.RepositoryProfile{
		{
			Profile: "office",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "rianjs",
			},
		},
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "open-cli-collective",
			},
		},
	}
	if !reflect.DeepEqual(got.RepositoryProfiles, wantRoutes) {
		t.Fatalf("RepositoryProfiles = %#v, want %#v", got.RepositoryProfiles, wantRoutes)
	}
	if _, ok := cfg.Profiles["work"]; !ok {
		t.Fatal("original config profile map was mutated")
	}
}

func TestProfileHelpersRejectInvalidRename(t *testing.T) {
	cfg := testConfig()

	if _, _, err := configedit.RenameProfile(cfg, "missing", "office"); !errors.Is(err, config.ErrProfileNotFound) {
		t.Fatalf("RenameProfile missing error = %v, want ErrProfileNotFound", err)
	}
	if _, _, err := configedit.RenameProfile(cfg, "work", "home"); !errors.Is(err, configedit.ErrProfileExists) {
		t.Fatalf("RenameProfile conflict error = %v, want ErrProfileExists", err)
	}
}

func TestPruneRepositoryProfileRoutes(t *testing.T) {
	cfg := testConfig()
	pruned := configedit.PruneRepositoryProfileRoutes(cfg.RepositoryProfiles, "work")
	want := []config.RepositoryProfile{
		{
			Profile: "home",
			Match: config.RepositoryProfileMatch{
				Host:      "github.com",
				Namespace: "open-cli-collective",
			},
		},
	}
	if !reflect.DeepEqual(pruned, want) {
		t.Fatalf("PruneRepositoryProfileRoutes = %#v, want %#v", pruned, want)
	}
}

func TestSecretsStoreHelpers(t *testing.T) {
	t.Run("set creates, updates, clears label, and preserves omitted fields", func(t *testing.T) {
		cfg := testConfig()
		backend := config.SecretsStoreBackend{Kind: config.SecretsBackendKind("keychain")}
		label := " Personal Keychain "
		updated, changed, created, err := configedit.SetSecretsStore(cfg, " personal ", configedit.SecretsStorePatch{
			Backend: &backend,
			Label:   &label,
		})
		if err != nil {
			t.Fatalf("SetSecretsStore create: %v", err)
		}
		if !changed || !created {
			t.Fatalf("SetSecretsStore create = changed:%t created:%t, want true,true", changed, created)
		}
		got := updated.Secrets.Stores["personal"]
		if got.DisplayName != "Personal Keychain" || got.Backend.Kind != backend.Kind {
			t.Fatalf("created profile = %#v, want trimmed label + backend", got)
		}
		if len(cfg.Secrets.Stores) != 0 {
			t.Fatalf("original cfg mutated on create: %#v", cfg.Secrets.Stores)
		}

		nextBackend := config.SecretsStoreBackend{Kind: config.SecretsBackendKind("file")}
		updated2, changed, created, err := configedit.SetSecretsStore(updated, "personal", configedit.SecretsStorePatch{
			Backend: &nextBackend,
		})
		if err != nil {
			t.Fatalf("SetSecretsStore backend update: %v", err)
		}
		if !changed || created {
			t.Fatalf("SetSecretsStore backend update = changed:%t created:%t, want true,false", changed, created)
		}
		got = updated2.Secrets.Stores["personal"]
		if got.DisplayName != "Personal Keychain" || got.Backend.Kind != nextBackend.Kind {
			t.Fatalf("updated profile = %#v, want preserved label + new backend", got)
		}

		updated3, changed, created, err := configedit.SetSecretsStore(updated2, "personal", configedit.SecretsStorePatch{
			ClearLabel: true,
		})
		if err != nil {
			t.Fatalf("SetSecretsStore clear label: %v", err)
		}
		if !changed || created {
			t.Fatalf("SetSecretsStore clear label = changed:%t created:%t, want true,false", changed, created)
		}
		if got := updated3.Secrets.Stores["personal"]; got.DisplayName != "" || got.Backend.Kind != nextBackend.Kind {
			t.Fatalf("cleared label profile = %#v, want empty label + preserved backend", got)
		}
	})

	t.Run("set replaces 1password backend payloads", func(t *testing.T) {
		cfg := testConfig()
		backend := config.SecretsStoreBackend{
			Kind: config.SecretsBackendKind("op-connect"),
			OnePassword: &config.SecretsStoreOnePasswordConfig{
				VaultID:         "vault-123",
				ConnectHost:     "https://connect.example",
				ConnectTokenEnv: "CUSTOM_CONNECT_TOKEN",
			},
		}
		updated, changed, created, err := configedit.SetSecretsStore(cfg, "work-op", configedit.SecretsStorePatch{Backend: &backend})
		if err != nil {
			t.Fatalf("SetSecretsStore 1password create: %v", err)
		}
		if !changed || !created {
			t.Fatalf("SetSecretsStore 1password create = changed:%t created:%t, want true,true", changed, created)
		}
		got := updated.Secrets.Stores["work-op"]
		if got.Backend.OnePassword == nil || got.Backend.OnePassword.ConnectHost != "https://connect.example" {
			t.Fatalf("created 1password profile = %#v, want connect host payload", got)
		}

		replacement := config.SecretsStoreBackend{
			Kind: config.SecretsBackendKind("op"),
			OnePassword: &config.SecretsStoreOnePasswordConfig{
				VaultID:         "vault-123",
				ServiceTokenEnv: "CUSTOM_SERVICE_TOKEN",
			},
		}
		updated, changed, created, err = configedit.SetSecretsStore(updated, "work-op", configedit.SecretsStorePatch{Backend: &replacement})
		if err != nil {
			t.Fatalf("SetSecretsStore 1password replace: %v", err)
		}
		if !changed || created {
			t.Fatalf("SetSecretsStore 1password replace = changed:%t created:%t, want true,false", changed, created)
		}
		got = updated.Secrets.Stores["work-op"]
		if got.Backend.OnePassword == nil || got.Backend.OnePassword.ServiceTokenEnv != "CUSTOM_SERVICE_TOKEN" {
			t.Fatalf("replaced 1password profile = %#v, want service token env payload", got)
		}

		downgraded := config.SecretsStoreBackend{Kind: config.SecretsBackendKind("file")}
		updated, changed, created, err = configedit.SetSecretsStore(updated, "work-op", configedit.SecretsStorePatch{Backend: &downgraded})
		if err != nil {
			t.Fatalf("SetSecretsStore 1password downgrade: %v", err)
		}
		if !changed || created {
			t.Fatalf("SetSecretsStore 1password downgrade = changed:%t created:%t, want true,false", changed, created)
		}
		got = updated.Secrets.Stores["work-op"]
		if got.Backend.Kind != "file" || got.Backend.OnePassword != nil {
			t.Fatalf("downgraded profile = %#v, want file backend without 1password payload", got)
		}
	})

	t.Run("set allows stores before review profiles exist", func(t *testing.T) {
		backend := config.SecretsStoreBackend{
			Kind: config.SecretsBackendKind("op-desktop"),
			OnePassword: &config.SecretsStoreOnePasswordConfig{
				AccountURL: "my.1password.com",
				VaultID:    "vault-private",
				VaultName:  "Private",
			},
		}
		label := "1Password-Personal"
		updated, changed, created, err := configedit.SetSecretsStore(config.File{}, "1password-personal", configedit.SecretsStorePatch{
			Backend: &backend,
			Label:   &label,
		})
		if err != nil {
			t.Fatalf("SetSecretsStore store-only create: %v", err)
		}
		if !changed || !created {
			t.Fatalf("SetSecretsStore store-only create = changed:%t created:%t, want true,true", changed, created)
		}
		if len(updated.Profiles) != 0 {
			t.Fatalf("updated config unexpectedly added review profile data: %#v", updated)
		}
		got := updated.Secrets.Stores["1password-personal"]
		if got.DisplayName != "1Password-Personal" || got.Backend.OnePassword == nil || got.Backend.OnePassword.VaultName != "Private" {
			t.Fatalf("created store = %#v, want named 1Password store", got)
		}
	})

	t.Run("set validates edge cases", func(t *testing.T) {
		cfg := testConfig()
		backend := config.SecretsStoreBackend{Kind: config.SecretsBackendKind("keychain")}
		label := "name"
		spaceLabel := "   "
		tests := []struct {
			name  string
			id    string
			patch configedit.SecretsStorePatch
			want  error
		}{
			{name: "missing id", id: " ", patch: configedit.SecretsStorePatch{Backend: &backend}, want: configedit.ErrSecretsStoreIDRequired},
			{name: "reserved id", id: config.LocalOSCredentialStoreID, patch: configedit.SecretsStorePatch{Backend: &backend}, want: configedit.ErrSecretsStoreReserved},
			{name: "create missing backend", id: "personal", patch: configedit.SecretsStorePatch{}, want: configedit.ErrSecretsStoreBackendRequired},
			{name: "conflicting label flags", id: "personal", patch: configedit.SecretsStorePatch{Backend: &backend, Label: &label, ClearLabel: true}, want: configedit.ErrSecretsStoreLabelConflict},
			{name: "blank label", id: "personal", patch: configedit.SecretsStorePatch{Backend: &backend, Label: &spaceLabel}, want: configedit.ErrSecretsStoreLabelRequired},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, _, _, err := configedit.SetSecretsStore(cfg, tt.id, tt.patch)
				if !errors.Is(err, tt.want) {
					t.Fatalf("SetSecretsStore error = %v, want %v", err, tt.want)
				}
			})
		}

		cfg.Secrets.Stores = map[string]config.SecretsStore{
			"personal": {Backend: config.SecretsStoreBackend{Kind: backend.Kind}},
		}
		_, _, _, err := configedit.SetSecretsStore(cfg, "personal", configedit.SecretsStorePatch{})
		if !errors.Is(err, configedit.ErrSecretsStoreMutationRequired) {
			t.Fatalf("SetSecretsStore update without flags error = %v, want ErrSecretsStoreMutationRequired", err)
		}

		cfg = testConfig()
		cfg.Secrets.Stores = map[string]config.SecretsStore{
			"personal": {Backend: config.SecretsStoreBackend{Kind: backend.Kind}},
		}
		invalidBackend := config.SecretsStoreBackend{Kind: config.SecretsBackendKind("bogus")}
		before := cfg.Secrets.Stores["personal"]
		_, _, _, err = configedit.SetSecretsStore(cfg, "personal", configedit.SecretsStorePatch{Backend: &invalidBackend})
		if !errors.Is(err, config.ErrInvalid) {
			t.Fatalf("SetSecretsStore invalid backend error = %v, want ErrInvalid", err)
		}
		if after := cfg.Secrets.Stores["personal"]; !reflect.DeepEqual(after, before) {
			t.Fatalf("original cfg mutated on failed update: got %#v want %#v", after, before)
		}
	})

	t.Run("remove is idempotent but blocks reserved id", func(t *testing.T) {
		cfg := testConfig()
		cfg.Secrets.Stores = map[string]config.SecretsStore{
			"work": {Backend: config.SecretsStoreBackend{Kind: "file"}},
		}
		_, _, err := configedit.RemoveSecretsStore(cfg, config.LocalOSCredentialStoreID)
		if !errors.Is(err, configedit.ErrSecretsStoreReserved) {
			t.Fatalf("RemoveSecretsStore reserved error = %v, want ErrSecretsStoreReserved", err)
		}

		updated, changed, err := configedit.RemoveSecretsStore(cfg, "work")
		if err != nil {
			t.Fatalf("RemoveSecretsStore existing: %v", err)
		}
		if !changed || len(updated.Secrets.Stores) != 0 {
			t.Fatalf("RemoveSecretsStore existing = changed:%t profiles:%#v, want true/empty", changed, updated.Secrets.Stores)
		}
		if len(cfg.Secrets.Stores) != 1 {
			t.Fatalf("original cfg mutated on remove: %#v", cfg.Secrets.Stores)
		}
		updated, changed, err = configedit.RemoveSecretsStore(updated, "work")
		if err != nil {
			t.Fatalf("RemoveSecretsStore idempotent: %v", err)
		}
		if changed {
			t.Fatalf("RemoveSecretsStore idempotent changed = %t, want false", changed)
		}
	})
}

func testConfig() config.File {
	return configtest.File(
		configtest.WithoutSecrets(),
		configtest.RepositoryProfiles(
			config.RepositoryProfile{
				Profile: "work",
				Match: config.RepositoryProfileMatch{
					Host:      "github.com",
					Namespace: "rianjs",
				},
			},
			config.RepositoryProfile{
				Profile: "home",
				Match: config.RepositoryProfileMatch{
					Host:      "github.com",
					Namespace: "open-cli-collective",
				},
			},
		),
		configtest.HomeProfile(config.Profile{
			Git: config.GitConfig{
				Host:       "github.com",
				AuthMode:   config.GitAuthModePAT,
				Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/home"},
			},
			LLM: config.LLMConfig{
				Provider: config.LLMProviderAnthropic,
				Auth:     config.LLMAuthSubscription,
				Adapter:  config.LLMAdapterClaudeCLI,
			},
		}),
		configtest.Profile("work", config.Profile{
			Git: config.GitConfig{
				Host:          "github.com",
				AuthMode:      config.GitAuthModePAT,
				Credential:    config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/custom-work"},
				IdentityCache: "work-user",
			},
			ReviewerCredentials: &config.ReviewerCredentials{
				AuthMode:      config.GitAuthModePAT,
				Credential:    config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/custom-reviewer"},
				IdentityCache: "review-bot",
			},
			LLM: config.LLMConfig{
				Provider:   config.LLMProviderAnthropic,
				Auth:       config.LLMAuthAPIKey,
				Adapter:    config.LLMAdapterAnthropicAPI,
				Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/custom-llm"},
			},
			AgentSources: []string{"~/agents"},
		}),
	)
}
