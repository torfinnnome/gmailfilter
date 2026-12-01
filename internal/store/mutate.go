package store

import (
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Change is one exclusion mutation: Action "exclude" adds a rule, "include"
// removes one. Kind/Value identify the exclusion as in the exclusions table.
type Change struct {
	Action string `json:"action"`
	Kind   string `json:"kind"`
	Value  string `json:"value"`
}

func validKind(k string) bool {
	switch k {
	case "addr", "domain", "list", "label", "rule", "message", "bucket", "keep":
		return true
	}
	return false
}

// validateExclusion rejects malformed kind/value pairs before they reach SQL.
func validateExclusion(kind, value string) error {
	if !validKind(kind) {
		return fmt.Errorf("invalid exclusion kind %q", kind)
	}
	if value == "" {
		return fmt.Errorf("empty exclusion value")
	}
	switch kind {
	case "rule":
		if _, err := regexp.Compile(value); err != nil {
			return fmt.Errorf("bad regex: %w", err)
		}
	case "keep", "message":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("kind %q requires a non-negative integer, got %q", kind, value)
		}
	case "bucket":
		lo, hi, ok := strings.Cut(value, ":")
		if !ok {
			return fmt.Errorf("kind %q requires \"lo:hi\", got %q", kind, value)
		}
		if n, err := strconv.ParseInt(lo, 10, 64); err != nil || n < 0 {
			return fmt.Errorf("bucket lower bound must be a non-negative integer, got %q", value)
		}
		if hi != "" {
			if n, err := strconv.ParseInt(hi, 10, 64); err != nil || n < 0 {
				return fmt.Errorf("bucket upper bound must be a non-negative integer, got %q", value)
			}
		}
	}
	return nil
}

// applyChanges runs a set of mutations as one transaction: exclusions rows,
// one audit batch (undoable as a unit), the excluded verdicts of every
// affected message, and cached per-rule match counts.
//
// Batching is what makes bulk actions usable. A "mark all, exclude" used to be
// one HTTP request and one commit per row - about 5 ms each, so 200 rows cost
// a second, and undo walked them one at a time. One batch is one round trip,
// one commit, and one undo step.
func (d *DB) applyChanges(changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	// Expand each request into the exclusions-table writes it implies. Keeping
	// one message means two writes: drop any direct message exclusion, and add
	// a keep exception so group rules no longer catch it. Excluding one message
	// is the mirror image: drop a stale keep exception, then exclude directly,
	// so d / s / d on the same row keeps working instead of leaving the keep in
	// charge forever.
	type op struct {
		kind  string
		value string
		add   bool
	}
	var ops []op
	for _, c := range changes {
		c.Value = strings.TrimSpace(c.Value)
		if err := validateExclusion(c.Kind, c.Value); err != nil {
			return err
		}
		switch c.Action {
		case "exclude":
			if c.Kind == "message" {
				ops = append(ops, op{kind: "keep", value: c.Value, add: false})
			}
			ops = append(ops, op{kind: c.Kind, value: c.Value, add: true})
		case "include":
			if c.Kind == "message" {
				ops = append(ops,
					op{kind: "message", value: c.Value, add: false},
					op{kind: "keep", value: c.Value, add: true})
			} else {
				ops = append(ops, op{kind: c.Kind, value: c.Value, add: false})
			}
		default:
			return fmt.Errorf("unknown action %q", c.Action)
		}
	}
	if len(ops) == 0 {
		return nil
	}

	tx, err := d.write.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var batch int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(batch),0)+1 FROM audit`).Scan(&batch); err != nil {
		return err
	}

	// touched records, per kind, which values changed, so verdict refresh and
	// count refresh only touch the candidate rows of those kinds.
	touched := map[string][]string{}
	counted := map[string][]string{}
	for _, o := range ops {
		value := o.value
		if o.add {
			res, err := tx.Exec(`INSERT INTO exclusions (kind, value, created_at)
				VALUES (?,?,strftime('%s','now'))
				ON CONFLICT(kind, value) DO NOTHING`, o.kind, value)
			if err != nil {
				return err
			}
			if ra, _ := res.RowsAffected(); ra == 0 {
				continue // already present: nothing changed, nothing to undo
			}
			if _, err := tx.Exec(`INSERT INTO audit (action, kind, value, at, batch)
				VALUES ('add', ?, ?, strftime('%s','now'), ?)`, o.kind, value, batch); err != nil {
				return err
			}
		} else {
			res, err := tx.Exec(`DELETE FROM exclusions WHERE kind = ? AND value = ?`, o.kind, value)
			if err != nil {
				return err
			}
			if ra, _ := res.RowsAffected(); ra == 0 {
				continue // nothing was excluded by it
			}
			if _, err := tx.Exec(`INSERT INTO audit (action, kind, value, at, batch)
				VALUES ('remove', ?, ?, strftime('%s','now'), ?)`, o.kind, value, batch); err != nil {
				return err
			}
		}
		touched[o.kind] = append(touched[o.kind], value)
		counted[o.kind] = append(counted[o.kind], value)
	}

	if err := refreshCandidates(tx, touched); err != nil {
		return err
	}
	if err := refreshCounts(tx, counted); err != nil {
		return err
	}
	return tx.Commit()
}

// AddExclusion upserts one exclusion and refreshes the affected verdicts.
func (d *DB) AddExclusion(kind, value string) error {
	return d.applyChanges([]Change{{Action: "exclude", Kind: kind, Value: value}})
}

// IncludeMessage keeps one message: any direct exclusion is removed, and a
// keep exception is recorded that overrides every other rule for it.
func (d *DB) IncludeMessage(id string) error {
	return d.applyChanges([]Change{{Action: "include", Kind: "message", Value: id}})
}

// RemoveExclusion deletes one exclusion (the group-level keep).
func (d *DB) RemoveExclusion(kind, value string) error {
	return d.applyChanges([]Change{{Action: "include", Kind: kind, Value: value}})
}

// ApplyChanges is the batched entry point the HTTP API uses. It returns the
// number of changes requested.
func (d *DB) ApplyChanges(changes []Change) (int, error) {
	if err := d.applyChanges(changes); err != nil {
		return 0, err
	}
	return len(changes), nil
}

// Undo reverses the most recent audit batch, so one bulk action unwinds in one
// step. It returns the number of entries reversed (0 when the log is empty).
func (d *DB) Undo() (int, error) {
	tx, err := d.write.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var batch sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(batch) FROM audit`).Scan(&batch); err != nil {
		return 0, err
	}
	if !batch.Valid {
		return 0, nil
	}

	type entry struct {
		action, kind, value string
	}
	var entries []entry
	rows, err := tx.Query(`SELECT action, kind, value FROM audit WHERE batch = ? ORDER BY id DESC`, batch.Int64)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.action, &e.kind, &e.value); err != nil {
			rows.Close()
			return 0, err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	touched := map[string][]string{}
	for _, e := range entries {
		switch e.action {
		case "add":
			if _, err := tx.Exec(`DELETE FROM exclusions WHERE kind = ? AND value = ?`, e.kind, e.value); err != nil {
				return 0, err
			}
		case "remove":
			if _, err := tx.Exec(`INSERT INTO exclusions (kind, value, created_at)
				VALUES (?,?,strftime('%s','now'))
				ON CONFLICT(kind, value) DO NOTHING`, e.kind, e.value); err != nil {
				return 0, err
			}
		default:
			return 0, fmt.Errorf("unknown audit action %q", e.action)
		}
		touched[e.kind] = append(touched[e.kind], e.value)
	}
	if _, err := tx.Exec(`DELETE FROM audit WHERE batch = ?`, batch.Int64); err != nil {
		return 0, err
	}
	if err := refreshCandidates(tx, touched); err != nil {
		return 0, err
	}
	if err := refreshCounts(tx, touched); err != nil {
		return 0, err
	}
	return len(entries), tx.Commit()
}

// refreshCounts keeps exclusions.matches current for the kinds that changed,
// so a page load never rescans the corpus per rule (the old /api/rules did
// exactly that on every request). Counting is a candidate-set query: indexed
// lookup for sender/domain/list, one scan for the pattern and size kinds.
func refreshCounts(tx *sql.Tx, byKind map[string][]string) error {
	for kind, vals := range byKind {
		for _, v := range vals {
			if kind == "keep" || kind == "message" {
				continue // per-message: nobody ranks these
			}
			var pred string
			var args []any
			if kind == "rule" {
				pred, args = ruleMatchSQL(v, "m.")
			} else {
				p, a, err := candidateSQL(kind, []string{v}, "m.")
				if err != nil {
					return err
				}
				pred, args = p, a
			}
			var n int64
			if err := tx.QueryRow(`SELECT COUNT(*) FROM messages m WHERE `+pred, args...).Scan(&n); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE exclusions SET matches = ? WHERE kind = ? AND value = ?`, n, kind, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// refreshAllCounts primes every match count once, after a migration adds the
// matches column to a database that already has exclusions.
func (d *DB) refreshAllCounts() error {
	rows, err := d.read.Query(`SELECT kind, value FROM exclusions WHERE kind NOT IN ('keep','message')`)
	if err != nil {
		return err
	}
	byKind := map[string][]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return err
		}
		byKind[k] = append(byKind[k], v)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	tx, err := d.write.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := refreshCounts(tx, byKind); err != nil {
		return err
	}
	return tx.Commit()
}
