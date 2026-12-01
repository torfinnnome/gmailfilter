package ingest

import "path/filepath"

func filepathAbsImpl(p string) (string, error) { return filepath.Abs(p) }
