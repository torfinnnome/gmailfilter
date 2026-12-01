// Package ingest streams mbox files and records per-message metadata
// plus byte spans (offset, length) into the store.
package ingest

import (
	"bufio"
	"io"
	"net/mail"
	"os"
	"strings"
)

// headerBudget is the maximum bytes read from a message start for header parsing.
const headerBudget = 64 * 1024

// Message holds the metadata extracted from one mbox message.
type Message struct {
	File     string
	Offset   int64
	Length   int64
	FromName string
	FromAddr string
	FromDom  string
	Subject  string
	Date     int64 // unix seconds; 0 if unknown
	ListID   string
	Labels   string
	Size     int64
	// Preview is set only by ScanArchive: header block + first ~2 KiB of
	// body, captured during the streaming pass because the gzip member
	// cannot be seeked later. Empty for plain-file Scan.
	Preview string
}

// Scan parses one mbox file, calling emit for each message with its byte span
// (Offset = start of the "From " separator line; Length = bytes up to the start
// of the next separator line, or EOF) and parsed header metadata.
func Scan(path string, emit func(m Message) error, progress func(bytes int64)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	abs, err := filepathAbs(path)
	if err != nil {
		return err
	}

	br := bufio.NewReaderSize(f, 1<<20)

	// State machine over lines. A line starting with "From " begins a new
	// message only at offset 0 or when the previous line was blank.
	var (
		msgStart   int64 = -1 // offset of current message's separator line
		lastBlank  bool
		off        int64 // byte offset of the NEXT line to be read
		start      int64 // start offset of the line just read
		lastReport int64
	)

	handleLine := func(line []byte, isLast bool) error {
		ln := int64(len(line))
		start = off
		off += ln
		trimmed := strings.TrimRight(string(line), "\r\n")
		isSep := strings.HasPrefix(string(line), "From ") && (start == 0 || lastBlank)
		if isSep {
			if msgStart >= 0 {
				if err := finalize(f, abs, msgStart, start, emit); err != nil {
					return err
				}
			}
			msgStart = start
		}
		lastBlank = trimmed == ""
		if progress != nil && off-lastReport >= 256<<20 {
			lastReport = off
			progress(off)
		}
		if isLast && msgStart >= 0 {
			return finalize(f, abs, msgStart, off, emit)
		}
		return nil
	}

	for {
		line, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			// Overlong line: keep consuming until its real newline/EOF.
			if err := handleLine(line, false); err != nil {
				return err
			}
			continue
		}
		if err == io.EOF {
			if len(line) > 0 {
				if err := handleLine(line, true); err != nil {
					return err
				}
			} else if msgStart >= 0 {
				return finalize(f, abs, msgStart, off, emit)
			}
			break
		}
		if err != nil {
			return err
		}
		if err := handleLine(line, false); err != nil {
			return err
		}
	}
	if progress != nil {
		progress(off)
	}
	return nil
}

// finalize re-reads the message header (span [start, nextStart)) and emits it.
// It uses ReadAt on the raw file so the bufio stream position is untouched.
func finalize(f *os.File, absPath string, start, nextStart int64, emit func(m Message) error) error {
	length := nextStart - start
	hdr := readHeader(f, start, length)
	m := parseHeaders(hdr)
	m.File = absPath
	m.Offset = start
	m.Length = length
	m.Size = length
	return emit(m)
}

// readHeader reads up to headerBudget bytes at start, stopping at the blank
// line that ends the header block.
func readHeader(f *os.File, start, length int64) []byte {
	n := int64(headerBudget)
	if length < n {
		n = length
	}
	buf := make([]byte, n)
	rn, _ := f.ReadAt(buf, start)
	if rn <= 0 {
		return nil
	}
	buf = buf[:rn]
	// Find header/body boundary: first blank line after the separator line.
	if i := headerBoundary(buf); i >= 0 {
		buf = buf[:i]
	}
	return buf
}

func headerBoundary(buf []byte) int {
	for i := 1; i < len(buf); i++ {
		if buf[i] == '\n' {
			// check blank line: next line is empty or CRLF empty
			if i+1 < len(buf) && (buf[i+1] == '\n' || (buf[i+1] == '\r' && i+2 < len(buf) && buf[i+2] == '\n')) {
				return i + 1
			}
		}
	}
	return -1
}

func parseHeaders(hdr []byte) Message {
	var m Message
	if len(hdr) == 0 {
		return m
	}
	text := string(hdr)
	// Drop the "From ..." separator line.
	if strings.HasPrefix(text, "From ") {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		} else {
			return m
		}
	}
	msg, err := mail.ReadMessage(strings.NewReader(text))
	if err != nil {
		// fall back to raw header iteration for malformed input
		parseRawHeaders(text, &m)
		return m
	}
	h := msg.Header
	if v := h.Get("From"); v != "" {
		if addrs, err := mail.ParseAddressList(v); err == nil && len(addrs) > 0 {
			m.FromName = addrs[0].Name
			m.FromAddr = strings.ToLower(addrs[0].Address)
			if i := strings.LastIndexByte(m.FromAddr, '@'); i >= 0 {
				m.FromDom = strings.ToLower(m.FromAddr[i+1:])
			}
		} else {
			// unparseable From: keep the raw value lowercased as the address
			m.FromAddr = strings.ToLower(strings.TrimSpace(v))
		}
	}
	m.Subject = h.Get("Subject")
	if v := h.Get("Date"); v != "" {
		if t, err := mail.ParseDate(v); err == nil {
			m.Date = t.Unix()
		}
	}
	m.ListID = normalizeListID(h.Get("List-Id"))
	m.Labels = h.Get("X-Gmail-Labels")
	return m
}

func parseRawHeaders(text string, m *Message) {
	lines := strings.Split(text, "\n")
	var lastKey string
	for _, ln := range lines {
		ln = strings.TrimRight(ln, "\r")
		if ln == "" {
			continue
		}
		if strings.HasPrefix(ln, " ") || strings.HasPrefix(ln, "\t") {
			continue // continuation of previous header
		}
		i := strings.IndexByte(ln, ':')
		if i <= 0 {
			lastKey = ""
			continue
		}
		key := strings.ToLower(strings.TrimSpace(ln[:i]))
		val := strings.TrimSpace(ln[i+1:])
		_ = lastKey
		switch key {
		case "from":
			if m.FromAddr == "" {
				if addrs, err := mail.ParseAddressList(val); err == nil && len(addrs) > 0 {
					m.FromName = addrs[0].Name
					m.FromAddr = strings.ToLower(addrs[0].Address)
					if j := strings.LastIndexByte(m.FromAddr, '@'); j >= 0 {
						m.FromDom = strings.ToLower(m.FromAddr[j+1:])
					}
				} else {
					m.FromAddr = strings.ToLower(val)
				}
			}
		case "subject":
			if m.Subject == "" {
				m.Subject = val
			}
		case "date":
			if m.Date == 0 {
				if t, err := mail.ParseDate(val); err == nil {
					m.Date = t.Unix()
				}
			}
		case "list-id":
			if m.ListID == "" {
				m.ListID = normalizeListID(val)
			}
		case "x-gmail-labels":
			if m.Labels == "" {
				m.Labels = val
			}
		}
	}
}

func normalizeListID(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if i := strings.IndexByte(v, '<'); i >= 0 {
		if j := strings.IndexByte(v[i:], '>'); j > i {
			return v[i+1 : i+j]
		}
	}
	// no brackets: take the last token (List-Id: Description <list.example.com>
	// without brackets sometimes appears as bare list name)
	fields := strings.Fields(v)
	if len(fields) > 0 {
		return fields[len(fields)-1]
	}
	return v
}

func filepathAbs(p string) (string, error) {
	return filepathAbsImpl(p)
}
