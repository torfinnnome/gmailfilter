# gmailfilter

Filter a Google Takeout Gmail export (mbox) with a fast, keyboard-driven local web
UI, then export the kept messages as a clean mbox for import into a Stalwart mail
server.

Single static Go binary. No auth, localhost only. The source takeout files are
never modified: filtering decisions live in a small SQLite database and are
applied only at export time.

## Pipeline

```
takeout .tgz / .mbox ─▶ gmailfilter ingest ─▶ filter.db
                                        │
                                gmailfilter serve (web UI, bulk filter)
                                        │
                        gmailfilter export ─▶ filtered.mbox
                                                            │
                    vandelay import takeout <dir> ─▶ Stalwart
```

Stalwart's migration tool (`vandelay`) imports a directory of `.mbox` files and
maps Gmail `X-Gmail-Labels` to mailboxes/keywords automatically; put the export
in its own directory and point `vandelay` at it:

```
vandelay import takeout /path/to/export-dir archive.sqlite
```

## Build

```
go build -o gmailfilter ./cmd/gmailfilter
```

## Usage

### 1. Ingest the takeout

```
# directly from the downloaded archives — no unpacking needed:
./gmailfilter ingest --db filter.db takeout-20250512T113118Z-*.tgz

# or from an already-unpacked mbox:
./gmailfilter ingest --db filter.db "Takeout/Mail/All Mail Including Spam and Trash.mbox"
```

Streams each file once. `.tgz`/`.tar.gz` archives are decompressed on the fly
and every `*.mbox` member parsed directly; plain `.mbox` files work as before.
The DB stores byte offset + length per message (plus, for archive members, a
captured preview, since gzip streams cannot be seeked later). Re-running skips
unchanged files. A multi-GB takeout takes a few minutes and yields a DB of a
few hundred MB at most.

### 2. Filter in the web UI

```
./gmailfilter serve --db filter.db        # http://127.0.0.1:8080
```

Landing view is a stats leaderboard — every sender, domain, mailing list
(`List-Id`), Gmail label, and message-size bucket, ranked by message count or
total size. The list shows the top 500 groups per tab; the search box queries
the server, so a group outside that page is still reachable (substring match,
ASCII case-insensitive, 200 ms debounce; ~55–126 ms per query on a 300k-message
corpus). The bulk of filtering happens here: one keypress excludes an entire
group, or a whole size bucket at once.

#### Keyboard shortcuts

| Key | Action |
|-----|--------|
| `j` / `k` | move down / up (the row under the cursor survives each exclusion) |
| `g` / `G` | jump to top / bottom |
| `x` / `space` | mark / unmark the row under the cursor (Gmail-style) |
| `a` | mark all visible rows — or none when all are marked |
| `Enter` | open group (stats view) or message preview (group view) |
| `Esc` | back to stats / close help |
| `d` | exclude: all marked rows, else the cursor row (a size bucket excludes exactly that bucket) |
| `s` | keep: all marked rows, else the cursor row; on a message it is a keep-exception that survives every rule |
| `m` | toggle keep/exclude: all marked rows, else the cursor row |
| `1`–`5` | switch tab: sender / domain / mailing list / label / size |
| `/` | focus the search box (server-side search of every group, not just the loaded rows; narrows the size buckets locally) |
| `u` | undo last action |
| `?` | show / hide the shortcut overlay (also `Esc`; typing `?` inside the rule box stays literal) |

Marked rows are highlighted and survive list reloads and search (marks are
keyed by row value). The "Select all" button in the tab bar does the same as
`a`; clicking a row's checkbox marks it. `d`/`s`/`m` consume the selection.

The toolbar accepts a regex rule (e.g. `^\[GitHub\]`) applied to subjects and
senders; the API validates it and reports a live match count. Toolbar rules
appear as chips under the toolbar — click a chip to remove that rule. Size
filtering lives on the size tab, where `d` excludes exactly one bucket.

A stats row shows how many messages of its group the current filter drops, so
partially-excluded groups (a label carried by some already-excluded senders)
read as such rather than as fully excluded.

Everything is reversible until export: exclusions are recorded in the DB, and
`u` undoes the whole last action (one keystroke can carry many DB writes; undo
reverts the entire batch).

### 3. Export the filtered mbox

```
./gmailfilter export --db filter.db -o Takeout-filtered/filtered.mbox
./gmailfilter export --db filter.db --dry-run   # counts + top contributors only
```

Exports a byte-exact concatenation of the kept messages (original headers,
including `X-Gmail-Labels`, untouched). Then import per Stalwart's docs:

```
vandelay import takeout Takeout-filtered archive.sqlite
```
