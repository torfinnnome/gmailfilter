package ingest

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"strings"
)

// ScanArchive streams a .tgz/.tar.gz archive, parsing every *.mbox member with
// the same state machine Scan uses on plain files, and re-qualifying message
// spans so a message is addressable as (archive, entry, offset, length) where
// offset/length count bytes of the decompressed member. The gzip stream is
// never seeked; preview text is captured during the pass via m.Preview.
func ScanArchive(path string, emit func(m Message) error, progress func(bytes int64)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	// Progress is reported in compressed bytes read, matching the file
	// size the caller passes as the total.
	cr := &countingReader{r: f}

	abs, err := filepathAbs(path)
	if err != nil {
		return err
	}

	gz, err := gzip.NewReader(cr)
	if err != nil {
		return fmt.Errorf("gzip %s: %w", path, err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("tar %s: %w", path, err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if !strings.HasSuffix(name, ".mbox") {
			continue
		}

		// Report progress from inside the member scan too: a single
		// huge mbox member would otherwise stay silent until it ends.
		n := 0
		wrapped := func(m Message) error {
			n++
			if progress != nil && n%10000 == 0 {
				progress(cr.n)
			}
			return emit(m)
		}
		entry := abs + "!" + name
		if _, err := scanStream(tr, entry, wrapped); err != nil {
			return fmt.Errorf("%s!%s: %w", path, name, err)
		}
		if progress != nil {
			progress(cr.n)
		}
	}
	return nil
}

// countingReader counts bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// scanStream runs the mbox state machine over a decompressed archive member.
// Per message it buffers at most headerBudget bytes (enough for header parsing
// and the stored preview); body bytes past that are counted, not copied.
func scanStream(r io.Reader, entry string, emit func(m Message) error) (int, error) {
	br := bufio.NewReaderSize(r, 1<<20)

	var (
		msgStart  int64 = -1 // offset of current message's separator line
		lastBlank bool
		off       int64 // byte offset of the NEXT line to be read
		n         int
		buf       []byte // current message bytes, capped at headerBudget
		full      bool   // buf hit the cap; stop copying, keep counting
	)

	flush := func(nextStart int64) error {
		if msgStart < 0 {
			return nil
		}
		m := parseHeaders(headerFromSlice(buf, nextStart-msgStart))
		m.File = entry
		m.Offset = msgStart
		m.Length = nextStart - msgStart
		m.Size = m.Length
		m.Preview = previewFromSlice(buf, m.Length)
		if err := emit(m); err != nil {
			return err
		}
		n++
		return nil
	}

	for {
		line, err := br.ReadSlice('\n')
		isLast := err == io.EOF
		if err != nil && err != bufio.ErrBufferFull && !isLast {
			return n, err
		}
		start := off
		off += int64(len(line))

		isSep := strings.HasPrefix(string(line), "From ") && (start == 0 || lastBlank)
		if isSep {
			if err := flush(start); err != nil {
				return n, err
			}
			msgStart = start
			buf = append(buf[:0], line...)
			full = false
		} else if msgStart >= 0 && !full {
			buf = append(buf, line...)
			if len(buf) >= headerBudget {
				buf = buf[:headerBudget]
				full = true
			}
		}
		lastBlank = strings.TrimRight(string(line), "\r\n") == ""

		if isLast {
			if len(line) > 0 || msgStart >= 0 {
				if err := flush(off); err != nil {
					return n, err
				}
			}
			break
		}
		if err == bufio.ErrBufferFull {
			continue // overlong line: consume until its real newline/EOF
		}
	}
	return n, nil
}

// headerFromSlice trims a raw message slice to its header block.
func headerFromSlice(raw []byte, length int64) []byte {
	if int64(len(raw)) > length {
		raw = raw[:length]
	}
	if i := headerBoundary(raw); i >= 0 {
		raw = raw[:i]
	}
	return raw
}

// previewFromSlice builds the same preview text readPreview produces for
// plain files: header block plus the first ~2 KiB of body.
func previewFromSlice(buf []byte, length int64) string {
	n := length
	if n > int64(len(buf)) {
		n = int64(len(buf))
	}
	raw := buf[:n]

	var body []byte
	if i := headerBoundary(raw); i >= 0 && i < len(raw) {
		body = raw[i+1:]
		raw = raw[:i+1]
	}
	if len(body) > 2048 {
		body = body[:2048]
	}
	return string(raw) + "\n--- body preview ---\n" + string(body)
}
