package store

import (
	"fmt"
	"strings"
	"testing"
)

// buildManySendersMbox writes one message per sender entry; each sender gets
// count messages.
func buildManySendersMbox(t *testing.T, entries ...struct {
	addr  string
	count int
}) string {
	t.Helper()
	var b strings.Builder
	n := 0
	for _, e := range entries {
		for i := 0; i < e.count; i++ {
			n++
			fmt.Fprintf(&b, "From %s Mon Jan  1 00:00:00 2020\nFrom: %s\nTo: me@x.com\nSubject: s%d\nX-Gmail-Labels: INBOX\n\nbody\n\n", e.addr, e.addr, n)
		}
	}
	return writeFile(t, "many.mbox", b.String())
}

// The stats leaderboard is capped, so the search box must query the server:
// narrowing only the loaded page can never surface a group the server never
// sent. A sender ranked below the cap has to be reachable by substring.
func TestStatsQueryFindsGroupsBeyondLimit(t *testing.T) {
	type ent = struct {
		addr  string
		count int
	}
	path := buildManySendersMbox(t,
		ent{"big1@x.com", 5}, ent{"big2@x.com", 4}, ent{"big3@x.com", 3},
		ent{"needle@example.com", 1},
	)
	db := openFileDB(t, path)

	// Unfiltered, cap 3: the needle is the lowest-ranked sender, so it is not
	// in the page at all.
	page, err := db.Stats("addr", "count", "", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 3 {
		t.Fatalf("unfiltered page = %d rows, want 3", len(page))
	}
	for _, r := range page {
		if r.Value == "needle@example.com" {
			t.Fatal("needle unexpectedly in unfiltered top-3 page")
		}
	}

	got, err := db.Stats("addr", "count", "needle", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Value != "needle@example.com" || got[0].Count != 1 {
		t.Fatalf("query 'needle' = %+v, want exactly the 1-message needle group", got)
	}

	// LIKE is ASCII case-insensitive, and the match is a substring, not a
	// prefix.
	if got, err = db.Stats("addr", "count", "NEEDLE@EXAMPLE", 10); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("case-insensitive substring = %+v, want 1 row", got)
	}

	// A query matching no group is empty, not an error.
	if got, err = db.Stats("addr", "count", "absent", 10); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("absent query = %+v, want no rows", got)
	}

	// Domain/list dimensions search the column they group by.
	if got, err = db.Stats("domain", "count", "example.com", 10); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Value != "example.com" || got[0].Count != 1 {
		t.Fatalf("domain query = %+v, want example.com with 1 message", got)
	}

	// Per-group excluded counts survive the filter.
	if err := db.AddExclusion("addr", "needle@example.com"); err != nil {
		t.Fatal(err)
	}
	if got, err = db.Stats("addr", "count", "needle", 10); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ExcludedCount != 1 {
		t.Fatalf("filtered query after exclusion = %+v, want excludedCount 1", got)
	}
}

// The query is data, not a pattern: LIKE metacharacters must match literally,
// otherwise a sender containing % or _ matches unintended groups.
func TestStatsQueryEscapesLikeMetacharacters(t *testing.T) {
	type ent = struct {
		addr  string
		count int
	}
	path := buildManySendersMbox(t,
		ent{"we%ird@x.com", 1}, ent{"weXird@x.com", 1}, ent{"we_ird@x.com", 1}, ent{"weird@x.com", 1},
	)
	db := openFileDB(t, path)

	cases := []struct {
		q    string
		want string
	}{
		{"we%ird", "we%ird@x.com"},
		{"we_ird", "we_ird@x.com"},
		{"weird", "weird@x.com"},
	}
	for _, c := range cases {
		got, err := db.Stats("addr", "count", c.q, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Value != c.want {
			t.Fatalf("query %q = %+v, want exactly %s", c.q, got, c.want)
		}
	}
}

// Labels come from msg_labels, so the label leaderboard needs the same search
// path.
func TestStatsQueryOnLabels(t *testing.T) {
	path := buildLabeledMbox(t,
		lblMsg{"a@x.com", "INBOX,Social"},
		lblMsg{"b@x.com", "INBOX,Promotions"},
		lblMsg{"c@x.com", "INBOX,SocialUpdates"},
	)
	db := openFileDB(t, path)

	got, err := db.Stats("label", "count", "social", 10)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int64{}
	for _, r := range got {
		counts[r.Value] = r.Count
	}
	if len(got) != 2 || counts["Social"] != 1 || counts["SocialUpdates"] != 1 || counts["INBOX"] != 0 {
		t.Fatalf("label query 'social' = %+v, want only the two Social* labels", got)
	}
}
