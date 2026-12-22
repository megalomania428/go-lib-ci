// Package ci is documented in doc.go.
package ci

// cspell:ignore noexec pipefail

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func testScript(t *testing.T, body string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "command")
	if err := os.WriteFile(
		file,
		[]byte("#!/usr/bin/env bash\nset -euo pipefail\n"+body+"\n"),
		0o755,
	); err != nil {
		t.Fatal(err)
	}
	return file
}
func TestRunCommand(t *testing.T) {
	ctx := context.Background()
	if err := RunCommand(ctx); !errors.Is(err, ErrMissingOption) {
		t.Fatalf("missing: %v", err)
	}
	dir := t.TempDir()
	var out, diagnostic bytes.Buffer
	script := testScript(
		t,
		"printf '%s:%s:%s:' \"$PWD\" \"$CI_TEST_ONE\" "+
			"\"$CI_TEST_TWO\"; cat; printf 'warning' >&2",
	)
	err := RunCommand(
		ctx,
		WithCommand(script),
		WithCommandDir(dir),
		WithCommandEnv("CI_TEST_ONE=one"),
		WithCommandEnv("CI_TEST_TWO=two"),
		WithCommandStdin(
			strings.NewReader("input"),
		),
		WithCommandStdout(&out),
		WithCommandStderr(&diagnostic),
	)
	if err != nil || out.String() != dir+":one:two:input" ||
		diagnostic.String() != "warning" {
		t.Fatalf("command: %q %q %v", out.String(), diagnostic.String(), err)
	}
	for _, opts := range [][]CommandOption{
		{WithCommand(testScript(t, "exit 7"), "arg")},
		{WithCommand(filepath.Join(dir, "missing"))},
		{WithCommand("bash", "-c", "echo x"), WithCommandDir(filepath.Join(dir, "missing"))},
		{WithCommand("bash", "-c", "echo x"), WithCommandStdout(errorWriter{})},
		{WithCommand("bash", "-c", "cat"), WithCommandStdin(errorReader{})},
	} {
		if err := RunCommand(ctx, opts...); err == nil {
			t.Fatal("expected command error")
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := RunCommand(canceled, WithCommand("bash", "-c", "true")); err == nil {
		t.Fatal("expected cancellation")
	}
	if err := RunCommand(ctx, WithCommand("bash", "-c", "true")); err != nil {
		t.Fatal(err)
	}
}
func TestCommandWriterDefaults(t *testing.T) {
	err := RunCommand(context.Background(), WithCommand("bash", "-c", "true"),
		WithCommandStdout(nil), WithCommandStderr(nil))
	if err != nil {
		t.Fatal(err)
	}
	binary := testScript(t, "exit 7")
	err = RunCommand(context.Background(), WithCommand(binary,
		"https://user:secret-token@example.com/private.git", "--password=another-secret"))
	if err == nil || !strings.Contains(err.Error(), "exit status 7") ||
		!strings.Contains(err.Error(), binary) {
		t.Fatalf("command or exit status missing: %v", err)
	}
	secrets := []string{"user", "secret-token", "another-secret", "private.git"}
	for _, secret := range secrets {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("command argument leaked: %v", err)
		}
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("exit error lost: %v", err)
	}
}
func TestCommandOutput(t *testing.T) {
	var ignored bytes.Buffer
	out, err := CommandOutput(
		context.Background(),
		WithCommand("bash", "-c", "printf hello"),
		WithCommandStdout(&ignored),
		WithCommandStderr(io.Discard),
	)
	if err != nil || out != "hello" || ignored.Len() != 0 {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := CommandOutput(
		context.Background(),
		WithCommand("bash", "-c", "exit 2"),
	); err == nil {
		t.Fatal("expected failure")
	}
}

func TestRunCommandStreamErrorWins(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		opt  CommandOption
		want error
	}{
		{"writer beats exit status", "echo x; exit 3", WithCommandStdout(errorWriter{}),
			errWriteFailure},
		{"writer beats signal", "echo x; kill -9 $$", WithCommandStdout(errorWriter{}),
			errWriteFailure},
		{"short write beats exit status", "echo x; exit 3",
			WithCommandStdout(shortWriter{}), io.ErrShortWrite},
		{"reader beats exit status", "cat >/dev/null; exit 3",
			WithCommandStdin(errorReader{}), errReadFailure},
		{"EOF joined to a failure beats exit status", "cat >/dev/null; exit 3",
			WithCommandStdin(eofErrorReader{}), errReadFailure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := RunCommand(context.Background(), WithCommand(testScript(t, tt.body)),
				WithCommandStderr(io.Discard), tt.opt)
			var exit *exec.ExitError
			if !errors.Is(err, tt.want) || errors.As(err, &exit) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

// signalWriter fails every write and reports the first one.
type signalWriter chan struct{}

func (w signalWriter) Write([]byte) (int, error) {
	select {
	case w <- struct{}{}:
	default:
	}
	return 0, errWriteFailure
}

func TestRunCommandCanceledKeepsRunError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := testScript(t, "echo $$ >'"+pidFile+"'; echo x; exec sleep 30")
	failed := make(signalWriter, 1)
	done := make(chan error, 1)
	go func() {
		done <- RunCommand(ctx, WithCommand(script), WithCommandStdout(failed))
	}()
	select {
	case <-failed:
	case <-time.After(30 * time.Second):
		t.Fatal("the command wrote nothing")
	}
	cancel()
	select {
	case err := <-done:
		// The cancellation killed the command, and the error of that run must
		// stay, not the earlier write failure.
		pid, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != -1 ||
			strconv.Itoa(exit.Pid()) != strings.TrimSpace(string(pid)) ||
			errors.Is(err, errWriteFailure) {
			t.Fatalf("got %v, want the exit error of the killed run", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("cancellation did not stop the command")
	}
}
func TestRunCommandFileStreams(t *testing.T) {
	ctx := context.Background()
	input := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(input, []byte("file input"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(input)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	out, err := CommandOutput(ctx, WithCommand("cat"), WithCommandStdin(f))
	if err != nil || out != "file input" {
		t.Fatalf("file stdin: %q %v", out, err)
	}
	// One writer for both streams must keep sharing one pipe, which keeps the
	// order of the writes.
	var both bytes.Buffer
	err = RunCommand(ctx, WithCommand("bash", "-c", "printf a; printf b >&2; printf c"),
		WithCommandStdout(&both), WithCommandStderr(&both))
	if err != nil || both.String() != "abc" {
		t.Fatalf("shared writer: %q %v", both.String(), err)
	}
}

// pathProgram writes an executable named pathProgramName into dir that
// prints output.
func pathProgram(t *testing.T, dir, output string) {
	t.Helper()
	body := []byte("#!/bin/sh\nprintf '" + output + "'\n")
	if err := os.WriteFile(filepath.Join(dir, pathProgramName), body, 0o755); err != nil {
		t.Fatal(err)
	}
}

const pathProgramName = "ci-test-path-program"

func TestRunCommandPathFromEnv(t *testing.T) {
	ctx := context.Background()
	first, second, plain, dirs := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	pathProgram(t, first, "first")
	pathProgram(t, second, "second")
	notExecutable := filepath.Join(plain, pathProgramName)
	if err := os.WriteFile(notExecutable, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dirs, pathProgramName), 0o755); err != nil {
		t.Fatal(err)
	}
	// denyFirst refuses execution in first, as an ACL or a noexec mount would.
	eaccess := eaccessFn
	denyFirst := func(path string, mode uint32) error {
		if filepath.Dir(path) == first {
			return unix.EACCES
		}
		return eaccess(path, mode)
	}
	noEaccess := func(string, uint32) error { return unix.ENOSYS }
	refusedEaccess := func(string, uint32) error { return unix.EPERM }
	for _, tt := range []struct {
		name    string
		env     []string
		eaccess func(string, uint32) error
		want    string
	}{
		{"command PATH is searched", []string{"PATH=" + first}, nil, "first"},
		{"last PATH entry wins", []string{"PATH=" + first, "PATH=" + second}, nil,
			"second"},
		{"non-executable file and directory are skipped",
			[]string{"PATH=" + plain + ":" + dirs + ":" + second}, nil, "second"},
		{"file this process may not execute is skipped",
			[]string{"PATH=" + first + ":" + second}, denyFirst, "second"},
		{"mode bits decide without an access check",
			[]string{"PATH=" + plain + ":" + second}, noEaccess, "second"},
		{"mode bits decide when the access check is refused",
			[]string{"PATH=" + plain + ":" + second}, refusedEaccess, "second"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.eaccess != nil {
				orig := eaccessFn
				t.Cleanup(func() { eaccessFn = orig })
				eaccessFn = tt.eaccess
			}
			out, err := CommandOutput(ctx, WithCommand(pathProgramName),
				WithCommandEnv(tt.env...))
			if err != nil || out != tt.want {
				t.Fatalf("%q %v, want %q", out, err, tt.want)
			}
		})
	}
	// An empty command PATH finds nothing, even what the process PATH has.
	err := RunCommand(ctx, WithCommand("bash", "-c", "true"), WithCommandEnv("PATH="))
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("empty PATH: %v", err)
	}
	// A name with a slash is run as is.
	direct := filepath.Join(first, pathProgramName)
	out, err := CommandOutput(ctx, WithCommand(direct), WithCommandEnv("PATH="))
	if err != nil || out != "first" {
		t.Fatalf("direct path: %q %v", out, err)
	}
	// A program found only through a relative entry is refused, as exec.ErrDot.
	t.Chdir(second)
	err = RunCommand(ctx, WithCommand(pathProgramName),
		WithCommandEnv("PATH=:"+filepath.Join(plain, "missing")))
	if !errors.Is(err, exec.ErrDot) {
		t.Fatalf("relative PATH entry: %v", err)
	}
}

var (
	errWriteFailure = errors.New("write failure")
	errReadFailure  = errors.New("read failure")
)

type errorWriter struct{}

func (errorWriter) Write([]byte) (int, error) { return 0, errWriteFailure }

// shortWriter accepts nothing and reports no error.
type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) { return 0, nil }

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errReadFailure }

// eofErrorReader ends with io.EOF joined to a failure, which io.Copy treats as
// an error.
type eofErrorReader struct{}

func (eofErrorReader) Read([]byte) (int, error) {
	return 0, errors.Join(io.EOF, errReadFailure)
}

// readyWriter accepts every write and reports the first one.
type readyWriter chan struct{}

func (w readyWriter) Write(p []byte) (int, error) {
	select {
	case w <- struct{}{}:
	default:
	}
	return len(p), nil
}

// lateReader waits for the signal, then returns data and a failure from one
// read.
type lateReader struct{ ready <-chan struct{} }

func (r lateReader) Read(p []byte) (int, error) {
	<-r.ready
	return copy(p, "x"), errReadFailure
}

func TestRunCommandExitZeroKeepsResult(t *testing.T) {
	// The command closes its stdin before it writes and exits 0, so os/exec
	// drops the EPIPE of the stdin copy, and the reader failure must not
	// replace that success.
	ready := make(readyWriter, 1)
	err := RunCommand(context.Background(),
		WithCommand(testScript(t, "exec 0<&-; echo closed")),
		WithCommandStdin(lateReader{ready}), WithCommandStdout(ready))
	if err != nil {
		t.Fatalf("got %v, want success", err)
	}
}

func withDeletedCWD(t *testing.T, fn func()) {
	t.Helper()
	old, err := os.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Chdir(); err != nil {
			t.Fatal(err)
		}
	}()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	fn()
}
