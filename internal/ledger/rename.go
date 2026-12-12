package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// profileTables are the tables with a profile column, parents first. A rename
// moves all of them.
var profileTables = []string{"runs", "reviewer_cohorts", "reviewer_cohort_members", "named_sessions"}

// ProfileRename undoes one RenameProfiles.
type ProfileRename struct {
	store *Store
	names []string
	runs  []renamedRun
	// rows holds what the other tables had under names.
	rows map[string][]tableRow
}

// renamedRun is the key a run had before the rename.
type renamedRun struct {
	id, profile string
	attempt     int
}

// tableRow is one row as read, by column.
type tableRow struct {
	columns []string
	values  []any
}

// RenameProfiles moves everything recorded under each key of renames to the
// profile name it maps to, in one transaction: runs, reviewer cohorts and
// named sessions. Where the new name already has records, as after an
// interrupted rename, the moved ones are the newer: runs get the next attempt
// numbers, and a cohort or default session replaces the one there. With
// nothing recorded under the old names it changes nothing.
//
// The result undoes the move. It is valid only while nothing else writes under
// any of the names.
func (s *Store) RenameProfiles(ctx context.Context, renames map[string]string) (*ProfileRename, error) {
	names := map[string]bool{}
	for from, to := range renames {
		for field, value := range map[string]string{"profile": from, "new_profile": to} {
			if strings.TrimSpace(value) == "" {
				return nil, invalidInput(field, value)
			}
			names[value] = true
		}
	}
	renamed := &ProfileRename{store: s, names: slices.Sorted(maps.Keys(names)), rows: map[string][]tableRow{}}
	err := s.renameTx(ctx, func(tx *sql.Tx) error {
		if err := renamed.record(ctx, tx, renames); err != nil {
			return err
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
		return nil
	})
	if err != nil {
		return nil, err
	}
	return renamed, nil
}

func (s *Store) renameTx(ctx context.Context, change func(*sql.Tx) error) error {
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
		if err := change(tx); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ledger: commit rename profiles: %w", err)
		}
		return nil
	})
}

// record reads what the move is about to change.
func (r *ProfileRename) record(ctx context.Context, tx *sql.Tx, renames map[string]string) error {
	for from := range renames {
		runs, err := profileRows(ctx, tx, `SELECT run_id, attempt FROM runs WHERE profile = ?`, from)
		if err != nil {
			return err
		}
		for _, row := range runs {
			run := renamedRun{profile: from}
			id, isText := row.values[0].(string)
			attempt, isInt := row.values[1].(int64)
			if !isText || !isInt {
				return fmt.Errorf("ledger: rename profile: unexpected run key %v", row.values)
			}
			run.id, run.attempt = id, int(attempt)
			r.runs = append(r.runs, run)
		}
	}
	for _, table := range profileTables[1:] {
		for _, name := range r.names {
			// #nosec G202 -- table is one of the constants in profileTables.
			rows, err := profileRows(ctx, tx, `SELECT * FROM `+table+` WHERE profile = ?`, name)
			if err != nil {
				return err
			}
			r.rows[table] = append(r.rows[table], rows...)
		}
	}
	return nil
}

func profileRows(ctx context.Context, tx *sql.Tx, query, profile string) (found []tableRow, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("ledger: rename profile: read current records: %w", err)
		}
	}()
	rows, err := tx.QueryContext(ctx, query, profile)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		row := tableRow{columns: columns, values: make([]any, len(columns))}
		into := make([]any, len(columns))
		for i := range row.values {
			into[i] = &row.values[i]
		}
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		found = append(found, row)
	}
	return found, rows.Err()
}

// Undo puts back exactly the records the rename moved or replaced, in one
// transaction. Records it left alone stay as they are. What a prune deleted in
// the meantime stays deleted.
func (r *ProfileRename) Undo(ctx context.Context) error {
	return r.store.renameTx(ctx, func(tx *sql.Tx) error {
		// Through interim names again, so no two runs share a key on the way.
		for _, run := range r.runs {
			if _, err := tx.ExecContext(ctx, `UPDATE runs SET profile = ?, attempt = ? WHERE run_id = ?`, interimName(run.profile), run.attempt, run.id); err != nil {
				return fmt.Errorf("ledger: undo profile rename: %w", err)
			}
		}
		for _, run := range r.runs {
			if _, err := tx.ExecContext(ctx, `UPDATE runs SET profile = ? WHERE run_id = ?`, run.profile, run.id); err != nil {
				return fmt.Errorf("ledger: undo profile rename: %w", err)
			}
		}
		for _, table := range profileTables[1:] {
			for _, name := range r.names {
				// #nosec G202 -- table is one of the constants in profileTables.
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE profile = ?`, name); err != nil {
					return fmt.Errorf("ledger: undo profile rename: %w", err)
				}
			}
			for _, row := range r.rows[table] {
				if err := row.insert(ctx, tx, table); err != nil {
					return fmt.Errorf("ledger: undo profile rename: %w", err)
				}
			}
		}
		return nil
	})
}

// insert writes the row back, unless it belongs to a pull request that is gone.
func (r tableRow) insert(ctx context.Context, tx *sql.Tx, table string) error {
	values := r.values
	// #nosec G202 -- table and columns come from the schema.
	statement := `INSERT INTO ` + table + ` (` + strings.Join(r.columns, ", ") + `) SELECT ` +
		strings.TrimSuffix(strings.Repeat("?, ", len(values)), ", ")
	if key := slices.Index(r.columns, "pr_key"); key >= 0 {
		statement += ` WHERE EXISTS (SELECT 1 FROM prs WHERE pr_key = ?)`
		values = append(slices.Clone(values), values[key])
	}
	_, err := tx.ExecContext(ctx, statement, values...)
	return err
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
