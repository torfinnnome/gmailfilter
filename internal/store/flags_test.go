package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildNamedMbox writes one message per sender with the given subject prefix,
// so a sender can be excluded and the effect observed.
func buildNamedMbox(t *testing.T, addrs ...string) string {
	t.Helper()
	var b strings.Builder
	for i, a := range addrs {
		fmt.Fprintf(&b, "From %s Mon Jan  1 00:00:00 2020\nFrom: %s\nTo: me@x.com\nSubject: s%d\n\nbody %d\n\n", a, a, i, i)
	}
	return writeFile(t, "named.mbox", b.String())
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func openFileDB(t *testing.T, mbox string) *DB {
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

func summary(t *testing.T, db *DB) Summary {
	t.Helper()
	s, err := db.Summary()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Materialised verdicts must survive a re-ingest. Ids are rowids, so dropping a
// file's rows and re-inserting can reuse ids *below* the pre-delete maximum; a
// delta recompute scoped to "id >= max(id) seen before the DELETE" silently
// skips the rebuilt rows, leaving them kept even though a matching exclusion
// exists.
func TestReIngestAppliesExistingExclusions(t *testing.T) {
	first := buildNamedMbox(t, "b1@x.com", "b2@x.com")
	second := buildNamedMbox(t, "a1@x.com", "a2@x.com")
	db, err := Open(filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.IngestFile(first, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.IngestFile(second, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.AddExclusion("addr", "a1@x.com"); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("after exclusion: excluded = %d, want 1", s.Excluded)
	}

	// Re-ingest the file holding the *highest* ids: its rows are deleted, and
	// the replacements reuse those ids.
	if _, err := db.IngestFile(second, nil); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("after re-ingest: excluded = %d, want 1 (re-ingested rows must be re-verdicted)", s.Excluded)
	}
	if s := summary(t, db); s.Total != 4 {
		t.Fatalf("after re-ingest: total = %d, want 4", s.Total)
	}
}

// A keep exception must outrank every group-level exclusion, and a later direct
// exclusion must outrank the keep again, so d / s / d on one row is reversible.
func TestKeepExceptionRoundsTrip(t *testing.T) {
	db := openFileDB(t, buildNamedMbox(t, "list@x.com", "pal@x.com"))
	if err := db.AddExclusion("domain", "x.com"); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 2 {
		t.Fatalf("domain exclusion: excluded = %d, want 2", s.Excluded)
	}

	rows, _, err := db.GroupMessages("addr", "pal@x.com", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("group rows = %d, want 1", len(rows))
	}
	id := fmt.Sprint(rows[0].ID)

	if err := db.IncludeMessage(id); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("after keep: excluded = %d, want 1", s.Excluded)
	}

	if err := db.AddExclusion("message", id); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 2 {
		t.Fatalf("after re-excluding just that message: excluded = %d, want 2 (keep must not outvote it)", s.Excluded)
	}
}

// Undo must revert a whole batch - exclusions *and* the verdicts they caused.
func TestUndoRevertsBatchAndVerdicts(t *testing.T) {
	db := openFileDB(t, buildNamedMbox(t, "a@x.com", "b@x.com", "c@x.com", "d@x.com"))
	before := summary(t, db)

	n, err := db.ApplyChanges([]Change{
		{Action: "exclude", Kind: "addr", Value: "a@x.com"},
		{Action: "exclude", Kind: "addr", Value: "b@x.com"},
		{Action: "exclude", Kind: "addr", Value: "c@x.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("applied = %d, want 3", n)
	}
	if s := summary(t, db); s.Excluded != 3 {
		t.Fatalf("after batch: excluded = %d, want 3", s.Excluded)
	}

	// One undo step must undo the whole batch, not just its last entry.
	undone, err := db.Undo()
	if err != nil {
		t.Fatal(err)
	}
	if undone != 3 {
		t.Fatalf("undo reverted %d entries, want 3", undone)
	}
	after := summary(t, db)
	if after.Excluded != before.Excluded || after.Kept != before.Kept {
		t.Fatalf("after undo: %+v, want excluded/kept as before batch (%d/%d)", after, before.Excluded, before.Kept)
	}

	// A second undo on an empty log is a no-op, not an error.
	undone, err = db.Undo()
	if err != nil {
		t.Fatal(err)
	}
	if undone != 0 {
		t.Fatalf("undo on empty log = %d, want 0", undone)
	}
}

// Rules match subject and sender. The combined alternation used for verdict
// refreshes must agree with per-rule evaluation, otherwise a second rule
// silently changes how the first one behaves.
func TestCombinedRulesMatchSameRowsAsPerRule(t *testing.T) {
	db := openFileDB(t, buildNamedMbox(t, "logs@build.example", "news@newsletter.example", "me@friend.example"))
	// Subjects are s0/s1/s2 in sender order, so ^s0$ hits only the first row.
	if err := db.AddExclusion("rule", `^s0$`); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("one rule: excluded = %d, want 1", s.Excluded)
	}
	if err := db.AddExclusion("rule", `newsletter\.example`); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 2 {
		t.Fatalf("two rules: excluded = %d, want 2", s.Excluded)
	}
	if err := db.RemoveExclusion("rule", `^s0$`); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("after removing first rule: excluded = %d, want 1", s.Excluded)
	}

	// A pattern that is invalid for Go's regexp must be rejected at the API
	// boundary rather than silently corrupting verdicts.
	if err := db.AddExclusion("rule", `\p{XX}`); err == nil {
		t.Fatal("invalid regex accepted")
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("after rejected regex: excluded = %d, want 1", s.Excluded)
	}
}
