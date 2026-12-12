package initcmd

import (
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/configedit"
	"github.com/open-cli-collective/codereview-cli/internal/credentials"
)

// renamedWorkConfig is the config after profile work, with every credential
// slot filled from its name, was renamed to home.
func renamedWorkConfig(t *testing.T) config.File {
	t.Helper()
	work := basicProfile("work")
	work.ReviewerCredentials = &config.ReviewerCredentials{
		AuthMode:   config.GitAuthModePAT,
		Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/work-reviewer"},
	}
	work.LLM = config.LLMConfig{
		Provider: config.LLMProviderAnthropic, Auth: config.LLMAuthAPIKey, Adapter: config.LLMAdapterAnthropicAPI,
		Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/work-llm"},
	}
	renamed, _, err := configedit.RenameProfile(config.Normalize(config.File{Profiles: map[string]config.Profile{"work": work}}), "work", "home")
	if err != nil {
		t.Fatal(err)
	}
	return renamed
}

func TestInteractiveInitRefusesARenamedProfilesCredentials(t *testing.T) {
	cfg := renamedWorkConfig(t)
	own := initDraft{
		ProfileName: "work", GitHost: "github.com", GitAuth: string(config.GitAuthModePAT),
		GitCredentialRef: "codereview/work-2", ReviewerEnabled: true, ReviewerAuth: string(config.GitAuthModePAT),
		ReviewerCredentialRef: "codereview/work-2-reviewer", LLMProvider: string(config.LLMProviderAnthropic),
		LLMAuth: string(config.LLMAuthAPIKey), LLMAdapter: string(config.LLMAdapterAnthropicAPI), LLMCredentialRef: "codereview/work-2-llm",
	}
	build := func(draft initDraft) error {
		_, err := buildInteractiveInitWorkspace(&cobra.Command{}, &root.Options{}, initOptions{}, initDeps{}, filepath.Join(t.TempDir(), "config.yml"), cfg, draft)
		return err
	}
	if err := build(own); err != nil {
		t.Fatalf("a profile with its own credentials = %v", err)
	}
	for flag, clear := range map[string]func(*initDraft){
		"--git-credential-ref":      func(d *initDraft) { d.GitCredentialRef = "" },
		"--reviewer-credential-ref": func(d *initDraft) { d.ReviewerCredentialRef = "" },
		"--llm-credential-ref":      func(d *initDraft) { d.LLMCredentialRef = "" },
	} {
		draft := own
		clear(&draft)
		err := build(draft)
		want := "cr --profile work init --non-interactive " + flag + " <credential-name>"
		if exitcode.FromError(err) != exitcode.UsageError || !strings.Contains(err.Error(), "belongs to profile home") || !strings.Contains(err.Error(), want) {
			t.Errorf("a derived name for %s = %v, want a usage error with %q", flag, err, want)
		}
	}

	// The renamed profile itself may leave the names open.
	home := own
	home.OriginalProfileName, home.ProfileName = "home", "work"
	home.GitCredentialRef, home.ReviewerCredentialRef, home.LLMCredentialRef = "", "", ""
	if err := build(home); err != nil {
		t.Errorf("renaming the profile back = %v", err)
	}
}

func TestInitEditorsRefuseADerivedNameAnotherProfileUses(t *testing.T) {
	cfg := renamedWorkConfig(t)

	t.Run("review profile", func(t *testing.T) {
		editor := newTestInitProfileV2EditorWithRuntimeAndModelMap("work", "", map[string]initLLMRuntimeDraft{"anthropic": {
			Name: "anthropic", Preset: initLLMRuntimePresetAnthropicAPIKey, Provider: config.LLMProviderAnthropic,
			Auth: config.LLMAuthAPIKey, Adapter: config.LLMAdapterAnthropicAPI, CredentialStore: config.LocalOSCredentialStoreID,
		}}, "anthropic")
		editor.config = cfg
		model := newInitProfileV2ReadOnlyModel(editor, 160, 40)
		if _, err := model.validatedDraft(); !errors.Is(err, config.ErrInvalid) {
			t.Errorf("draft with codereview/work-llm = %v, want config.ErrInvalid", err)
		}
		model = focusInitProfileV2Field(t, model, initProfileV2FieldLLMCredentialName)
		model = updateInitProfileV2ReadOnlyModel(t, model, tea.KeyMsg{Type: tea.KeyCtrlU})
		model = typeInitProfileV2Text(t, model, "codereview/work-2-llm")
		if _, err := model.validatedDraft(); err != nil {
			t.Errorf("draft with another name = %v", err)
		}
	})

	t.Run("repository access", func(t *testing.T) {
		ctx := initPromptContext{ExistingConfig: cfg, ProbeCredentialStatus: func(ref config.CredentialRef) (initReviewerCredentialStatus, bool) {
			return initReviewerCredentialStatus{Ref: ref}, true
		}}
		model := newInitLinearEditorModel(initRepositoryAccessLinearEditor(ctx, initDraft{}), 160, 40)
		model = focusInitLinearField(t, model, initRepositoryAccessFieldSelection)
		model.selectFieldValue(initRepositoryAccessFieldSelection, initConfigureNewRepositoryAccessSelection)
		initRepositoryAccessSyncFields(&model, ctx)
		model = focusInitLinearField(t, model, initRepositoryAccessFieldName)
		model = updateInitLinearEditorModel(t, model, tea.KeyMsg{Type: tea.KeyCtrlU})
		model = typeInitLinearText(t, model, "work")
		if err := validateRepositoryAccessDocument(ctx, model.document); !errors.Is(err, config.ErrInvalid) {
			t.Errorf("repository access work = %v, want config.ErrInvalid", err)
		}
	})

	t.Run("definitions with an open name", func(t *testing.T) {
		session := initSessionDraft{cfg: cfg}
		if _, err := stageStandaloneInteractiveInitRepositoryAccess(session, initDraft{RepositoryAccessName: "work", GitHost: "github.com"}); !errors.Is(err, config.ErrInvalid) {
			t.Errorf("repository access = %v, want config.ErrInvalid", err)
		}
		if _, err := stageStandaloneInteractiveInitReviewerEntity(session, initOptions{gitHost: "github.com"}, initDraft{
			ActionTarget: "work-llm", ReviewerEnabled: true, ReviewerAuth: string(config.GitAuthModePAT),
		}); !errors.Is(err, config.ErrInvalid) {
			t.Errorf("reviewer entity = %v, want config.ErrInvalid", err)
		}
	})
}

func TestInteractiveInitSessionTracksRenames(t *testing.T) {
	session := initSessionDraft{originalCfg: config.File{Profiles: map[string]config.Profile{
		"a": basicProfile("a"), "b": basicProfile("b"), "c": basicProfile("c"),
	}}}
	for _, step := range [][2]string{{"b", "tmp"}, {"a", "b"}, {"tmp", "a"}, {"c", "d"}, {"", "c"}} {
		session = recordTouchedProfile(session, step[1], step[0])
	}
	if got, want := renamedProfiles(session), map[string]string{"a": "b", "b": "a", "c": "d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("renames = %v, want %v", got, want)
	}
	if previous := touchedInteractiveInitPreviousProfile(session, "c"); previous != nil {
		t.Errorf("a new profile named c has the previous profile %#v, want none", previous)
	}
}

func TestInitRefusesToWriteACredentialReachedThroughAnotherStoreID(t *testing.T) {
	cfg := config.File{
		Secrets: config.SecretsConfig{Stores: map[string]config.SecretsStore{
			"first":  {Backend: config.SecretsStoreBackend{Kind: "file"}},
			"second": {Backend: config.SecretsStoreBackend{Kind: "file"}},
		}},
		Profiles: map[string]config.Profile{"work": basicProfile("team"), "home": basicProfile("team")},
	}
	for name, store := range map[string]string{"work": "first", "home": "second"} {
		profile := cfg.Profiles[name]
		profile.Git.Credential.Store = store
		cfg.Profiles[name] = profile
	}
	resolved, err := credentials.ResolveCredentialStore(cfg, "second")
	if err != nil {
		t.Fatal(err)
	}
	ref := config.CredentialRef{Purpose: "git", Store: "second", Ref: "codereview/team", Mode: string(config.GitAuthModePAT)}
	err = applyInitApplicationPlan(&root.Options{Stdout: io.Discard, Stderr: io.Discard}, initDeps{
		openResolvedStore: func(credentials.ResolvedSecretsStore, string, bool, config.File) (initStore, error) {
			t.Error("store opened")
			return newFakeInitStore(nil), nil
		},
		saveConfig: func(string, config.File) error { t.Error("config saved"); return nil },
	}, initApplicationPlan{
		cfg:            cfg,
		credentialPlan: []initCredentialPlanEntry{{Ref: ref, SecretsStore: resolved}},
		writes:         map[string]map[string]string{ref.Ref: {credentials.GitTokenKey: "token"}},
	})
	if !errors.Is(err, config.ErrInvalid) || !strings.Contains(err.Error(), "used by profile work") {
		t.Errorf("apply = %v, want config.ErrInvalid naming profile work", err)
	}
}
