// Package ci is documented in doc.go.
package ci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// ErrMissingOption identifies a missing required functional option.
var ErrMissingOption = errors.New("missing required option")

type commandConfig struct {
	name   string
	args   []string
	dir    string
	env    []string
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

// CommandOption configures RunCommand and CommandOutput.
type CommandOption func(*commandConfig)

// WithCommand sets the required executable and its arguments.
func WithCommand(name string, args ...string) CommandOption {
	return func(c *commandConfig) { c.name, c.args = name, args }
}

// WithCommandDir sets the command's working directory.
func WithCommandDir(dir string) CommandOption {
	return func(c *commandConfig) { c.dir = dir }
}

// WithCommandEnv appends environment entries to os.Environ(). The last PATH
// entry also decides where a name without a slash is looked up, by the
// exec.LookPath rules.
func WithCommandEnv(kv ...string) CommandOption {
	return func(c *commandConfig) { c.env = append(c.env, kv...) }
}

// WithCommandStdin sets the input stream.
func WithCommandStdin(r io.Reader) CommandOption {
	return func(c *commandConfig) { c.stdin = r }
}

// WithCommandStdout sets the output stream, defaulting to os.Stdout.
func WithCommandStdout(w io.Writer) CommandOption {
	return func(c *commandConfig) { c.stdout = w }
}

// WithCommandStderr sets the error stream, defaulting to os.Stderr.
func WithCommandStderr(w io.Writer) CommandOption {
	return func(c *commandConfig) { c.stderr = w }
}

// RunCommand runs an executable with context cancellation and contextual errors.
// A stdin or output stream failure replaces a non-zero exit status or a signal
// it may have caused, unless the context is done.
func RunCommand(ctx context.Context, opts ...CommandOption) error {
	c := commandConfig{stdout: os.Stdout, stderr: os.Stderr}
	for _, opt := range opts {
		opt(&c)
	}
	if c.stdout == nil {
		c.stdout = os.Stdout
	}
	if c.stderr == nil {
		c.stderr = os.Stderr
	}
	if c.name == "" {
		return fmt.Errorf("RunCommand: command: %w", ErrMissingOption)
	}
	cmd := exec.CommandContext(ctx, c.name, c.args...)
	if pathList, ok := commandPath(c.env); ok && filepath.Base(c.name) == c.name {
		// os/exec has looked the name up in the PATH of this process.
		cmd.Path, cmd.Err = lookPathIn(c.name, pathList)
	}
	cmd.Dir, cmd.Env = c.dir, append(os.Environ(), c.env...)
	var errs streamErrors
	cmd.Stdin = errs.reader(c.stdin)
	cmd.Stdout, cmd.Stderr = errs.writer(c.stdout), errs.writer(c.stderr)
	err := cmd.Run()
	// At exit status 0 os/exec reports a stream failure itself, except an
	// EPIPE on stdin after the program stopped reading.
	var exit *exec.ExitError
	if streamErr := errs.first(); streamErr != nil && errors.As(err, &exit) &&
		ctx.Err() == nil {
		err = streamErr
	}
	if err != nil {
		return fmt.Errorf("run %s: %w", c.name, err)
	}
	return nil
}

// CommandOutput returns stdout; stderr goes to the configured writer.
func CommandOutput(ctx context.Context, opts ...CommandOption) (string, error) {
	var out bytes.Buffer
	opts = append(opts, WithCommandStdout(&out))
	if err := RunCommand(ctx, opts...); err != nil {
		return "", err
	}
	return out.String(), nil
}

// commandPath returns the value of the last PATH entry in env, the one the
// child gets.
func commandPath(env []string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], "PATH="); ok {
			return value, true
		}
	}
	return "", false
}

// lookPathIn finds file in pathList by the rules of exec.LookPath, which only
// reads the PATH of this process.
func lookPathIn(file, pathList string) (string, error) {
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" {
			// An empty element means the current directory, as in a shell.
			dir = "."
		}
		path := filepath.Join(dir, file)
		if !isExecutable(path) {
			continue
		}
		if !filepath.IsAbs(path) {
			return path, &exec.Error{Name: file, Err: exec.ErrDot}
		}
		return path, nil
	}
	return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
}

// eaccessFn checks access for the effective IDs, as exec.LookPath does. It is
// overridden in tests to simulate a kernel that cannot tell.
var eaccessFn = func(path string, mode uint32) error {
	return unix.Faccessat(unix.AT_FDCWD, path, mode, unix.AT_EACCESS)
}

// isExecutable follows exec.LookPath: any non-directory this process may
// execute; the mode bits decide only where the kernel cannot tell.
func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	err = eaccessFn(path, unix.X_OK)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return info.Mode().Perm()&0o111 != 0
	}
	return err == nil
}

// streamErrors keeps the first failure of the caller's streams. It outranks
// the exit status: after a writer fails, os/exec closes the pipe, and the
// child may die of SIGPIPE, which hides the real cause.
type streamErrors struct {
	mu  sync.Mutex
	err error
}

func (s *streamErrors) record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

func (s *streamErrors) first() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// writer leaves an *os.File as is, so the child inherits it directly. The
// wrapper is comparable: one writer for stdout and stderr gives equal
// wrappers, and os/exec still shares one pipe for both.
func (s *streamErrors) writer(w io.Writer) io.Writer {
	if f, ok := w.(*os.File); ok {
		return f
	}
	return recordingWriter{w: w, errs: s}
}

// reader leaves nil and an *os.File as they are, so os/exec keeps handing
// them to the child directly.
func (s *streamErrors) reader(r io.Reader) io.Reader {
	if r == nil {
		return nil
	}
	if f, ok := r.(*os.File); ok {
		return f
	}
	return recordingReader{r: r, errs: s}
}

type recordingWriter struct {
	w    io.Writer
	errs *streamErrors
}

func (r recordingWriter) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	switch {
	case err != nil:
		r.errs.record(err)
	case n < len(p):
		r.errs.record(io.ErrShortWrite)
	}
	return n, err
}

type recordingReader struct {
	r    io.Reader
	errs *streamErrors
}

func (r recordingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	// Only io.EOF itself ends the input: io.Copy treats a wrapped one as an
	// error, and so does os/exec.
	if err != nil && err != io.EOF {
		r.errs.record(err)
	}
	return n, err
}
