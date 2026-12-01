package store

import (
	"database/sql"
	"fmt"
)

// Span identifies a message's byte span in its source mbox. For archive
// messages File is "archive.tgz!entry.mbox" and Offset/Length address the
// decompressed member; Preview holds the stored preview text (archive only,
// since gzip members cannot be seeked).

type Span struct {
	File    string
	Offset  int64
	Length  int64
	Preview string
}

// MessageSpan returns the byte span of a message by id.
func (d *DB) MessageSpan(id int64) (Span, error) {
	var s Span
	err := d.read.QueryRow(`SELECT file, offset, length, COALESCE(preview,'') FROM messages WHERE id = ?`, id).
		Scan(&s.File, &s.Offset, &s.Length, &s.Preview)
	if err == sql.ErrNoRows {
		return s, fmt.Errorf("no message with id %d", id)
	}
	return s, err
}

// Rule is one toolbar-added exclusion with how many messages it currently
// matches directly (not marginal impact: a message matched by two rules counts
// for both). Count is maintained in the exclusions row by refreshCounts rather
// than recomputed per request - the old query ran every pattern against every
// message on each page load.
type Rule struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
	Count int64  `json:"count"`
}

// Rules lists toolbar-level regex and size-bucket exclusions with their cached
// match counts, oldest first.
func (d *DB) Rules() ([]Rule, error) {
	rows, err := d.read.Query(`SELECT kind, value, matches FROM exclusions
		WHERE kind IN ('rule','bucket') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rule{}
	for rows.Next() {
		var rl Rule
		if err := rows.Scan(&rl.Kind, &rl.Value, &rl.Count); err != nil {
			return nil, err
		}
		out = append(out, rl)
	}
	return out, rows.Err()
}
