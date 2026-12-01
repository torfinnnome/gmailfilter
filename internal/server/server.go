// Package server serves the local filter web UI and its JSON API.
package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/torfinnnome/gmailfilter/internal/store"
)

// New builds the HTTP handler serving the embedded UI and the /api endpoints.
func New(db *store.DB) http.Handler {
	mux := http.NewServeMux()
	s := &srv{db: db, files: newFileCache()}

	mux.HandleFunc("GET /api/summary", s.summary)
	mux.HandleFunc("GET /api/stats", s.stats)
	mux.HandleFunc("GET /api/messages", s.messages)
	mux.HandleFunc("GET /api/message/{id}", s.messagePreview)
	mux.HandleFunc("POST /api/changes", s.changes)
	mux.HandleFunc("POST /api/undo", s.undo)
	mux.HandleFunc("GET /api/rules", s.rules)
	mux.HandleFunc("GET /", s.ui)
	return mux
}

type srv struct {
	db    *store.DB
	files *fileCache
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// --- summary ---

func (s *srv) summary(w http.ResponseWriter, r *http.Request) {
	sum, err := s.db.Summary()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, sum)
}

// --- stats ---

func (s *srv) stats(w http.ResponseWriter, r *http.Request) {
	by := r.URL.Query().Get("by")
	order := r.URL.Query().Get("order")
	if order == "" {
		order = "count"
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := s.db.Stats(by, order, r.URL.Query().Get("q"), limit)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, rows)
}

// --- messages in a group ---

func (s *srv) messages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	by := q.Get("by") // addr | domain | list | label | all | size
	value := q.Get("value")
	cursor := q.Get("cursor")
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, next, err := s.db.GroupMessages(by, value, cursor, limit)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"messages": rows, "cursor": next})
}

// --- message preview ---

func (s *srv) messagePreview(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, fmt.Errorf("bad message id"))
		return
	}
	msg, err := s.db.MessageSpan(id)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if msg.Preview != "" {
		// Archive message: preview was captured at ingest (gzip cannot
		// be seeked); serve the stored text.
		writeJSON(w, 200, map[string]any{"id": id, "preview": msg.Preview})
		return
	}
	rc, err := s.files.Open(msg.File)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	body, err := readPreview(rc, msg.Offset, msg.Length)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "preview": body})
}

// --- changes / undo ---

// changes applies a batch of keep/exclude mutations in one transaction, so a
// 200-row bulk action costs one round trip and one commit, and unwinds as a
// single undo step. The body is {"changes":[{"action":"exclude","kind":"addr",
// "value":"…"}, …]}.
func (s *srv) changes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Changes []store.Change `json:"changes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	n, err := s.db.ApplyChanges(req.Changes)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "applied": n})
}

func (s *srv) undo(w http.ResponseWriter, r *http.Request) {
	n, err := s.db.Undo()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if n == 0 {
		writeJSON(w, 200, map[string]any{"ok": false, "reason": "nothing to undo"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "entries": n})
}

// --- rules ---

func (s *srv) rules(w http.ResponseWriter, r *http.Request) {
	rules, err := s.db.Rules()
	if err != nil {
		writeErr(w, 500, err)

		return
	}
	writeJSON(w, 200, rules)
}

// --- static UI ---

func (s *srv) ui(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		http.NotFound(w, r)
		return
	}
	data, err := webIndexHTML()
	if err != nil {
		http.Error(w, "ui missing", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data) //nolint:errcheck
}

var _ = os.Stdout
var _ = io.EOF
