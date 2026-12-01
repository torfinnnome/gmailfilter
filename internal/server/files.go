package server

import (
	"io"
	"os"
	"sync"
)

// fileCache keeps one open handle per source mbox for cheap seeks.
type fileCache struct {
	mu sync.Mutex
	m  map[string]*os.File
}

func newFileCache() *fileCache {
	return &fileCache{m: make(map[string]*os.File)}
}

// Open returns a cached open handle for path.
func (c *fileCache) Open(path string) (*os.File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f, ok := c.m[path]; ok {
		return f, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	c.m[path] = f
	return f, nil
}

// readPreview extracts the header block plus the first ~2 KiB of the body
// from a message span.
func readPreview(f *os.File, offset, length int64) (string, error) {
	n := length
	if n > 64<<10 {
		n = 64 << 10
	}
	buf := make([]byte, n)
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	rn, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	buf = buf[:rn]

	// find header/body boundary
	body := []byte{}
	if i := headerEnd(buf); i >= 0 && i < len(buf) {
		buf = buf[:i]
	}
	// trim body preview to ~2 KiB
	if len(body) > 2048 {
		body = body[:2048]
	}
	return string(buf) + "\n--- body preview ---\n" + string(body), nil
}

func headerEnd(buf []byte) int {
	for i := 1; i < len(buf); i++ {
		if buf[i] == '\n' {
			if i+1 < len(buf) && (buf[i+1] == '\n' || (buf[i+1] == '\r' && i+2 < len(buf) && buf[i+2] == '\n')) {
				return i + 1
			}
		}
	}
	return -1
}
