// Package ci is documented in doc.go.
package ci

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// validSegment rejects names that could change the path or be lost in transit.
func validSegment(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/") &&
		utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0
}

// fileStatFn is overridden in tests to fail the metadata of an opened upload file.
var fileStatFn = (*os.File).Stat

// openRegularFile opens a file to upload and returns it with its size. O_NONBLOCK
// keeps a FIFO planted at the path from hanging the open.
//
// Type and size come from the descriptor, so a path swapped after an earlier check
// cannot slip through. Every error names the path; none of them is worth retrying.
func openRegularFile(path string) (*os.File, int64, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	size, err := regularFileSize(f, path)
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, size, nil
}

// regularFileSize accepts only a regular file whose data matches its size. Virtual
// files report 0 or a whole page, so the last reported byte, or the first for an
// empty file, is probed before anything is sent.
func regularFileSize(f *os.File, path string) (int64, error) {
	info, err := fileStatFn(f)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%s: not a regular file", path)
	}
	size := info.Size()
	n, err := f.ReadAt(make([]byte, 1), max(size-1, 0))
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if err == nil && int64(n) != min(size, 1) {
		err = fmt.Errorf("%s: data does not match the size %d", path, size)
	}
	return size, err
}

// exactReader yields exactly the size taken when an upload file was opened: bytes
// appended later are not sent, and a file that ends early gives an error naming
// the path instead of a short body.
type exactReader struct {
	file io.Reader
	left int64
	path string
}

func (r *exactReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n, err := r.file.Read(p[:min(int64(len(p)), r.left)])
	r.left -= int64(n)
	if errors.Is(err, io.EOF) && r.left > 0 {
		err = fmt.Errorf("%s: %w", r.path, io.ErrUnexpectedEOF)
	}
	return n, err
}
