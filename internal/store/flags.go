package store

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

// The messages.excluded column materialises the exclusion verdict for every
// message.
//
// Reads (summary, stats leaderboards, group listings, export selection) test
// m.excluded rather than re-evaluating every exclusion against every message.
// Measured on 300k messages, the old inline SQL cost 400 ms for /api/summary
// with no exclusions and 95 s with 200 regex rules, because it invoked the
// regexp scalar once per (row, rule, field): 120M calls, re-run on every
// keystroke, on a single shared connection.
//
// Maintenance is incremental: a mutation re-evaluates the verdict only for the
// rows the changed exclusions can match (their candidate set - one sender, one
// label, one size range, one message id). Regex rules can match anything, so
// their candidate set is every row; there, all remaining rules combine into a
// single alternation, so a refresh costs one scan per matched column no matter
// how many rules exist.
//
// The clause builders take a message-column prefix because SQLite allows no
// alias in UPDATE: verdicts are written with `UPDATE messages SET ...` and must
// qualify columns as messages.col, while SELECTs alias the table as m.

// execer and queryable let the helpers run against either *sql.DB or *sql.Tx.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

type queryable interface {
	QueryRow(query string, args ...any) *sql.Row
}

// nonRuleClauses is true when the message at prefix p is matched by an
// exclusion of any kind other than rule and keep.
func nonRuleClauses(p string) string {
	return `EXISTS (
	SELECT 1 FROM exclusions e WHERE
		(e.kind = 'addr'    AND e.value = ` + p + `from_addr) OR
		(e.kind = 'domain'  AND e.value = ` + p + `from_domain) OR
		(e.kind = 'list'    AND e.value = ` + p + `list_id) OR
		(e.kind = 'label'   AND EXISTS (SELECT 1 FROM msg_labels lm
			WHERE lm.message_id = ` + p + `id AND lm.label = TRIM(e.value))) OR
		(e.kind = 'message' AND e.value = CAST(` + p + `id AS TEXT)) OR
		(e.kind = 'bucket'  AND ` + p + `size >= CAST(SUBSTR(e.value, 1, INSTR(e.value, ':') - 1) AS INTEGER)
			AND (SUBSTR(e.value, INSTR(e.value, ':') + 1) = ''
				OR ` + p + `size < CAST(SUBSTR(e.value, INSTR(e.value, ':') + 1) AS INTEGER))))`
}

// ruleMatchSQL returns the clause matching the message at prefix p against
// regex rules, plus the args it binds. With a combined pattern that is one
// test per column; without one (reachable only when the combination fails to
// compile) every rule is tested separately.
func ruleMatchSQL(rules, p string) (string, []any) {
	if rules != "" {
		return `(` + p + `subject IS NOT NULL AND gmailfilter_regexp(?, ` + p + `subject))
			OR (` + p + `from_addr IS NOT NULL AND gmailfilter_regexp(?, ` + p + `from_addr))`,
			[]any{rules, rules}
	}
	return `EXISTS (SELECT 1 FROM exclusions e WHERE e.kind = 'rule' AND (
			(` + p + `subject IS NOT NULL AND gmailfilter_regexp(e.value, ` + p + `subject))
			OR (` + p + `from_addr IS NOT NULL AND gmailfilter_regexp(e.value, ` + p + `from_addr))))`,
		nil
}

// verdictSQL returns an expression that is true when the message at prefix p is
// excluded given the current exclusions table, plus the args it binds. A keep
// exception overrides every other exclusion kind.
//
// The rule clause sits outside the per-exclusion EXISTS: it does not reference
// e, so hoisting it keeps the regex from being re-evaluated once per exclusion
// row.
func verdictSQL(rules, p string) (string, []any) {
	match, args := ruleMatchSQL(rules, p)
	return `((` + nonRuleClauses(p) + `) OR (` + match + `))
		AND NOT EXISTS (SELECT 1 FROM exclusions k
			WHERE k.kind = 'keep' AND k.value = CAST(` + p + `id AS TEXT))`, args
}

// combinedRulePattern concatenates all rule patterns into one alternation.
// Returns "" when there are no rules, or when the combination fails to compile
// - AddExclusion validates each pattern on its own, so only pathological
// combinations fall back to per-rule evaluation.
func combinedRulePattern(q queryable) (string, error) {
	var pat sql.NullString
	if err := q.QueryRow(`SELECT '(?:' || group_concat(value, ')|(?:') || ')'
		FROM exclusions WHERE kind = 'rule'`).Scan(&pat); err != nil {
		return "", err
	}
	if !pat.Valid || pat.String == "(?:)" {
		return "", nil
	}
	if _, err := regexp.Compile(pat.String); err != nil {
		return "", nil
	}
	return pat.String, nil
}

// candidateExact maps the kinds whose candidate set is a direct column match on
// the exclusion value.
var candidateExact = map[string]string{
	"addr":    "from_addr",
	"domain":  "from_domain",
	"list":    "list_id",
	"message": "CAST(%sid AS TEXT)",
	"keep":    "CAST(%sid AS TEXT)",
}

// candidateSQL returns a WHERE fragment selecting the messages that exclusions
// of the given kind and values can affect, plus its args. For the range kinds
// it is deliberately a superset: refreshing a few extra rows is cheap, missing
// one is a correctness bug.
func candidateSQL(kind string, vals []string, p string) (string, []any, error) {
	if len(vals) == 0 {
		return `0`, nil, nil
	}
	if col, ok := candidateExact[kind]; ok {
		if strings.Contains(col, "%s") {
			col = strings.ReplaceAll(col, "%s", p)
		} else {
			col = p + col
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(vals)), ",")
		return col + ` IN (` + ph + `)`, anyVals(vals), nil
	}
	switch kind {
	case "label":
		ph := strings.TrimSuffix(strings.Repeat("?,", len(vals)), ",")
		return `EXISTS (SELECT 1 FROM msg_labels lc WHERE lc.message_id = ` + p + `id
			AND lc.label IN (` + ph + `))`, anyVals(vals), nil
	case "bucket":
		lo, hi := bucketSpan(vals)
		if hi < 0 {
			return p + `size >= CAST(? AS INTEGER)`, []any{lo}, nil
		}
		return p + `size >= CAST(? AS INTEGER) AND ` + p + `size < CAST(? AS INTEGER)`, []any{lo, hi}, nil
	case "rule":
		return `1=1`, nil, nil
	default:
		return "", nil, fmt.Errorf("invalid exclusion kind %q", kind)
	}
}

// refreshCandidates re-evaluates the excluded flag for the candidate rows of
// each changed kind. Call it inside the mutation transaction, after the
// exclusions table has been updated, so verdicts never drift from the rules.
func refreshCandidates(q execer, byKind map[string][]string) error {
	if len(byKind) == 0 {
		return nil
	}
	rules, err := combinedRulePattern(q)
	if err != nil {
		return err
	}
	const p = `messages.` // UPDATE takes no table alias
	verdict, rargs := verdictSQL(rules, p)
	for kind, vals := range byKind {
		pred, args, err := candidateSQL(kind, vals, p)
		if err != nil {
			return err
		}
		// Writing excluded = <verdict> unconditionally rewrites both covering
		// indexes for *every* candidate row even when the flag does not change;
		// the `excluded != verdict` guard makes SQLite skip unchanged rows and
		// costs the extra predicate evaluation instead. Measured on 300k
		// messages: full refresh 4.2s -> 0.9s, one regex rule added on top of
		// 200: 3.6s -> 0.4s.
		all := make([]any, 0, 2*len(rargs)+len(args))
		all = append(all, rargs...) // verdict binds first, then the predicate
		all = append(all, args...)
		all = append(all, rargs...) // then the verdict again in the guard
		if _, err := q.Exec(`UPDATE messages SET excluded = CASE WHEN `+verdict+` THEN 1 ELSE 0 END
			WHERE (`+pred+`) AND excluded != (CASE WHEN `+verdict+` THEN 1 ELSE 0 END)`, all...); err != nil {
			return err
		}
	}
	return nil
}

// RecomputeFlags rebuilds every verdict from scratch.
func (d *DB) RecomputeFlags() error {
	rules, err := combinedRulePattern(d.write)
	if err != nil {
		return err
	}
	verdict, args := verdictSQL(rules, `messages.`)
	both := append(append([]any{}, args...), args...)
	_, err = d.write.Exec(`UPDATE messages SET excluded = CASE WHEN `+verdict+` THEN 1 ELSE 0 END
		WHERE excluded != (CASE WHEN `+verdict+` THEN 1 ELSE 0 END)`, both...)
	return err
}

// recomputeFrom re-verdicts messages with id >= firstID. Ids are allocated in
// insert order, so for a fresh ingest that range is exactly the new mail: a
// delta pass instead of a full-corpus rebuild.
func recomputeFrom(q execer, firstID int64) error {
	rules, err := combinedRulePattern(q)
	if err != nil {
		return err
	}
	verdict, args := verdictSQL(rules, `messages.`)
	// Newly inserted rows start at excluded = 0, so the guard skips the write
	// (and the covering-index entries) for every row that stays kept.
	// Bind order follows the statement: SET verdict, id bound, guard verdict.
	all := append([]any{}, args...)
	all = append(all, firstID)
	all = append(all, args...)
	_, err = q.Exec(`UPDATE messages SET excluded = CASE WHEN `+verdict+` THEN 1 ELSE 0 END
		WHERE messages.id >= ? AND excluded != (CASE WHEN `+verdict+` THEN 1 ELSE 0 END)`, all...)
	return err
}

// bucketSpan returns the lowest lower bound and the highest upper bound across
// the given "lo:hi" buckets; hi is -1 when any bucket is open-ended.
func bucketSpan(vals []string) (lo, hi int64) {
	lo, hi = -1, -1
	for _, v := range vals {
		l, h, ok := strings.Cut(v, ":")
		if !ok {
			continue
		}
		var lv, hv int64
		fmt.Sscanf(l, "%d", &lv)
		if lo < 0 || lv < lo {
			lo = lv
		}
		if h == "" {
			hi = -1
			continue
		}
		fmt.Sscanf(h, "%d", &hv)
		if hi < 0 || hv > hi {
			hi = hv
		}
	}
	if lo < 0 {
		lo = 0
	}
	return lo, hi
}

func anyVals(vals []string) []any {
	out := make([]any, len(vals))
	for i, v := range vals {
		out[i] = v
	}
	return out
}
