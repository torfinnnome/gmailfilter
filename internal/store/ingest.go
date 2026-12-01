package store

import (
	"database/sql"
	"os"
	"strings"

	"github.com/torfinnnome/gmailfilter/internal/ingest"
)

// IsScanned reports whether path was already ingested with the same size+mtime.
func (d *DB) IsScanned(path string, size, mtime int64) (bool, error) {
	var s, m int64
	err := d.read.QueryRow(`SELECT size, mtime FROM scanned WHERE path = ?`, path).Scan(&s, &m)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s == size && m == mtime, nil
}

// IngestFile scans one mbox file (or .tgz/.tar.gz archive of mbox files),
// inserting message rows in batches inside a transaction, then records the
// file in scanned.
//
// New rows are inserted with excluded = 0 and then re-verdicted against the
// existing exclusions, scoped to the id range this call inserted. Ids are
// allocated in insert order, so that range is exactly the new mail: a delta
// recompute instead of a full-corpus pass.
func (d *DB) IngestFile(path string, progress func(bytes int64, msgs int)) (int, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}

	tx, err := d.write.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// A changed file is fully re-ingested: drop its old rows first.
	if _, err := tx.Exec(`DELETE FROM msg_labels WHERE message_id IN
		(SELECT id FROM messages WHERE file = ?)`, path); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM messages WHERE file = ?`, path); err != nil {
		return 0, err
	}

	// Ids are rowids: each insert takes max(rowid)+1, so everything inserted
	// below has id >= firstID. Read it after the DELETE, or reused rowids would
	// fall outsiide the verdict-refresh range.
	var firstID int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(id),0)+1 FROM messages`).Scan(&firstID); err != nil {
		return 0, err
	}

	insertStmt, err := tx.Prepare(`INSERT INTO messages
		(file, offset, length, from_name, from_addr, from_domain, subject, date, list_id, labels, size, preview)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer insertStmt.Close()

	labelStmt, err := tx.Prepare(`INSERT INTO msg_labels (message_id, label) VALUES (?,?)`)
	if err != nil {
		return 0, err
	}
	defer labelStmt.Close()

	n := 0
	var lastBytes int64 // latest compressed/stream position from onProgress

	onMsg := func(m ingest.Message) error {
		res, err := insertStmt.Exec(m.File, m.Offset, m.Length, m.FromName, m.FromAddr, m.FromDom,
			m.Subject, sqlDate(m.Date), m.ListID, m.Labels, m.Size, sqlPreview(m.Preview))
		if err != nil {
			return err
		}
		if m.Labels != "" {
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			for _, lab := range strings.Split(m.Labels, ",") {
				lab = strings.TrimSpace(lab)
				if lab == "" {
					continue
				}
				if _, err := labelStmt.Exec(id, lab); err != nil {
					return err
				}
			}
		}
		n++
		if n%10000 == 0 {
			if progress != nil {
				progress(lastBytes, n)
			}
		}
		return nil
	}
	onProgress := func(bytesRead int64) {
		lastBytes = bytesRead
		if progress != nil {
			progress(bytesRead, n)
		}
	}

	if strings.HasSuffix(path, ".tgz") || strings.HasSuffix(path, ".tar.gz") {
		err = ingest.ScanArchive(path, onMsg, onProgress)
	} else {
		err = ingest.Scan(path, onMsg, onProgress)
	}
	if err != nil {
		return 0, err
	}

	if _, err := tx.Exec(`INSERT INTO scanned (path, size, mtime) VALUES (?,?,?)
		ON CONFLICT(path) DO UPDATE SET size=excluded.size, mtime=excluded.mtime`,
		path, fi.Size(), fi.ModTime().Unix()); err != nil {
		return 0, err
	}
	// Verdicts for the rows just inserted, against the exclusions already in
	// place, inside this transaction: the insert tx holds the write lock for
	// the whole scan anyway, so the delta pass adds no extra exposure, and a
	// crash cannot leave new rows sitting at excluded = 0.
	if n > 0 {
		if err := recomputeFrom(tx, firstID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

func sqlDate(unix int64) any {
	if unix == 0 {
		return nil
	}
	return unix
}

func sqlPreview(p string) any {
	if p == "" {
		return nil
	}
	return p
}
