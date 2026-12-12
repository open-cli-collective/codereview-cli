package initcmd

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/open-cli-collective/cli-common/statedirtest"
	"github.com/spf13/cobra"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/configedit"
	"github.com/open-cli-collective/codereview-cli/internal/credentials"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// renamedWorkConfig is the config after profile work, with every credential
// slot filled from its name, was renamed to home.
func renamedWorkConfig(t *testing.T) config.File {
	t.Helper()
	return renamedConfig(t, "codereview/work-llm")
}

// renamedConfig is renamedWorkConfig with another LLM credential.
func renamedConfig(t *testing.T, llmCredential string) config.File {
	t.Helper()
	work := basicProfile("work")
	work.ReviewerCredentials = &config.ReviewerCredentials{
		AuthMode:   config.GitAuthModePAT,
		Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/work-reviewer"},
	}
	work.LLM = config.LLMConfig{
		Provider: config.LLMProviderAnthropic, Auth: config.LLMAuthAPIKey, Adapter: config.LLMAdapterAnthropicAPI,
		Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: llmCredential},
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

	// An existing profile gets no command: run as printed, it would reset the
	// settings the command does not name.
	for _, existing := range []string{"work", "other"} {
		cfg = renamedWorkConfig(t)
		cfg.Profiles[existing] = basicProfile(existing)
		draft := own
		draft.OriginalProfileName, draft.LLMCredentialRef = existing, ""
		err := build(draft)
		want := "run the same command again with --llm-credential-ref <credential-name> added, or enter another name in the editor"
		if exitcode.FromError(err) != exitcode.UsageError || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "init --non-interactive") {
			t.Errorf("a derived name for existing profile %s = %v, want %q", existing, err, want)
		}
	}
	cfg = renamedWorkConfig(t)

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

func TestInitLLMRuntimesRefuseADerivedNameAnotherProfileUses(t *testing.T) {
	t.Run("standalone runtime", func(t *testing.T) {
		draft := initDraft{
			LLMProvider: string(config.LLMProviderOpenAI), LLMAuth: string(config.LLMAuthAPIKey), LLMAdapter: string(config.LLMAdapterOpenAIAPI),
		}
		for name, refused := range map[string]bool{"codereview/openai-api-key": true, "codereview/work-llm": false} {
			next, err := stageStandaloneInteractiveInitLLMRuntime(initSessionDraft{cfg: renamedConfig(t, name)}, draft)
			if refused && (!errors.Is(err, config.ErrInvalid) || !strings.Contains(err.Error(), "belongs to profile home")) {
				t.Errorf("runtime with %s in use = %v, want a refusal naming profile home", name, err)
			}
			if !refused && (err != nil || next.cfg.LLMRuntimes["openai-api-key"].Credential.Name != "codereview/openai-api-key") {
				t.Errorf("runtime with its own credential = %#v, %v", next.cfg.LLMRuntimes, err)
			}
		}
	})

	t.Run("replacement for a deleted runtime", func(t *testing.T) {
		replacement := initLLMRuntimeDraft{
			Provider: config.LLMProviderOpenAI, Auth: config.LLMAuthAPIKey, Adapter: config.LLMAdapterOpenAIAPI,
			CredentialStore: config.LocalOSCredentialStoreID,
		}
		for name, refused := range map[string]bool{"codereview/replacement-llm": true, "codereview/work-llm": false} {
			session := initSessionDraft{cfg: renamedConfig(t, name)}
			session.cfg.Profiles["other"] = basicProfile("other")
			_, runtimeNames := buildInitLLMRuntimeInventory(session.cfg)
			_, err := deleteInteractiveInitLLMRuntime(session, runtimeNames["other"], replacement)
			if refused && (!errors.Is(err, config.ErrInvalid) || !strings.Contains(err.Error(), "belongs to profile home")) {
				t.Errorf("replacement with %s in use = %v, want a refusal naming profile home", name, err)
			}
			if !refused && err != nil {
				t.Errorf("replacement with its own credential = %v", err)
			}
		}
	})

	t.Run("runtime editor", func(t *testing.T) {
		const derived = "codereview/openai-api-key"
		for name, refused := range map[string]bool{derived: true, "codereview/work-llm": false} {
			cfg := renamedConfig(t, name)
			work := basicProfile("work")
			cfg.Profiles["work"] = work
			ctx := initPromptContext{RequestedProfileName: "work", ExistingProfileName: "work", ExistingProfile: &work, ExistingConfig: cfg}
			seed := seedInteractiveInitDraft("work", "work", &work)
			model := newInitLinearEditorModel(initLLMRuntimeLinearEditor(ctx, seed, func(initLLMRuntimePreset) string { return "" }), 160, 60)
			model = selectInitLinearFieldValue(t, model, initLLMRuntimeFieldSelection, string(initLLMRuntimePresetOpenAIAPIKey))
			if got := model.document.fieldValue(initLLMRuntimeFieldCredentialName); got != derived {
				t.Fatalf("derived credential name = %q, want %q", got, derived)
			}
			err := validateLLMRuntimeLinearDocument(ctx, model.document)
			if refused != errors.Is(err, config.ErrInvalid) || !refused && err != nil {
				t.Errorf("runtime with home using %s = %v, want refused %v", name, err, refused)
			}
			model.setFieldValue(initLLMRuntimeFieldCredentialName, "codereview/work-2-llm")
			if err := validateLLMRuntimeLinearDocument(ctx, model.document); err != nil {
				t.Errorf("runtime with another name = %v", err)
			}
			// The profile being edited may use its own credential.
			ctx.ExistingProfileName = "home"
			model.setFieldValue(initLLMRuntimeFieldCredentialName, derived)
			if err := validateLLMRuntimeLinearDocument(ctx, model.document); err != nil {
				t.Errorf("runtime of profile home = %v", err)
			}
		}
	})
}

func TestInitReviewerEntityEditorRefusesADerivedNameAnotherProfileUses(t *testing.T) {
	cfg := renamedWorkConfig(t)
	work := basicProfile("work")
	cfg.Profiles["work"] = work
	ctx := initPromptContext{RequestedProfileName: "work", ExistingProfileName: "work", ExistingProfile: &work, ExistingConfig: cfg}
	for _, standalone := range []bool{false, true} {
		ctx.StandaloneReviewerEntityMode = standalone
		seed := seedInteractiveInitDraft("work", "work", &work)
		model := newInitLinearEditorModel(initReviewerEntityLinearEditor(ctx, seed), 120, 40)
		model = selectInitLinearFieldValue(t, model, initReviewerEntityFieldSelection, string(initReviewerEntityKindPAT))
		draftFor := func(label string) error {
			t.Helper()
			model.setFieldValue(initReviewerEntityFieldLabel, label)
			model.afterFieldChange(model.document.fieldIndexByID(initReviewerEntityFieldLabel))
			if got, want := model.document.fieldValue(initReviewerEntityFieldSecretLocation), "codereview/"+label+"-reviewer"; got != want {
				t.Fatalf("derived credential name = %q, want %q", got, want)
			}
			_, err := initReviewerEntityDraftFromDocument(ctx, seed, model.document)
			return err
		}
		if err := draftFor("work"); !errors.Is(err, config.ErrInvalid) || !strings.Contains(err.Error(), "belongs to profile home") {
			t.Errorf("reviewer work (standalone %v) = %v, want a refusal naming profile home", standalone, err)
		}
		if err := draftFor("spare"); errors.Is(err, config.ErrInvalid) {
			t.Errorf("reviewer spare (standalone %v) = %v", standalone, err)
		}
	}
}

// recordReviewRun records a run of profile in the ledger and returns a reader of
// the run's profile.
func recordReviewRun(t *testing.T, profile string) func() string {
	t.Helper()
	statedirtest.Hermetic(t)
	layout, err := statepaths.DefaultLayoutEnsured()
	if err != nil {
		t.Fatal(err)
	}
	withLedger := func(use func(*ledger.Store) error) {
		t.Helper()
		store, err := ledger.Open(context.Background(), layout.LedgerDB())
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(use(store), store.Close()); err != nil {
			t.Fatal(err)
		}
	}
	withLedger(func(store *ledger.Store) error {
		_, err := store.AllocateRun(context.Background(), ledger.AllocateRunParams{
			PRKey: "github.com_example_widget_1", PRURL: "https://github.com/example/widget/pull/1", RunID: "run-1",
			SHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), Profile: profile, PostingIdentity: "bot",
			PostMode: ledger.PostModeLive, StartedAt: time.Now(), ArtifactPath: t.TempDir(),
		})
		return err
	})
	return func() (recorded string) {
		t.Helper()
		withLedger(func(store *ledger.Store) error {
			run, err := store.GetRun(context.Background(), "run-1")
			recorded = run.Profile
			return err
		})
		return recorded
	}
}

func TestInteractiveInitRenameLeavesReviewStateWhenTheConfigChanged(t *testing.T) {
	recorded := recordReviewRun(t, "work")
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := config.Save(path, config.File{Profiles: map[string]config.Profile{"work": basicProfile("work")}}); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	renamed, _, err := configedit.RenameProfile(loaded, "work", "home")
	if err != nil {
		t.Fatal(err)
	}
	apply := func() error {
		return applyInteractiveInitSessionPlan(context.Background(), &root.Options{Stdout: io.Discard, Stderr: io.Discard}, defaultInitDeps(), initSessionPlan{
			path: path, originalCfg: loaded, cfg: renamed, renames: map[string]string{"work": "home"},
		})
	}
	// Another process saves the config after this session loaded it.
	other := loaded
	other.Profiles = map[string]config.Profile{"work": loaded.Profiles["work"], "spare": basicProfile("spare")}
	if err := config.Save(path, other); err != nil {
		t.Fatal(err)
	}
	if err := apply(); !errors.Is(err, config.ErrChanged) || recorded() != "work" {
		t.Fatalf("rename over a changed config = %v, run under %q; want config.ErrChanged and work", err, recorded())
	}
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
	err = applyInitApplicationPlan(context.Background(), &root.Options{Stdout: io.Discard, Stderr: io.Discard}, initDeps{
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
