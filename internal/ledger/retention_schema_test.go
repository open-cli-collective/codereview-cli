package ledger

import "testing"

// Prune deletes the parent run. A new run-owned table must disappear with it.
func TestRunReferencesCascadeOnPrune(t *testing.T) {
	store := openStore(t)
	var enabled bool
	if err := store.db.QueryRow("PRAGMA foreign_keys").Scan(&enabled); err != nil || !enabled {
		t.Fatalf("foreign_keys = %v, err = %v", enabled, err)
	}
	rows, err := store.db.Query(`SELECT m.name FROM sqlite_master AS m
 JOIN pragma_table_info(m.name) AS c
 WHERE m.type='table' AND m.name <> 'runs' AND c.name='run_id'
 AND NOT EXISTS (
 SELECT 1 FROM pragma_foreign_key_list(m.name) AS fk
 WHERE fk."from"='run_id' AND fk."table"='runs'
 AND fk."to"='run_id' AND fk.on_delete='CASCADE')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		t.Errorf("%s.run_id needs REFERENCES runs(run_id) ON DELETE CASCADE", name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
