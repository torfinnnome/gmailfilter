package store

// Summary counts kept vs excluded messages. Reading m.excluded makes this a
// single pass over the messages table instead of a cross-product of exclusions
// and messages: the old inline SQL cost 400 ms with no exclusions at all and
// 95 s with 200 regex rules, and it ran on every keystroke.
type Summary struct {
	Total        int64 `json:"total"`
	Kept         int64 `json:"kept"`
	Excluded     int64 `json:"excluded"`
	TotalSize    int64 `json:"totalSize"`
	KeptSize     int64 `json:"keptSize"`
	ExcludedSize int64 `json:"excludedSize"`
}

// KeptMessage identifies a message byte span for export.
type KeptMessage struct {
	File   string
	Offset int64
	Length int64
}

func (d *DB) Summary() (Summary, error) {
	var s Summary
	err := d.read.QueryRow(`SELECT
			COUNT(*),
			COALESCE(SUM(size),0),
			COALESCE(SUM(excluded),0),
			COALESCE(SUM(excluded*size),0)
		FROM messages`).Scan(&s.Total, &s.TotalSize, &s.Excluded, &s.ExcludedSize)
	if err != nil {
		return s, err
	}
	s.Kept = s.Total - s.Excluded
	s.KeptSize = s.TotalSize - s.ExcludedSize
	return s, nil
}

// KeptMessages returns every kept message ordered by (file, offset), the order
// the exporter streams them in.
func (d *DB) KeptMessages() ([]KeptMessage, int64, error) {
	rows, err := d.read.Query(`SELECT file, offset, length FROM messages
		WHERE excluded = 0
		ORDER BY file, offset`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []KeptMessage
	var size int64
	for rows.Next() {
		var m KeptMessage
		if err := rows.Scan(&m.File, &m.Offset, &m.Length); err != nil {
			return nil, 0, err
		}
		out = append(out, m)
		size += m.Length
	}
	return out, size, rows.Err()
}

// ExclContrib is one exclusion with how many messages it matches.
type ExclContrib struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
	Count int64  `json:"count"`
}

// TopExclusions ranks exclusions by how many messages they match, for the
// export summary. Counts are maintained in the exclusions table as rules change
// (refreshCounts), so this reads N rows instead of rescanning the corpus per
// rule. Two rules covering the same message each count it: the number is what
// a rule takes out on its own, not its marginal contribution.
//
// Per-message exclusions are left out; they would bury the group rules.
func (d *DB) TopExclusions(n int) ([]ExclContrib, error) {
	if n <= 0 {
		n = 10
	}
	rows, err := d.read.Query(`SELECT kind, value, matches FROM exclusions
		WHERE kind NOT IN ('keep','message')
		ORDER BY matches DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExclContrib
	for rows.Next() {
		var c ExclContrib
		if err := rows.Scan(&c.Kind, &c.Value, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
