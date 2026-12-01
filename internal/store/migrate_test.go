package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Databases written by older builds lack columns that migrate() adds via
// ALTER (excluded, preview, matches, batch). Any CREATE INDEX in the base
// schema that references such a column makes Open() fail with "no such
// column" on upgrade, which is exactly what a user hitting an old filter.db
// reports. Open must migrate first, then create the dependent indexes.
func TestOpenOldSchemaDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old.db")

	// Hand-build the pre-migration schema and rows, bypassing Open().
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
		CREATE TABLE messages (
		  id INTEGER PRIMARY KEY, file TEXT NOT NULL, offset INTEGER NOT NULL,
		  length INTEGER NOT NULL, from_name TEXT, from_addr TEXT, from_domain TEXT,
		  subject TEXT, date INTEGER, list_id TEXT, labels TEXT, size INTEGER NOT NULL,
		  preview TEXT
		);
		CREATE INDEX idx_msg_from   ON messages(from_addr);
		CREATE INDEX idx_msg_domain ON messages(from_domain);
		CREATE INDEX idx_msg_list   ON messages(list_id);
		CREATE INDEX idx_msg_offset ON messages(file, offset);
		CREATE TABLE scanned (path TEXT PRIMARY KEY, size INTEGER, mtime INTEGER);
		CREATE TABLE exclusions (
		  id INTEGER PRIMARY KEY, kind TEXT NOT NULL, value TEXT NOT NULL, created_at INTEGER NOT NULL
		);
		CREATE UNIQUE INDEX idx_excl ON exclusions(kind, value);
		CREATE TABLE audit (
		  id INTEGER PRIMARY KEY, action TEXT NOT NULL, kind TEXT NOT NULL,
		  value TEXT NOT NULL, at INTEGER NOT NULL
		);
		INSERT INTO messages (file, offset, length, from_addr, from_domain, subject, date, labels, size) VALUES
		  ('m.mbox', 0, 100, 'a@x.com',  'x.com', 's0', 1, 'INBOX,IMPORTANT', 500),
		  ('m.mbox', 100, 100, 'b@x.com', 'x.com', 's1', 2, 'INBOX', 600),
		  ('m.mbox', 200, 100, 'b@x.com', 'x.com', 'digest 1', 3, 'INBOX', 700);
		INSERT INTO exclusions (kind, value, created_at) VALUES ('addr', 'a@x.com', 0);
		INSERT INTO exclusions (kind, value, created_at) VALUES ('rule', 'digest', 0);
		INSERT INTO audit (action, kind, value, at) VALUES ('add', 'addr', 'a@x.com', 0);
	`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open on pre-migration database: %v", err)
	}
	defer db.Close()

	// Verdicts were rebuilt for the pre-existing exclusions, including the
	// regex rule evaluated through the combined-pattern path.
	if s := summary(t, db); s.Total != 3 || s.Excluded != 2 {
		t.Fatalf("after upgrade: %+v, want 3 messages / 2 excluded", s)
	}
	// Cached match counts were primed; label rows were backfilled.
	var addrMatches, ruleMatches int64
	if err := db.read.QueryRow(`SELECT matches FROM exclusions WHERE kind='addr' AND value='a@x.com'`).Scan(&addrMatches); err != nil {
		t.Fatal(err)
	}
	if err := db.read.QueryRow(`SELECT matches FROM exclusions WHERE kind='rule' AND value='digest'`).Scan(&ruleMatches); err != nil {
		t.Fatal(err)
	}
	if addrMatches != 1 || ruleMatches != 1 {
		t.Fatalf("primed counts: addr=%d rule=%d, want 1/1", addrMatches, ruleMatches)
	}
	g, _, err := db.GroupMessages("label", "IMPORTANT", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 1 || g[0].Subject != "s0" {
		t.Fatalf("label group after upgrade: %+v, want the s0 message", g)
	}
	// The superseded plain indexes are gone, the covering ones are in.
	var idxNames []string
	r2, err := db.read.Query(`SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='messages'`)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	for r2.Next() {
		var n string
		if err := r2.Scan(&n); err != nil {
			t.Fatal(err)
		}
		idxNames = append(idxNames, n)
	}
	for _, n := range idxNames {
		if n == "idx_msg_from" || n == "idx_msg_domain" {
			t.Fatalf("superseded index %s still present after migration", n)
		}
	}
}
