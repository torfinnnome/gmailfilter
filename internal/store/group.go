package store

import (
	"fmt"
	"strconv"
	"strings"
)

// GroupMessage is one message row in a group listing.
type GroupMessage struct {
	ID       int64  `json:"id"`
	Subject  string `json:"subject"`
	FromAddr string `json:"from_addr"`
	Date     int64  `json:"date"`
	Size     int64  `json:"size"`
	Excluded bool   `json:"excluded"`
}

// GroupMessages lists messages in one stats group (by=addr|domain|list|label),
// keyset-paginated on id, or (by=size) every message larger than value bytes
// ordered by size descending, keyset-paginated on (size,id) - the cursor for
// that mode is the composite "size:id". Returns rows plus the next cursor
// ("" when exhausted).
func (d *DB) GroupMessages(by, value, cursor string, limit int) ([]GroupMessage, string, error) {
	base := `FROM messages m WHERE 1=1`
	var args []any
	switch by {
	case "addr":
		base += ` AND m.from_addr = ?`
	case "domain":
		base += ` AND m.from_domain = ?`
	case "list":
		base += ` AND m.list_id = ?`
	case "label":
		base += ` AND EXISTS (SELECT 1 FROM msg_labels lg
			WHERE lg.message_id = m.id AND lg.label = TRIM(?))`
	case "all":
		base = `FROM messages m WHERE m.excluded = 0`
		value = ""
	case "size":
		// value is "lo:hi" (hi empty = open-ended), matching the stats bucket.
		lo, hi, ok := strings.Cut(value, ":")
		if !ok || lo == "" {
			lo, hi = value, ""
		}
		base += ` AND m.size >= CAST(? AS INTEGER)`
		args = append(args, lo)
		if hi != "" {
			base += ` AND m.size < CAST(? AS INTEGER)`
			args = append(args, hi)
		}
	default:
		return nil, "", fmt.Errorf("invalid group kind %q", by)
	}
	if by != "all" && by != "size" {
		if value == "" {
			value = "0"
		}
		args = append(args, value)
	}
	order := "m.id ASC"
	if by == "size" {
		order = "m.size DESC, m.id DESC"
		if cursor != "" {
			var cs, ci int64
			if _, err := fmt.Sscanf(cursor, "%d:%d", &cs, &ci); err != nil {
				return nil, "", fmt.Errorf("bad size cursor %q", cursor)
			}
			base += ` AND (m.size < ? OR (m.size = ? AND m.id < ?))`
			args = append(args, cs, cs, ci)
		}
	} else if cursor != "" {
		id, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return nil, "", fmt.Errorf("bad cursor %q", cursor)
		}
		base += ` AND m.id > ?`
		args = append(args, id)
	}
	var out []GroupMessage
	q := `SELECT m.id, COALESCE(m.subject,''), COALESCE(m.from_addr,''),
			COALESCE(m.date,0), m.size, m.excluded
		` + base + ` ORDER BY ` + order + ` LIMIT ?`
	args = append(args, limit+1)
	rows, err := d.read.Query(q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var m GroupMessage
		var excl int64
		if err := rows.Scan(&m.ID, &m.Subject, &m.FromAddr, &m.Date, &m.Size, &excl); err != nil {
			return nil, "", err
		}
		m.Excluded = excl != 0
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		last := out[limit-1]
		if by == "size" {
			next = fmt.Sprintf("%d:%d", last.Size, last.ID)
		} else {
			next = strconv.FormatInt(last.ID, 10)
		}
		out = out[:limit]
	}
	return out, next, rows.Err()
}
