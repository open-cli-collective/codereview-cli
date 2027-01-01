package initcmd

import (
	"fmt"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/credentials"
)

// Flags that name a profile's credentials.
const (
	gitCredentialRefFlag      = "git-credential-ref"      // #nosec G101 -- flag name, not a secret.
	reviewerCredentialRefFlag = "reviewer-credential-ref" // #nosec G101 -- flag name, not a secret.
	llmCredentialRefFlag      = "llm-credential-ref"      // #nosec G101 -- flag name, not a secret.
)

// checkDerivedCredential refuses a credential name that init derived from a
// profile name when another profile already uses that credential. A renamed
// profile keeps its credentials, so the name of a new profile can lead to the
// account of an old one. flag is the option that names the credential instead.
// Only a new profile gets a command to copy: for an existing one, init resets
// every setting the command leaves out.
func checkDerivedCredential(cfg config.File, profileName string, exists bool, flag string, location config.CredentialLocation) error {
	err := credentials.CheckOwner(cfg, profileName, location)
	if err == nil {
		return nil
	}
	if exists {
		return fmt.Errorf("%w; give this profile its own credential name: run the same command again with --%s <credential-name> added, or enter another name in the editor", err, flag)
	}
	return fmt.Errorf("%w; give this profile its own credential name: %s --profile %s init --non-interactive --%s <credential-name>", err, root.Bin, profileName, flag)
}

// checkDerivedProfileCredentials checks the credentials of profile whose names
// draft leaves open, which init derives from the profile name. cfg has the
// profile as it was before the draft.
func checkDerivedProfileCredentials(cfg config.File, profileName string, profile config.Profile, draft initDraft) error {
	_, exists := cfg.Profiles[profileName]
	exists = exists || strings.TrimSpace(draft.OriginalProfileName) != ""
	if strings.TrimSpace(draft.GitCredentialRef) == "" {
		if err := checkDerivedCredential(cfg, profileName, exists, gitCredentialRefFlag, profile.Git.Credential); err != nil {
			return err
		}
	}
	if profile.ReviewerCredentials != nil && strings.TrimSpace(draft.ReviewerCredentialRef) == "" {
		if err := checkDerivedCredential(cfg, profileName, exists, reviewerCredentialRefFlag, profile.ReviewerCredentials.Credential); err != nil {
			return err
		}
	}
	if profile.LLM.Auth == config.LLMAuthAPIKey && strings.TrimSpace(draft.LLMCredentialRef) == "" {
		return checkDerivedCredential(cfg, profileName, exists, llmCredentialRefFlag, profile.LLM.Credential)
	}
	return nil
}

// checkDerivedDefinitionCredential refuses a credential name derived from the
// name of a reusable definition when a profile other than owner already uses
// that credential. owner is the profile being edited with the definition, or
// "". current is the credential the definition has now, if any.
func checkDerivedDefinitionCredential(cfg config.File, owner string, current, derived config.CredentialLocation) error {
	if derived == current {
		return nil
	}
	if err := credentials.CheckOwner(cfg, owner, derived); err != nil {
		return fmt.Errorf("%w; enter another credential name", err)
	}
	return nil
}
