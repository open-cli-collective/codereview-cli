package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-cli-collective/cli-common/credstore"
	"github.com/open-cli-collective/cli-common/profile"
	"github.com/open-cli-collective/cli-common/profile/profilecmd"
	"github.com/open-cli-collective/cli-common/statedirtest"
	"github.com/spf13/cobra"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/configedit"
	"github.com/open-cli-collective/codereview-cli/internal/credentials"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// saveMainConfig gives the test its own home with cfg as config.yml.
func saveMainConfig(t *testing.T, cfg config.File) string {
	t.Helper()
	statedirtest.Hermetic(t)
	t.Setenv("CODEREVIEW_KEYRING_PASSPHRASE", "test-passphrase")
	path, err := config.Path()
	if err != nil {
		t.Fatalf("config Path: %v", err)
	}
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("config Save: %v", err)
	}
	return path
}

func runCR(stdin string, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(args, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestEveryCommandIsProfileFreeOrRequiresProfile(t *testing.T) {
	saveMainConfig(t, mainTestConfig())
	rootCmd, _ := buildRootCommand(strings.NewReader(""), io.Discard, io.Discard)
	var exempt []string
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if cmd != rootCmd && (cmd.PersistentPreRun != nil || cmd.PersistentPreRunE != nil) {
			t.Errorf("%s replaces the root's --profile guard", cmd.CommandPath())
		}
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
		if cmd.HasSubCommands() {
			return
		}
		if profilecmd.Exempt(cmd) {
			exempt = append(exempt, strings.TrimPrefix(cmd.CommandPath(), "cr "))
			return
		}
		err := rootCmd.PersistentPreRunE(cmd, nil)
		if !errors.Is(err, profile.ErrProfile) || exitcode.FromError(err) != exitcode.UsageError {
			t.Errorf("%s without --profile = %v, want a profile usage error", cmd.CommandPath(), err)
		}
	}
	walk(rootCmd)
	want := []string{
		"__pi-review-tool",
		"benchmark compare", "benchmark doctor", "benchmark replay", "benchmark validate",
		"catalog show", "catalog update",
		"config credential-store get", "config credential-store list", "config path", "config resolve-profile",
		"config retention get", "config retention reset", "config retention set", "config route list",
		"data prune", "data purge", "data show",
		"preview",
		"profiles add", "profiles list", "profiles remove", "profiles rename",
		"sessions delete", "sessions list", "sessions show",
		"version",
	}
	slices.Sort(exempt)
	if !slices.Equal(exempt, want) {
		t.Errorf("profile-free commands:\n got %q\nwant %q", exempt, want)
	}
}

func TestCommandGroupsOnlyPrintHelp(t *testing.T) {
	saveMainConfig(t, mainTestConfig())
	rootCmd, _ := buildRootCommand(strings.NewReader(""), io.Discard, io.Discard)
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if !cmd.HasSubCommands() {
			return
		}
		args := strings.Fields(cmd.CommandPath())[1:]
		if code, stdout, stderr := runCR("", args...); code != 0 || !strings.Contains(stdout, "Usage:") {
			t.Errorf("cr %s = %d, stderr %q, want its help", strings.Join(args, " "), code, stderr)
		}
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
}

func TestMissingAndUnknownProfileNameTheConfiguredOnes(t *testing.T) {
	saveMainConfig(t, mainTestConfig())
	// Nothing in the environment selects a profile.
	t.Setenv("CR_PROFILE", "home")
	for _, args := range [][]string{
		{"me"},
		{"--profile", "", "me"},
		{"--profile", "work", "me"},
	} {
		code, stdout, stderr := runCR("", args...)
		if code != exitcode.UsageError || stdout != "" || !strings.Contains(stderr, "profiles: home") {
			t.Errorf("cr %q = %d, stdout %q, stderr %q; want exit 2 naming home", args, code, stdout, stderr)
		}
		if strings.Contains(stderr, "codereview/home") {
			t.Errorf("cr %q names a credential: %q", args, stderr)
		}
	}
}

func TestProfileWithUnsupportedNameIsFixedByRenaming(t *testing.T) {
	cfg := mainCredentialCommandTestConfig()
	cfg.Profiles["my.work"] = cfg.Profiles["default"]
	delete(cfg.Profiles, "default")
	saveMainConfig(t, cfg)

	code, _, stderr := runCR("", "--profile", "my.work", "config", "show")
	if code != exitcode.UsageError || !strings.Contains(stderr, `cr profiles rename "my.work" <name>`) {
		t.Fatalf("exit %d, stderr %q; want the rename command", code, stderr)
	}
	if code, _, stderr := runCR("", "profiles", "rename", "my.work", "work"); code != 0 {
		t.Fatalf("rename = %d, %q", code, stderr)
	}
	code, stdout, stderr := runCR("", "--profile", "work", "config", "show")
	if code != 0 || !strings.Contains(stdout, "codereview/default") {
		t.Fatalf("show after rename = %d, %q, %q; want the same credential", code, stdout, stderr)
	}
}

func TestProfilesAddHandlesBackendLikeInit(t *testing.T) {
	saveMainConfig(t, mainTestConfig())
	for _, backend := range []string{"nonsense", "file"} {
		initCode, _, initErr := runCR("", "--backend", backend, "--profile", "by-init-"+backend, "init", "--non-interactive")
		addCode, _, addErr := runCR("", "--backend", backend, "profiles", "add", "by-add-"+backend)
		if addCode != initCode || (backend == "nonsense") != (addCode != 0) {
			t.Errorf("--backend %s: init = %d (%q), profiles add = %d (%q); want the same", backend, initCode, initErr, addCode, addErr)
		}
	}
	if _, stdout, _ := runCR("", "profiles", "list"); strings.Contains(stdout, "nonsense") {
		t.Errorf("profiles = %q, want none saved with a bad backend", stdout)
	}
}

func TestProfilesRenameMovesReviewState(t *testing.T) {
	path := saveMainConfig(t, mainCredentialCommandTestConfig())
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
			SHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), Profile: "default", PostingIdentity: "bot",
			PostMode: ledger.PostModeLive, StartedAt: time.Now(), ArtifactPath: t.TempDir(),
		})
		return err
	})
	recorded := func() (profile string) {
		t.Helper()
		withLedger(func(store *ledger.Store) error {
			run, err := store.GetRun(context.Background(), "run-1")
			profile = run.Profile
			return err
		})
		return profile
	}
	configured := func() []string {
		t.Helper()
		index, err := config.LoadProfileIndex(path)
		if err != nil {
			t.Fatal(err)
		}
		return index.Names
	}

	// A review that is still running keeps both names as they are.
	lockPath, err := layout.RunActivityLock("run-1")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := runlock.AcquireShared(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCR("", "profiles", "rename", "default", "work")
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if code != exitcode.Failure || !strings.Contains(stderr, "in progress") || recorded() != "default" || !slices.Equal(configured(), []string{"default"}) {
		t.Fatalf("rename during a review = %d, %q; run under %s, profiles %v", code, stderr, recorded(), configured())
	}

	// A refused rename moves nothing.
	if code, _, _ := runCR("", "profiles", "rename", "missing", "work"); code != exitcode.UsageError || recorded() != "default" {
		t.Fatalf("rename of a missing profile = %d, run under %s", code, recorded())
	}

	// An earlier rename stopped after it moved the records.
	withLedger(func(store *ledger.Store) error {
		_, err := store.RenameProfiles(context.Background(), map[string]string{"default": "work"})
		return err
	})
	if code, _, stderr := runCR("", "profiles", "rename", "default", "work"); code != 0 {
		t.Fatalf("rename = %d, %q", code, stderr)
	}
	if recorded() != "work" || !slices.Equal(configured(), []string{"work"}) {
		t.Fatalf("run under %s, profiles %v; want work", recorded(), configured())
	}
	if code, _, stderr := runCR("", "profiles", "rename", "work", "home"); code != 0 || recorded() != "home" {
		t.Fatalf("second rename = %d, %q, run under %s", code, stderr, recorded())
	}

	// The same rename twice at once: one does it, the other finds the old name
	// gone and leaves the records where they are.
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			code, _, _ := runCR("", "profiles", "rename", "home", "office")
			codes <- code
		}()
	}
	got := []int{<-codes, <-codes}
	if slices.Sort(got); !slices.Equal(got, []int{exitcode.Success, exitcode.UsageError}) || recorded() != "office" || !slices.Equal(configured(), []string{"office"}) {
		t.Fatalf("two renames at once = %v, run under %s, profiles %v", got, recorded(), configured())
	}
}

// The guard accepts the old name before the command waits for the rename.
func TestReviewStartedDuringARenameListsTheNewName(t *testing.T) {
	const prURL = "https://github.com/example/widget/pull/1"
	for _, args := range [][]string{{"review", "--dry-run", prURL}, {"preflight", prURL}, {"respond", "--dry-run", prURL}} {
		t.Run(args[0], func(t *testing.T) {
			path := saveMainConfig(t, mainCredentialCommandTestConfig())
			type outcome struct {
				code   int
				stderr string
			}
			done := make(chan outcome, 1)
			current := func() error { return nil }
			if err := datalifecycle.RenameProfiles(context.Background(), nil, map[string]string{"default": "work"}, current, func() error {
				go func() {
					code, _, stderr := runCR("", append([]string{"--profile", "default"}, args...)...)
					done <- outcome{code, stderr}
				}()
				select {
				case got := <-done:
					t.Errorf("command ended during the rename: %d, %q", got.code, got.stderr)
					done <- got
				case <-time.After(300 * time.Millisecond):
				}
				return config.Edit(path, nil, func(cfg *config.File) error {
					renamed, _, err := configedit.RenameProfile(*cfg, "default", "work")
					*cfg = renamed
					return err
				})
			}); err != nil {
				t.Fatal(err)
			}
			if got := <-done; got.code != exitcode.UsageError || !strings.Contains(got.stderr, `"default"`) || !strings.Contains(got.stderr, "profiles: work") || !strings.Contains(got.stderr, "pass the new name, or another profile, to --profile") {
				t.Errorf("command after the rename = %d, %q; want exit 2 naming default, listing work and pointing to --profile", got.code, got.stderr)
			}
		})
	}
}

func TestProfilesUsageErrorsExitTwo(t *testing.T) {
	saveMainConfig(t, mainTestConfig())
	for _, args := range [][]string{
		{"profiles", "use", "home"},
		{"profiles", "add"},
		{"profiles", "add", "home"},
		{"profiles", "add", "bad.name"},
		{"profiles", "list", "extra"},
		{"profiles", "rename", "home"},
		{"profiles", "rename", "missing", "work"},
		{"profiles", "rename", "home", "home"},
		{"profiles", "remove", "--force", "missing"},
	} {
		if code, _, stderr := runCR("", args...); code != exitcode.UsageError {
			t.Errorf("cr %q = %d, %q; want exit 2", args, code, stderr)
		}
	}
}

func TestProfilesLifecycle(t *testing.T) {
	statedirtest.Hermetic(t)
	if code, _, stderr := runCR("", "profiles", "list"); code != 0 || !strings.Contains(stderr, "cr profiles add <name>") {
		t.Fatalf("list without a config = %d, %q", code, stderr)
	}
	code, stdout, stderr := runCR("", "profiles", "add", "work")
	if code != 0 || stdout != "" {
		t.Fatalf("add = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if want := "cr --profile work set-credential --store local-os --name codereview/work --key git_token --stdin"; !strings.Contains(stderr, want) {
		t.Fatalf("add stderr = %q, want %q", stderr, want)
	}
	if code, _, stderr := runCR("", "--profile", "work", "config", "route", "set", "--host", "github.com", "--namespace", "example"); code != 0 {
		t.Fatalf("route set = %d, %q", code, stderr)
	}
	if code, _, stderr := runCR("", "profiles", "rename", "work", "home"); code != 0 {
		t.Fatalf("rename = %d, %q", code, stderr)
	}
	if _, stdout, _ := runCR("", "profiles", "list", "--json"); !strings.Contains(stdout, "profile-list/v1") || !strings.Contains(stdout, `"home"`) || strings.Contains(stdout, `"work"`) {
		t.Fatalf("list --json = %q", stdout)
	}
	if _, stdout, _ := runCR("", "config", "resolve-profile", "https://github.com/example/widget/pull/1"); !strings.Contains(stdout, "Resolved profile: home") {
		t.Fatalf("resolve-profile after rename = %q, want home", stdout)
	}
	// The renamed profile still holds codereview/work, so a new work profile
	// must not take it over. The command in the error adds it.
	remedy := "cr --profile work init --non-interactive --git-credential-ref <credential-name>"
	if code, _, stderr := runCR("", "profiles", "add", "work"); code != exitcode.UsageError || !strings.Contains(stderr, "belongs to profile home") || !strings.Contains(stderr, remedy) {
		t.Fatalf("add work again = %d, %q, want %q", code, stderr, remedy)
	}
	args := strings.Fields(strings.Replace(remedy, "<credential-name>", "codereview/work-2", 1))[1:]
	if code, _, stderr := runCR("", args...); code != 0 {
		t.Fatalf("cr %q = %d, %q", args, code, stderr)
	}
}

func TestProfilesRemoveDeletesOnlyItsOwnCredentials(t *testing.T) {
	cfg := mainCredentialCommandTestConfig()
	cfg.ReviewerEntities = map[string]config.ReviewerEntity{"bot": {
		Host: "github.com", AuthMode: config.GitAuthModePAT, IdentityCache: "bot",
		Credential: config.CredentialLocation{Store: "test-file", Name: "codereview/bot"},
	}}
	withReviewer := func(git string) config.Profile {
		p := cfg.Profiles["default"]
		p.Git.Credential.Name = git
		p.Reviewer = config.ProfileReviewer{Kind: config.ProfileReviewerKindEntity, Entity: "bot"}
		return p
	}
	cfg.Profiles = map[string]config.Profile{"home": withReviewer("codereview/home"), "work": withReviewer("codereview/work")}
	cfg.RepositoryProfiles = []config.RepositoryProfile{
		{Profile: "work", Match: config.RepositoryProfileMatch{Host: "github.com", Namespace: "example"}},
	}
	path := saveMainConfig(t, cfg)

	store, err := credstore.Open(credentials.ServiceName, &credstore.Options{AllowedKeys: credentials.AllowedKeys(), Backend: credstore.BackendFile})
	if err != nil {
		t.Fatalf("open file store: %v", err)
	}
	defer store.Close()
	for _, name := range []string{"home", "work", "bot"} {
		if err := store.Set(name, credentials.GitTokenKey, "token-"+name); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	present := func(name string) bool {
		t.Helper()
		ok, err := store.Exists(name, credentials.GitTokenKey)
		if err != nil {
			t.Fatalf("Exists %s: %v", name, err)
		}
		return ok
	}

	if code, _, stderr := runCR("n\n", "profiles", "remove", "work"); code != exitcode.Failure || !present("work") {
		t.Fatalf("declined remove = %d, %q; want exit 1 and nothing deleted", code, stderr)
	}
	code, _, stderr := runCR("", "profiles", "remove", "--force", "work")
	if code != 0 || !strings.Contains(stderr, "kept credential codereview/bot") {
		t.Fatalf("remove = %d, %q", code, stderr)
	}
	if present("work") || !present("home") || !present("bot") {
		t.Fatalf("credentials after remove: work %v, home %v, bot %v", present("work"), present("home"), present("bot"))
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := got.Profiles["work"]; ok || len(got.Profiles) != 1 || len(got.RepositoryProfiles) != 0 {
		t.Fatalf("config after remove: profiles %v, routes %v", got.Profiles, got.RepositoryProfiles)
	}
	if got.ReviewerEntities["bot"].IdentityCache != "bot" {
		t.Fatal("remove dropped the identity of a reviewer another profile uses")
	}

	// The last profile goes too, and the rest of the config stays readable.
	if code, _, stderr := runCR("", "profiles", "remove", "--force", "home"); code != 0 || present("home") || present("bot") {
		t.Fatalf("remove last = %d, %q", code, stderr)
	}
	if code, _, stderr := runCR("", "config", "credential-store", "get", "test-file"); code != 0 {
		t.Fatalf("credential-store get after the last remove = %d, %q", code, stderr)
	}
}

func TestOneStorageUnderTwoStoreIDsIsOneCredential(t *testing.T) {
	cfg := mainCredentialCommandTestConfig()
	cfg.Secrets.Stores["second-id"] = cfg.Secrets.Stores["test-file"]
	home := cfg.Profiles["default"]
	home.Git.Credential.Store = "second-id"
	cfg.Profiles["home"] = home
	saveMainConfig(t, cfg)
	store, err := credstore.Open(credentials.ServiceName, &credstore.Options{AllowedKeys: credentials.AllowedKeys(), Backend: credstore.BackendFile})
	if err != nil {
		t.Fatalf("open file store: %v", err)
	}
	defer store.Close()
	if err := store.Set("default", credentials.GitTokenKey, "first"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	stored := func() string {
		t.Helper()
		value, err := store.Get("default", credentials.GitTokenKey)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		return value
	}

	code, _, stderr := runCR("second", "--profile", "home", "set-credential", "--store", "second-id", "--name", "codereview/default", "--key", "git_token", "--stdin", "--overwrite")
	if code != exitcode.UsageError || !strings.Contains(stderr, "used by profile default") || stored() != "first" {
		t.Fatalf("set-credential = %d, %q, stored %q; want it refused", code, stderr, stored())
	}
	code, _, stderr = runCR("", "profiles", "remove", "--force", "home")
	if code != 0 || !strings.Contains(stderr, "kept credential codereview/default in store second-id") || stored() != "first" {
		t.Fatalf("remove = %d, %q, stored %q; want the credential kept", code, stderr, stored())
	}
}

func TestProfilesRemoveKeepsProfileWhenCredentialDeleteFails(t *testing.T) {
	path := saveMainConfig(t, mainCredentialCommandTestConfig())
	t.Setenv("CODEREVIEW_KEYRING_PASSPHRASE", "")
	code, _, stderr := runCR("", "profiles", "remove", "--force", "default")
	if code == 0 || !strings.Contains(stderr, "still configured") {
		t.Fatalf("remove = %d, %q; want a failure that keeps the profile", code, stderr)
	}
	index, err := config.LoadProfileIndex(path)
	if err != nil || !slices.Equal(index.Names, []string{"default"}) {
		t.Fatalf("profiles = %v, %v", index.Names, err)
	}
}

func TestProfilesAddConcurrently(t *testing.T) {
	statedirtest.Hermetic(t)
	names := []string{"a", "b", "c", "d"}
	done := make(chan string, len(names))
	for _, name := range names {
		go func() {
			if code, _, stderr := runCR("", "profiles", "add", name); code != 0 {
				done <- stderr
				return
			}
			done <- ""
		}()
	}
	for range names {
		if msg := <-done; msg != "" {
			t.Errorf("add: %s", msg)
		}
	}
	if _, stdout, _ := runCR("", "profiles", "list"); stdout != "a\nb\nc\nd\n" {
		t.Fatalf("list = %q, want every added profile", stdout)
	}
}

func TestSetCredentialRefusesAnotherProfilesCredential(t *testing.T) {
	cfg := mainCredentialCommandTestConfig()
	home := cfg.Profiles["default"]
	home.Git.Credential.Name = "codereview/home"
	cfg.Profiles["home"] = home
	path := saveMainConfig(t, cfg)

	code, _, stderr := runCR("secret-value", "--profile", "home", "set-credential", "--store", "test-file", "--name", "codereview/default", "--key", "git_token", "--stdin")
	if code != exitcode.UsageError || !strings.Contains(stderr, "belongs to profile default") {
		t.Fatalf("set-credential = %d, %q", code, stderr)
	}
	if entries, err := filepath.Glob(filepath.Join(filepath.Dir(path), "keyring", "*")); err != nil || len(entries) != 0 {
		t.Fatalf("store entries = %v, %v; want none", entries, err)
	}
}

func TestBrokenConfigIsReportedAsItself(t *testing.T) {
	path := saveMainConfig(t, mainTestConfig())
	if err := os.WriteFile(path, []byte("profiles: [broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCR("", "--profile", "home", "me")
	if code != exitcode.UsageError || !strings.Contains(stderr, "parse "+path) {
		t.Fatalf("me = %d, %q; want the config error", code, stderr)
	}
	if code, _, stderr := runCR("", "profiles", "list"); code == 0 {
		t.Fatalf("list on a broken config = 0, %q", stderr)
	}
}
