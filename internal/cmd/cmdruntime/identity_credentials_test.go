package cmdruntime

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-cli-collective/cli-common/credstore"
	"github.com/open-cli-collective/cli-common/statedirtest"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/config/configtest"
)

func TestIdentityKeyResolverRefusesAnotherProfilesCredential(t *testing.T) {
	home := statedirtest.Hermetic(t)
	t.Setenv("CODEREVIEW_KEYRING_PASSPHRASE", "test-passphrase")
	cfg := configtest.File()
	cfg.Secrets.Stores["test-file"] = config.SecretsStore{Backend: config.SecretsStoreBackend{Kind: config.SecretsBackendKind(credstore.BackendFile)}}
	location := config.CredentialLocation{Store: "test-file", Name: "codereview/work-judge"}
	work := cfg.Profiles["home"]
	work.Git.Credential = location
	cfg.Profiles["work"] = work
	path := filepath.Join(home, "config.yml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}

	resolve := IdentityKeyResolver(&root.Options{ConfigPath: path, Profile: "home", Quiet: true}, false, "judge", "system_one", location)
	if _, err := resolve(context.Background()); !errors.Is(err, config.ErrInvalid) || !strings.Contains(err.Error(), "belongs to profile work") {
		t.Fatalf("resolver = %v, want config.ErrInvalid naming profile work", err)
	}
	if err := filepath.WalkDir(home, func(entry string, _ fs.DirEntry, err error) error {
		if err == nil && strings.Contains(entry, "keyring") {
			t.Errorf("the resolver opened a store: %s exists", entry)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
