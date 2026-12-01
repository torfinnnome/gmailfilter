// Command gmailfilter ingests Google Takeout mbox exports, serves a local web
// UI for bulk filtering, and exports a filtered mbox for Stalwart import.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/torfinnnome/gmailfilter/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "ingest":
		err = cmdIngest(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "export":
		err = cmdExport(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: gmailfilter <command> [flags]

commands:
  ingest   [--db filter.db] <mbox-file>...   scan mbox files into the DB
  serve    [--db filter.db] [--addr 127.0.0.1:8080]
                                             run the local filter web UI
  export   [--db filter.db] [-o out.mbox] [--dry-run]
                                             write the filtered mbox
`)
}

func dbFlag(fs *flag.FlagSet) *string {
	return fs.String("db", "filter.db", "path to the filter database")
}

func progressPrinter(total int64) func(int64, int) {
	start := time.Now()
	var lastMsgs int
	var lastTime time.Time
	return func(bytesDone int64, msgs int) {
		now := time.Now()
		if now.Sub(lastTime) < 2*time.Second && msgs != lastMsgs && bytesDone < total {
			return
		}
		lastTime = now
		lastMsgs = msgs
		pct := 0.0
		if total > 0 {
			pct = float64(bytesDone) / float64(total) * 100
		}
		rate := 0.0
		if elapsed := now.Sub(start).Seconds(); elapsed > 0 {
			rate = float64(msgs) / elapsed
		}
		fmt.Fprintf(os.Stderr, "\r%.1f%%  %d messages  %.0f msg/s", pct, msgs, rate)
	}
}

func cmdIngest(args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ExitOnError)
	dbPath := dbFlag(fs)
	fs.Parse(args)
	files := fs.Args()
	if len(files) == 0 {
		return fmt.Errorf("ingest: no mbox files given")
	}

	db, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	for _, f := range files {
		if err := ingestOne(db, f); err != nil {
			return err
		}
	}
	return nil
}

func ingestOne(db *store.DB, path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return err
	}
	scanned, err := db.IsScanned(abs, fi.Size(), fi.ModTime().Unix())
	if err != nil {
		return err
	}
	if scanned {
		fmt.Fprintf(os.Stderr, "skipping %s (already scanned, unchanged)\n", path)
		return nil
	}
	fmt.Fprintf(os.Stderr, "ingesting %s (%s)\n", path, humanSize(fi.Size()))
	n, err := db.IngestFile(abs, progressPrinter(fi.Size()))
	if err != nil {
		return fmt.Errorf("ingest %s: %w", path, err)
	}
	fmt.Fprintf(os.Stderr, "\r%80s\r", "")
	fmt.Fprintf(os.Stderr, "%s: %d messages\n", path, n)
	return nil
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
