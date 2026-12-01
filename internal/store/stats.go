package store

import (
	"fmt"
	"strings"
)

// StatRow is one aggregated group in the stats leaderboard.
type StatRow struct {
	Value string `json:"value"`
	Count int64  `json:"count"`
	Size  int64  `json:"size"`
	First int64  `json:"first"`
	Last  int64  `json:"last"`
	// ExcludedCount is how many messages in the group the current filter
	// drops. A group can be partially excluded (a label carried by only some
	// already-excluded senders, for example), so this is a count, not a flag.
	ExcludedCount int64 `json:"excludedCount"`
}

// likeEscape escapes the LIKE metacharacters so a query containing them is
// matched literally. Pairs with the ESCAPE '\' clause every q-filtered query
// carries.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Stats returns the top groups for the given dimension.
// by: "addr" | "domain" | "list" | "label"; order: "count" | "size".
//
// q restricts the listing to groups whose value contains q as a substring
// (LIKE, ASCII case-insensitive). It exists so the search box can reach groups
// beyond the top `limit` rows: narrowing an already-loaded page client-side can
// never surface a group the server never sent. The predicate sits in WHERE,
// before grouping, which is equivalent for these dimensions because they group
// by the very column being matched — and it lets SQLite satisfy the filter with
// a covering-index scan instead of aggregating the whole corpus first.
//
// The size tab is exempt: it aggregates into a fixed handful of byte buckets,
// never a truncatable list, so the UI narrows those locally.
//
// ExcludedCount reads the materialised m.excluded flag, so aggregation stays a
// single pass over messages regardless of how many exclusions exist.
func (d *DB) Stats(by, order, q string, limit int) ([]StatRow, error) {
	if limit <= 0 || limit > 10000 {
		limit = 100
	}

	var sql string
	var args []any
	switch by {
	case "addr", "domain", "list":
		col := map[string]string{"addr": "from_addr", "domain": "from_domain", "list": "list_id"}[by]
		sql = `SELECT m.` + col + `, COUNT(*), COALESCE(SUM(size),0), COALESCE(MIN(date),0), COALESCE(MAX(date),0),
				SUM(m.excluded)
			FROM messages m
			WHERE m.` + col + ` IS NOT NULL AND m.` + col + ` != ''` +
			likeClause(q, "m."+col) + `
			GROUP BY m.` + col + `
			ORDER BY ` + orderBy(order) + `
			LIMIT ?`
		args = statArgs(q, limit)
	case "size":
		// Fixed byte buckets; value is "lo:hi" (hi empty = open-ended) so the
		// group listing can re-filter exactly this bucket.
		sql = `SELECT bucket, COUNT(*), COALESCE(SUM(size),0), COALESCE(MIN(date),0), COALESCE(MAX(date),0), SUM(excl)
			FROM (SELECT CASE
					WHEN m.size < 1048576  THEN '0:1048576'
					WHEN m.size < 2097152  THEN '1048576:2097152'
					WHEN m.size < 5242880  THEN '2097152:5242880'
					WHEN m.size < 10485760 THEN '5242880:10485760'
					WHEN m.size < 26214400 THEN '10485760:26214400'
					ELSE '26214400:' END AS bucket, m.size AS size, m.date AS date,
					m.excluded AS excl
				FROM messages m)
			GROUP BY bucket
			ORDER BY ` + orderBy(order) + `
			LIMIT ?`
		args = []any{limit}
	case "label":
		// msg_labels holds the X-Gmail-Labels CSV denormalised at ingest, so
		// this is an index-ordered scan plus rowid lookups instead of a
		// recursive CTE splitting the CSV for every message on every call.
		sql = `SELECT l.label, COUNT(*), COALESCE(SUM(m.size),0), COALESCE(MIN(m.date),0), COALESCE(MAX(m.date),0),
				SUM(m.excluded)
			FROM msg_labels l JOIN messages m ON m.id = l.message_id
			WHERE l.label != ''` + likeClause(q, "l.label") + `
			GROUP BY l.label
			ORDER BY ` + orderBy(order) + `
			LIMIT ?`
		args = statArgs(q, limit)
	default:
		return nil, fmt.Errorf("invalid stats dimension %q", by)
	}

	rows, err := d.read.Query(sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StatRow{}
	for rows.Next() {
		var r StatRow
		if err := rows.Scan(&r.Value, &r.Count, &r.Size, &r.First, &r.Last, &r.ExcludedCount); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// likeClause returns the WHERE fragment for a non-empty query, empty otherwise.
func likeClause(q, col string) string {
	if q == "" {
		return ""
	}
	return ` AND ` + col + ` LIKE ? ESCAPE '\'`
}

// statArgs orders the placeholders to match the assembled query: the LIKE
// operand always precedes LIMIT.
func statArgs(q string, limit int) []any {
	if q == "" {
		return []any{limit}
	}
	return []any{"%" + likeEscape(q) + "%", limit}
}

func orderBy(order string) string {
	if order == "size" {
		return "3 DESC" // SUM(size)
	}
	return "2 DESC" // COUNT(*)
}
