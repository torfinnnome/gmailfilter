package server

import (
	_ "embed"
)

//go:embed web/index.html
var indexHTML []byte

func webIndexHTML() ([]byte, error) { return indexHTML, nil }
