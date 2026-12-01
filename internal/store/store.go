// Package store keeps the filtered-mail index: message spans parsed from the
// Takeout mbox files, the exclusion rules that decide what to drop, an audit
// log powering undo, and the materialised "excluded" verdict per message.
package store

import (
	"database/sql"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

// Open opens (creating if needed) the filter database and applies the schema.
//
// Two pools: one writer (serialised, immediate locks) and a few readers.
// WAL mode lets the readers proceed while a write transaction is open. A
// single shared connection used to serialise everything, so a multi-second
// stats query blocked even a 4 ms message preview behind it.
func Open(path string) (*DB, error) {
	if err := registerScalarFunctions(); err != nil {
		return nil, err
	}
	base := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)", path)

	wDB, err := sql.Open("sqlite", base+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	wDB.SetMaxOpenConns(1)

	rDB, err := sql.Open("sqlite", base)
	if err != nil {
		wDB.Close()
		return nil, err
	}
	rDB.SetMaxOpenConns(4)

	db := &DB{write: wDB, read: rDB}
	if err := db.migrate(); err != nil {
		wDB.Close()
		rDB.Close()
		return nil, err
	}
	return db, nil
}

// DB holds a serialised writer and concurrent readers over one SQLite file.
type DB struct {
	write *sql.DB
	read  *sql.DB
}

// Close closes both pools, writer first: it may hold a transaction the
// readers are waiting on.
func (d *DB) Close() error {
	err := d.write.Close()
	if rerr := d.read.Close(); err == nil {
		err = rerr
	}
	return err
}

const schema = `
CREATE TABLE IF NOT EXISTS messages (
  id          INTEGER PRIMARY KEY,
  file        TEXT NOT NULL,
  offset      INTEGER NOT NULL,
  length      INTEGER NOT NULL,
  from_name   TEXT,
  from_addr   TEXT,
  from_domain TEXT,
  subject     TEXT,
  date        INTEGER,
  list_id     TEXT,
  labels      TEXT,
  size        INTEGER NOT NULL,
  preview     TEXT,
  excluded    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_msg_list   ON messages(list_id);
CREATE INDEX IF NOT EXISTS idx_msg_offset ON messages(file, offset);

-- idx_msg_fromcov / idx_msg_domcov are deliberately NOT created here: they
-- reference the "excluded" column, which the migration in migrate() only adds
-- via ALTER after this script runs. Creating them here breaks every database
-- written before that column existed.

CREATE TABLE IF NOT EXISTS scanned (
  path  TEXT PRIMARY KEY,
  size  INTEGER,
  mtime INTEGER
);

CREATE TABLE IF NOT EXISTS exclusions (
  id         INTEGER PRIMARY KEY,
  kind       TEXT NOT NULL,
  value      TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  matches    INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_excl ON exclusions(kind, value);

CREATE TABLE IF NOT EXISTS audit (
  id     INTEGER PRIMARY KEY,
  action TEXT NOT NULL,
  kind   TEXT NOT NULL,
  value  TEXT NOT NULL,
  at     INTEGER NOT NULL,
  batch  INTEGER NOT NULL  DEFAULT 0
);
-- idx_audit_batch is also created in migrate(), not here: on old databases
-- the batch column arrives via ALTER after this script runs.

-- Labels denormalised to rows (X-Gmail-Labels is a flat CSV in Takeout). The
-- label leaderboard and label group listing would otherwise scan and split the
-- CSV for every message on every keystroke.
CREATE TABLE IF NOT EXISTS  msg_labels (
  message_id INTEGER NOT NULL,
  label      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_lbl_pair ON msg_labels(label, message_id);
CREATE INDEX IF NOT EXISTS ix_lbl_mid  ON msg_labels(message_id);
`

func (d *DB) migrate() error {
	if _, err := d.write.Exec(schema); err != nil {
		return err
	}
	// Existing databases predate columns added later; ALTER fails on fresh ones.
	const addExcluded = `ALTER TABLE messages ADD COLUMN excluded INTEGER NOT NULL DEFAULT 0`
	const addMatches = `ALTER TABLE exclusions ADD COLUMN matches INTEGER NOT NULL DEFAULT 0`
	added := map[string]bool{}
	for _, alt := range []string{
		`ALTER TABLE messages ADD COLUMN preview TEXT`,
		addExcluded,
		addMatches,
		`ALTER TABLE audit ADD COLUMN batch INTEGER NOT NULL DEFAULT 0`,
	} {
		if _, err := d.write.Exec(alt); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		} else {
			added[alt] = true
		}
	}
	if _, err := d.write.Exec(
		`CREATE INDEX IF NOT EXISTS idx_audit_batch ON audit(batch)`); err != nil {
		return err
	}
	// The covering stats indexes reference the excluded column, so they are
	// created here, after the ALTERs above have brought old databases up to
	// date. The plain from/domain indexes they supersede are dropped so writes
	// don't pay for both.
	if _, err := d.write.Exec(`
		CREATE INDEX IF NOT EXISTS idx_msg_fromcov ON messages(from_addr, size, date, excluded);
		CREATE INDEX IF NOT EXISTS idx_msg_domcov ON messages(from_domain, size, date, excluded);
		DROP INDEX IF EXISTS idx_msg_from;
		DROP INDEX IF EXISTS idx_msg_domain;`); err != nil {
		return err
	}
	// msg_labels arrives later than the messages table: on an existing
	// database, split the stored CSV once so every label query sees the rows.
	var lmCount, msgCount int
	if err := d.write.QueryRow(`SELECT COUNT(*) FROM msg_labels`).Scan(&lmCount); err != nil {
		return err
	}
	if lmCount == 0 {
		if err := d.read.QueryRow(`SELECT COUNT(*) FROM messages WHERE COALESCE(labels,'') != ''`).Scan(&msgCount); err != nil {
			return err
		}
		if msgCount > 0 {
			if _, err := d.write.Exec(`INSERT INTO msg_labels (message_id, label)
				WITH RECURSIVE split(id, label, rest) AS (
					SELECT id, '', COALESCE(labels,'') || ',' FROM messages WHERE COALESCE(labels,'') != ''
					UNION ALL
					SELECT id,
						TRIM(SUBSTR(rest, 1, INSTR(rest, ',') - 1)),
						SUBSTR(rest, INSTR(rest, ',') + 1)
					FROM split WHERE rest != ''
				)
				SELECT id, TRIM(label) FROM split WHERE TRIM(label) != ''`); err != nil {
				return err
			}
		}
	}
	// A database that already had exclusions but only now gains the excluded
	// column holds nothing but zeroes. Rebuild the verdicts once, and prime the
	// cached rule match counts, so the first read is correct.
	recompute := added[addExcluded] || added[addMatches]

	// The open-ended size threshold ("minsize") is gone: the size tab's bucket
	// exclusions replaced it. Both its rows must go. Left in `exclusions` it
	// would keep acting on verdicts with no reachable UI to manage it; left in
	// `audit` an undo of an old batch would re-insert a kind the mutation layer
	// now rejects, and the verdict refresh that follows would fail. The audit
	// entries go even when no exclusion row survives: the threshold may have
	// been removed from the toolbar while its log entry stayed.
	var hadMinsize int
	if err := d.read.QueryRow(`SELECT COUNT(*) FROM exclusions WHERE kind = 'minsize'`).Scan(&hadMinsize); err != nil {
		return err
	}
	if _, err := d.write.Exec(`
		DELETE FROM audit WHERE kind = 'minsize';
		DELETE FROM exclusions WHERE kind = 'minsize';`); err != nil {
		return err
	}
	if recompute || hadMinsize > 0 {
		var n int
		if err := d.read.QueryRow(`SELECT COUNT(*) FROM exclusions`).Scan(&n); err != nil {
			return err
		}
		// Verdicts need a rebuild when real exclusions exist, and also when the
		// only one was a threshold we just deleted: those messages must go back
		// to kept. refreshAllCounts is a no-op on an empty table.
		if n > 0 || hadMinsize > 0 {
			if err := d.RecomputeFlags(); err != nil {
				return err
			}
			if err := d.refreshAllCounts(); err != nil {
				return err
			}
		}
	}
	return nil
}
