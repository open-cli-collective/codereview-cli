package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// RenameProfiles moves everything recorded under each key of renames to the
// profile name it maps to, in one transaction: runs, reviewer cohorts and
// named sessions. Where the new name already has records, as after an
// interrupted rename, the moved ones are the newer: runs get the next attempt
// numbers, and a cohort or default session replaces the one there. With
// nothing recorded under the old names it changes nothing.
func (s *Store) RenameProfiles(ctx context.Context, renames map[string]string) error {
	for from, to := range renames {
		for field, value := range map[string]string{"profile": from, "new_profile": to} {
			if strings.TrimSpace(value) == "" {
				return invalidInput(field, value)
			}
		}
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("ledger: begin rename profiles: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		// Cohorts and their members change keys in separate statements.
		if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
			return fmt.Errorf("ledger: rename profiles: %w", err)
		}
		// Every set leaves its old name before one arrives at a new name, so
		// two profiles can swap names.
		for from := range renames {
			if err := moveProfile(ctx, tx, from, interimName(from)); err != nil {
				return err
			}
		}
		for from, to := range renames {
			if err := moveProfile(ctx, tx, interimName(from), to); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ledger: commit rename profiles: %w", err)
		}
		return nil
	})
}

// interimName is a name no profile can have.
func interimName(profile string) string { return "\x00" + profile }

func moveProfile(ctx context.Context, tx *sql.Tx, from, to string) error {
	for _, statement := range []string{
		// Runs whose key is taken follow the last attempt there.
		`UPDATE runs SET profile = ?2, attempt = runs.attempt + taken.last
FROM (
	SELECT pr_key, sha, base_sha, posting_identity, MAX(attempt) AS last
	FROM runs WHERE profile = ?2
	GROUP BY pr_key, sha, base_sha, posting_identity
) AS taken
WHERE runs.profile = ?1 AND runs.pr_key = taken.pr_key AND runs.sha = taken.sha
	AND runs.base_sha = taken.base_sha AND runs.posting_identity = taken.posting_identity`,
		`UPDATE runs SET profile = ?2 WHERE profile = ?1`,
		`DELETE FROM reviewer_cohorts WHERE profile = ?2 AND EXISTS (
	SELECT 1 FROM reviewer_cohorts AS moved
	WHERE moved.profile = ?1 AND moved.pr_key = reviewer_cohorts.pr_key
		AND moved.posting_identity = reviewer_cohorts.posting_identity
)`,
		`UPDATE reviewer_cohorts SET profile = ?2 WHERE profile = ?1`,
		`UPDATE reviewer_cohort_members SET profile = ?2 WHERE profile = ?1`,
	} {
		if _, err := tx.ExecContext(ctx, statement, from, to); err != nil {
			return fmt.Errorf("ledger: rename profile: %w", err)
		}
	}
	return moveNamedSessions(ctx, tx, from, to)
}

// moveNamedSessions also renames default sessions, whose names carry the
// profile. A session the user named keeps its name.
func moveNamedSessions(ctx context.Context, tx *sql.Tx, from, to string) error {
	names, err := namedSessionNames(ctx, tx, from)
	if err != nil {
		return fmt.Errorf("ledger: rename profile: list named sessions: %w", err)
	}
	for _, name := range names {
		newName, isDefault := statepaths.RenameDefaultSession(name, from, to)
		if isDefault {
			if _, err := tx.ExecContext(ctx, `DELETE FROM named_sessions WHERE name = ?`, newName); err != nil {
				return fmt.Errorf("ledger: rename profile: replace default session: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE named_sessions SET name = ?, profile = ? WHERE name = ?`, newName, to, name); err != nil {
			return fmt.Errorf("ledger: rename profile: move named session: %w", err)
		}
	}
	return nil
}

func namedSessionNames(ctx context.Context, tx *sql.Tx, profile string) (names []string, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM named_sessions WHERE profile = ?`, profile)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}
