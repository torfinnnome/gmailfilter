package ingest

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

// TestScanArchiveSingle builds a tgz with one mbox member and expects one
// parsed message with a non-empty Preview.
func TestScanArchiveSingle(t *testing.T) {
	dir := t.TempDir()
	mbox := filepath.Join(dir, "Takeout", "Mail", "t.mbox")
	os.MkdirAll(filepath.Dir(mbox), 0o755)
	msg := "From a@b Mon Jan  1 00:00:00 2020\nFrom: a@b\nSubject: t\n\nbody\n\n"
	os.WriteFile(mbox, []byte(msg), 0o644)

	tgz := filepath.Join(dir, "t.tgz")
	if err := buildTar(tgz, dir, []string{"Takeout/Mail/t.mbox"}); err != nil {
		t.Fatal(err)
	}

	var got []Message
	err := ScanArchive(tgz, func(m Message) error {
		got = append(got, m)
		return nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 message, got %d", len(got))
	}
	m := got[0]
	if m.Subject != "t" || m.FromAddr != "a@b" {
		t.Errorf("parse: subj=%q from=%q", m.Subject, m.FromAddr)
	}
	if m.Offset != 0 {
		t.Errorf("offset = %d, want 0", m.Offset)
	}
	if m.Preview == "" {
		t.Error("Preview must be captured for archive messages")
	}
	if filepath.ToSlash(filepath.Dir(m.File)) == "" || m.File[len(m.File)-len("t.mbox"):] != "t.mbox" {
		t.Errorf("File = %q, want archive!entry form", m.File)
	}
}

// buildTar creates a gzipped tar at out containing the named entries, read
// relative to root.
func buildTar(out, root string, entries []string) error {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(root, e))
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: e, Mode: 0o644, Size: int64(len(data))}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	return nil
}
