package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"

	"github.com/torfinnnome/gmailfilter/internal/server"
	"github.com/torfinnnome/gmailfilter/internal/store"
)

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dbPath := dbFlag(fs)
	addr := fs.String("addr", "127.0.0.1:8080", "listen address")
	fs.Parse(args)

	db, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "gmailfilter UI: http://%s\n", ln.Addr().String())
	fmt.Fprintln(os.Stderr, "localhost only; no auth; press Ctrl+C to stop")
	return http.Serve(ln, server.New(db))
}
