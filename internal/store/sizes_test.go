package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildSizedMbox writes one message per filler length (KiB) so each message
// lands in a known size bucket: <1 MiB, 1..2 MiB, 2..5 MiB.
func buildSizedMbox(t *testing.T, fillersKiB ...int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sized.mbox")
	var b strings.Builder
	for i, k := range fillersKiB {
		body := strings.Repeat("x", k*1024)
		fmt.Fprintf(&b, "From s%d@x.com Mon Jan  1 00:00:00 2020\nFrom: s%d@x.com\nSubject: m%d\n\n%s\n\n", i, i, i, body)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func openDB(t *testing.T, mbox string) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.IngestFile(mbox, nil); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestBuccketExclusionIsExact guards the footgun where excluding the smallest
// size bucket as an open-ended threshold would drop the entire corpus. A bucket
// rule must drop exactly its own members.
func TestBucketExclusionIsExact(t *testing.T) {
	db := openDB(t, buildSizedMbox(t, 100, 200, 1500, 2000, 3000)) // 2 small, 1 mid, 2 large

	if err := db.AddExclusion("bucket", "0:1048576"); err != nil {
		t.Fatal(err)
	}
	s, err := db.Summary()
	if err != nil {
		t.Fatal(err)
	}
	if s.Excluded != 2 {
		t.Fatalf("smallest bucket exclusion: excluded = %d, want 2", s.Excluded)
	}

	if err := db.AddExclusion("bucket", "2097152:5242880"); err != nil {
		t.Fatal(err)
	}
	s, _ = db.Summary()
	if s.Excluded != 3 {
		t.Fatalf("after large bucket: excluded = %d, want 3", s.Excluded)
	}

	// An open-ended bucket ("lo:") is the threshold form: it covers everything
	// at or above lo and nothing below.
	if err := db.RemoveExclusion("bucket", "2097152:5242880"); err != nil {
		t.Fatal(err)
	}
	if err := db.AddExclusion("bucket", "1048576:"); err != nil {
		t.Fatal(err)
	}
	s, _ = db.Summary()
	if s.Excluded != 5 {
		t.Fatalf("open-ended bucket at 1 MiB: excluded = %d, want 5 (every message)", s.Excluded)
	}
}

// Databases written by older builds can hold an open-ended size threshold
// ("minsize"), a kind this build no longer accepts. Open() must drop those rows
// *and* rebuild the verdicts they produced: a corpus left excluded by a rule
// with no reachable UI to remove it is invisible data loss. The stale audit
// entries go too — undo re-inserts what it recorded, and the mutation layer
// now rejects that kind outright.
func TestMinsizeUpgradedAway(t *testing.T) {
	mbox := buildSizedMbox(t, 100, 200, 3000) // 2 small, 1 over 1 MiB
	dbPath := filepath.Join(t.TempDir(), "old-kind.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.IngestFile(mbox, nil); err != nil {
		t.Fatal(err)
	}
	// Emulate the previous build's state: threshold row, its audit entry, and
	// the verdict it produced.
	if _, err := db.write.Exec(`
		INSERT INTO exclusions (kind, value, created_at) VALUES ('minsize', '1048576', 0);
		INSERT INTO audit (action, kind, value, at, batch) VALUES ('add', 'minsize', '1048576', 0, 1);
		UPDATE messages SET excluded = 1 WHERE size >= 1048576;`); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		db.Close()
		t.Fatalf("before upgrade: %+v, want 1 excluded", s)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dbPath)
	if err != nil {
		t.Fatalf("open database holding a minsize exclusion: %v", err)
	}
	defer db.Close()

	if s := summary(t, db); s.Total != 3 || s.Excluded != 0 {
		t.Fatalf("after upgrade: %+v, want 3 messages / 0 excluded", s)
	}
	var kinds []string
	r, err := db.read.Query(`SELECT kind FROM exclusions UNION SELECT kind FROM audit`)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for r.Next() {
		var k string
		if err := r.Scan(&k); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	for _, k := range kinds {
		if k == "minsize" {
			t.Fatal("minsize row survived the upgrade")
		}
	}
	if n, err := db.Undo(); err != nil || n != 0 {
		t.Fatalf("undo after upgrade: n=%d err=%v, want 0 rows reversed", n, err)
	}
	if err := db.AddExclusion("minsize", "1048576"); err == nil {
		t.Error("minsize still accepted as an exclusion kind")
	}
	// The size tab's own mechanism still works on the upgraded database.
	if err := db.AddExclusion("bucket", "1048576:"); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("bucket after upgrade: %+v, want 1 excluded", s)
	}
}

// A database can also hold only the log half of a removed threshold: the row
// was deleted from the toolbar, its audit entry never was. Undo replays what it
// reads from `audit`, so re-inserting a kind this build rejects would fail the
// verdict refresh that follows it and wedge undo forever.
func TestMinsizeAuditResidueUpgradedAway(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit-residue.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.IngestFile(buildSizedMbox(t, 100, 3000), nil); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.write.Exec(`
		INSERT INTO audit (action, kind, value, at, batch)
		VALUES ('add', 'minsize', '1048576', 0, 5)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 0 {
		db.Close()
		t.Fatalf("before upgrade: %+v, want nothing excluded", s)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dbPath)
	if err != nil {
		t.Fatalf("open database with a stale minsize audit entry: %v", err)
	}
	defer db.Close()

	var left int
	if err := db.read.QueryRow(`SELECT COUNT(*) FROM audit WHERE kind = 'minsize'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("stale minsize audit entries after upgrade: %d, want 0", left)
	}
	// Undo is no longer poisoned: the log entry that would have re-inserted a
	// rejected kind is gone, so there is nothing to replay.
	if n, err := db.Undo(); err != nil || n != 0 {
		t.Fatalf("undo after upgrade: n=%d err=%v, want 0 entries and no error", n, err)
	}
}

func TestBucketValueValidation(t *testing.T) {
	db := openDB(t, buildSizedMbox(t, 1))
	for _, bad := range []string{"", "1048576", "abc:def", "0:xyz", "-1:"} {
		if err := db.AddExclusion("bucket", bad); err == nil {
			t.Errorf("bucket %q accepted, want error", bad)
		}
	}
	if err := db.AddExclusion("bucket", "0:1048576"); err != nil {
		t.Errorf("open-lower bucket rejected: %v", err)
	}
	if err := db.AddExclusion("bucket", "26214400:"); err != nil {
		t.Errorf("open-ended bucket rejected: %v", err)
	}
}

// TestRulesIncludesBucket verifies bucket rules surface in the chips endpoint.
func TestRulesIncludesBucket(t *testing.T) {
	db := openDB(t, buildSizedMbox(t, 100, 200, 3000))
	if err := db.AddExclusion("bucket", "0:1048576"); err != nil {
		t.Fatal(err)
	}
	if err := db.AddExclusion("bucket", "2097152:"); err != nil {
		t.Fatal(err)
	}
	rules, err := db.Rules()
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 {
		t.Fatalf("rules = %d, want 2: %+v", len(rules), rules)
	}
	for _, r := range rules {
		if r.Kind != "bucket" {
			t.Errorf("unexpected rule kind %q", r.Kind)
			continue
		}
		var want int64 = 2
		if r.Value == "2097152:" {
			want = 1
		}
		if r.Count != want {
			t.Errorf("bucket %q count = %d, want %d", r.Value, r.Count, want)
		}
	}
}
