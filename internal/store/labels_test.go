package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type lblMsg struct {
	addr   string
	labels string
}

// buildLabeledMbox writes one message per entry; entries with labels carry an
// X-Gmail-Labels header.
func buildLabeledMbox(t *testing.T, msgs ...lblMsg) string {
	t.Helper()
	var b strings.Builder
	for i, m := range msgs {
		fmt.Fprintf(&b, "From %s Mon Jan  1 00:00:00 2020\nFrom: %s\nTo: me@x.com\nSubject: s%d\n", m.addr, m.addr, i)
		if m.labels != "" {
			fmt.Fprintf(&b, "X-Gmail-Labels: %s\n", m.labels)
		}
		b.WriteString("\nbody\n\n")
	}
	return writeFile(t, "lbl.mbox", b.String())
}

// Label exclusions, the label leaderboard, and the label group view read the
// msg_labels table populated at ingest. If ingest fails to populate it, their
// verdicts and listings silently disagree with the source headers.
func TestLabelExclusionUsesMsgLabels(t *testing.T) {
	path := buildLabeledMbox(t,
		lblMsg{"a@x.com", "INBOX,IMPORTANT"},
		lblMsg{"b@x.com", "INBOX"},
		lblMsg{"c@x.com", ""},
	)
	db := openFileDB(t, path)

	rows, err := db.Stats("label", "count", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int64{}
	for _, r := range rows {
		counts[r.Value] = r.Count
	}
	if counts["INBOX"] != 2 || counts["IMPORTANT"] != 1 {
		t.Fatalf("label stats = %v, want INBOX 2, IMPORTANT 1", counts)
	}

	if err := db.AddExclusion("label", "IMPORTANT"); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("after label exclusion: excluded = %d, want 1", s.Excluded)
	}
	rows, err = db.Stats("label", "count", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		switch r.Value {
		case "IMPORTANT":
			if r.ExcludedCount != 1 {
				t.Fatalf("IMPORTANT excludedCount = %d, want 1", r.ExcludedCount)
			}
		case "INBOX":
			if r.ExcludedCount != 1 { // only the IMPORTANT carrier of the two
				t.Fatalf("INBOX excludedCount = %d, want 1", r.ExcludedCount)
			}
		}
	}

	g, _, err := db.GroupMessages("label", "IMPORTANT", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 1 || g[0].FromAddr != "a@x.com" || !g[0].Excluded {
		t.Fatalf("IMPORTANT group = %+v", g)
	}
}

// A database created before msg_labels existed holds label CSVs but no label
// rows; opening it must backfill exactly once, or every label query on that
// database silently matches nothing.
func TestMigrateBackfillsMsgLabels(t *testing.T) {
	path := buildLabeledMbox(t, lblMsg{"a@x.com", "INBOX,IMPORTANT"})
	dbPath := filepath.Join(t.TempDir(), "f.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.IngestFile(path, nil); err != nil {
		t.Fatal(err)
	}
	// Simulate the pre-migration state: labels stored, label rows absent.
	if _, err := db.write.Exec(`DELETE FROM msg_labels`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	g, _, err := db2.GroupMessages("label", "IMPORTANT", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 1 || g[0].FromAddr != "a@x.com" {
		t.Fatalf("after reopen: IMPORTANT group = %+v, want the original message", g)
	}
	// And the backfill must not double-run: reopening again keeps one row..
	if err := db2.Close(); err != nil {
		t.Fatal(err)
	}
	db3, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db3.Close()
	var n int
	if err := db3.read.QueryRow(`SELECT COUNT(*) FROM msg_labels WHERE label = 'IMPORTANT'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("IMPORTANT rows after two reopens = %d, want 1", n)
	}
}

// Re-ingesting a file must drop its old msg_labels rows: a stale row keeps a
// label exclusion matching a message that no longer carries the label, and the
// group view shows ghost rows.
func TestReIngestRefreshesLabels(t *testing.T) {
	path := buildLabeledMbox(t, lblMsg{"a@x.com", "INBOX,IMPORTANT"})
	db := openFileDB(t, path)
	if err := db.AddExclusion("label", "IMPORTANT"); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 1 {
		t.Fatalf("before rewrite: excluded = %d, want 1", s.Excluded)
	}

	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := strings.Replace(string(src), "X-Gmail-Labels: INBOX,IMPORTANT", "X-Gmail-Labels: INBOX", 1)
	if err := os.WriteFile(path, []byte(rewritten), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.IngestFile(path, nil); err != nil {
		t.Fatal(err)
	}
	if s := summary(t, db); s.Excluded != 0 {
		t.Fatalf("after rewrite: excluded = %d, want 0 (stale msg_labels rows?)", s.Excluded)
	}
	g, _, err := db.GroupMessages("label", "IMPORTANT", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 0 {
		t.Fatalf("IMPORTANT group after rewrite = %+v, want empty", g)
	}
}
