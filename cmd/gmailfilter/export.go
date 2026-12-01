package main

import (
	"archive/tar"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/torfinnnome/gmailfilter/internal/store"
)

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	dbPath := dbFlag(fs)
	out := fs.String("o", "", "output mbox path (default: filtered.mbox)")
	dry := fs.Bool("dry-run", false, "print what would be exported, write nothing")
	fs.Parse(args)

	db, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	summary, err := db.Summary()
	if err != nil {
		return err
	}

	if *dry {
		fmt.Printf("total:    %d messages (%s)\n", summary.Total, humanSize(summary.TotalSize))
		fmt.Printf("kept:     %d messages (%s)\n", summary.Kept, humanSize(summary.KeptSize))
		fmt.Printf("excluded: %d messages (%s)\n", summary.Excluded, humanSize(summary.ExcludedSize))
		if summary.Excluded > 0 {
			contrib, err := db.TopExclusions(10)
			if err != nil {
				return err
			}
			if len(contrib) > 0 {
				fmt.Println("\nexclusions by matched messages:")
				for _, c := range contrib {
					fmt.Printf("  %-8s %-40s %6d messages\n", c.Kind, c.Value, c.Count)
				}
			}
		}
		return nil
	}

	outPath := *out
	if outPath == "" {
		outPath = "filtered.mbox"
	}

	kept, size, err := db.KeptMessages()
	if err != nil {
		return err
	}
	if len(kept) == 0 {
		fmt.Fprintln(os.Stderr, "warning: no kept messages; nothing to export")
	}

	if err := writeMbox(outPath, kept); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "exported %d messages (%s) to %s\n", len(kept), humanSize(size), outPath)
	return nil
}

// writeMbox writes kept messages to outPath. Plain mbox sources are seek-read;
// archive sources (file field "archive.tgz!entry.mbox", offsets into the
// decompressed member) are re-streamed once per archive, copying spans in
// member order.
func writeMbox(outPath string, msgs []store.KeptMessage) error {
	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()

	// Group by source so each is opened once; messages must be written in
	// (source, offset) order for a well-formed output mbox.
	byFile := make(map[string][]store.KeptMessage)
	for _, m := range msgs {
		byFile[m.File] = append(byFile[m.File], m)
	}

	for file, group := range byFile {
		if archive, entry, ok := strings.Cut(file, "!"); ok && strings.HasSuffix(archive, ".tgz") {
			if err := writeArchiveSpans(out, archive, entry, group); err != nil {
				return err
			}
			continue
		}
		f, err := os.Open(file)
		if err != nil {
			return fmt.Errorf("open source mbox %s: %w", file, err)
		}
		for _, m := range group {
			if _, err := f.Seek(m.Offset, io.SeekStart); err != nil {
				f.Close()
				return fmt.Errorf("seek %s@%d: %w", file, m.Offset, err)
			}
			if _, err := io.CopyN(out, f, m.Length); err != nil {
				f.Close()
				return fmt.Errorf("copy %s@%d: %w", file, m.Offset, err)
			}
		}
		f.Close()
	}
	return nil
}

// writeArchiveSpans re-streams one archive once, copying the kept spans of one
// member in member order. group must be sorted by offset (KeptMessages
// guarantees this).
func writeArchiveSpans(out io.Writer, archive, entry string, group []store.KeptMessage) error {
	f, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("open archive %s: %w", archive, err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("gzip %s: %w", archive, err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("entry %s not found in %s", entry, archive)
		}
		if err != nil {
			return fmt.Errorf("tar %s: %w", archive, err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if name != strings.TrimPrefix(entry, "./") {
			continue
		}
		return copySpansFromStream(out, tr, group)
	}
}

// copySpansFromStream copies [offset, offset+length) spans from a sequential
// stream, in ascending offset order, discarding the gaps between them.
func copySpansFromStream(out io.Writer, r io.Reader, group []store.KeptMessage) error {
	var pos int64
	for _, m := range group {
		if m.Offset < pos {
			return fmt.Errorf("span order violated at offset %d", m.Offset)
		}
		if m.Offset > pos {
			// discard excluded bytes between the previous span and this one
			if _, err := io.CopyN(io.Discard, r, m.Offset-pos); err != nil {
				return fmt.Errorf("skip to offset %d: %w", m.Offset, err)
			}
		}
		if _, err := io.CopyN(out, r, m.Length); err != nil {
			return fmt.Errorf("copy span @%d: %w", m.Offset, err)
		}
		pos = m.Offset + m.Length
	}
	return nil
}
