// Package ci is documented in doc.go.
package ci

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"golang.org/x/sys/unix"
)

func Test_validSegment(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"", false}, {".", false}, {"..", false}, {"/", false}, {"a/b", false},
		{"a\x00b", false}, {"\t", false}, {"\n", false}, {"\r", false}, {"\x1f", false},
		{"a\x7f", false}, {"\u0080", false}, {"\u009f", false}, {"\xff", false},
		{"...", true}, {".a", true}, {"a.", true}, {"a b", true}, {"é", true},
		{"\ufffd", true}, {"a\\b", true}, {"#?%", true}, {"\u00a0", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validSegment(tt.name); got != tt.want {
				t.Errorf("validSegment(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

// sizedInfo reports a size that differs from the data, as virtual files do.
type sizedInfo struct {
	fs.FileInfo
	size int64
}

func (i sizedInfo) Size() int64 { return i.size }

func resizedStat(stat func(*os.File) (fs.FileInfo, error),
	size int64) func(*os.File) (fs.FileInfo, error) {
	return func(f *os.File) (fs.FileInfo, error) {
		info, err := stat(f)
		return sizedInfo{info, size}, err
	}
}

func Test_openRegularFile(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "full")
	empty := filepath.Join(dir, "empty")
	fifo := filepath.Join(dir, "fifo")
	if err := os.WriteFile(full, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	stat := fileStatFn
	t.Cleanup(func() { fileStatFn = stat })
	failed := &fs.PathError{Op: "stat", Path: full, Err: syscall.EIO}
	for _, tt := range []struct {
		name, path string
		stat       func(*os.File) (fs.FileInfo, error)
		size       int64
		want       string
	}{
		{name: "regular", path: full, size: 7},
		{name: "empty", path: empty},
		{name: "missing", path: filepath.Join(dir, "missing"),
			want: filepath.Join(dir, "missing") + ": no such file"},
		{name: "directory", path: dir, want: dir + ": not a regular file"},
		{name: "fifo", path: fifo, want: fifo + ": not a regular file"},
		{name: "stat failure", path: full, want: failed.Error(),
			stat: func(*os.File) (fs.FileInfo, error) { return nil, failed }},
		{name: "data behind size 0", path: full, stat: resizedStat(stat, 0),
			want: full + ": data does not match the size 0"},
		{name: "size beyond data", path: full, stat: resizedStat(stat, 4096),
			want: full + ": data does not match the size 4096"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fileStatFn = stat
			if tt.stat != nil {
				fileStatFn = tt.stat
			}
			type result struct {
				f    *os.File
				size int64
				err  error
			}
			done := make(chan result, 1)
			go func() {
				f, size, err := openRegularFile(tt.path)
				done <- result{f, size, err}
			}()
			var got result
			select {
			case got = <-done:
			case <-time.After(lockPatience):
				t.Fatalf("opening %s hung", tt.path)
			}
			if tt.want != "" {
				if got.f != nil || got.err == nil ||
					!strings.Contains(got.err.Error(), tt.want) {
					t.Fatalf("openRegularFile(%s) = %v, %v, want error %q",
						tt.path, got.f, got.err, tt.want)
				}
				return
			}
			if got.err != nil || got.size != tt.size {
				t.Fatalf("openRegularFile(%s) = %d, %v, want %d",
					tt.path, got.size, got.err, tt.size)
			}
			data, err := io.ReadAll(got.f)
			_ = got.f.Close()
			if err != nil || int64(len(data)) != tt.size {
				t.Fatalf("read %q, error %v, want %d bytes", data, err, tt.size)
			}
		})
	}
}

func Test_exactReader(t *testing.T) {
	sentinel := errors.New("injected read error")
	for _, tt := range []struct {
		name string
		file io.Reader
		size int64
		data string
		want error
	}{
		{"exact", strings.NewReader("content"), 7, "content", nil},
		{"longer", strings.NewReader("content appended"), 7, "content", nil},
		{"empty", strings.NewReader("ignored"), 0, "", nil},
		{"shorter", strings.NewReader("con"), 7, "con", io.ErrUnexpectedEOF},
		{"failing", iotest.ErrReader(sentinel), 7, "", sentinel},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &exactReader{file: tt.file, left: tt.size, path: "/upload/file"}
			data, err := io.ReadAll(r)
			if string(data) != tt.data || !errors.Is(err, tt.want) ||
				(errors.Is(tt.want, io.ErrUnexpectedEOF) &&
					!strings.Contains(err.Error(), "/upload/file")) {
				t.Fatalf("read %q, error %v, want %q and %v", data, err, tt.data, tt.want)
			}
		})
	}
}
