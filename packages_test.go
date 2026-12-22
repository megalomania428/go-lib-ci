// cspell:ignore dpkg deinstall reinstreq
package ci

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const dpkgSample = `Package: bash
Status: install ok installed
Version: 5.2

Package: jq
Status: deinstall ok config-files
Version: 1.6

Package: fuse3
Status: install ok installed
Version: 3.14
`

func TestReadInstalledPackages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status")
	if err := os.WriteFile(path, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}
	got, err := readInstalledPackages(path)
	if err != nil {
		t.Fatalf("readInstalledPackages: %v", err)
	}
	want := map[string]bool{"bash": true, "fuse3": true}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %v", len(got), len(want), got)
	}
	for k := range want {
		if !got[k] {
			t.Errorf("missing installed package %s", k)
		}
	}
	if got["jq"] {
		t.Errorf("jq must not be reported as installed (deinstall state)")
	}
}

// writeFakeSudo creates an executable shell script at dir/name that exits with
// the given code and prints its arguments to stdout.
func writeFakeSudo(t *testing.T, dir, name string, code int) string {
	t.Helper()
	path := filepath.Join(dir, name)
	body := "#!/bin/sh\necho \"sudo: $*\"\nexit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake sudo %s: %v", name, err)
	}
	return path
}

func TestEnsurePackages(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status")
	if err := os.WriteFile(statusPath, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	fakeOK := writeFakeSudo(t, dir, "sudo-ok", 0)
	fakeFail := writeFakeSudo(t, dir, "sudo-fail", 7)
	lockPath := filepath.Join(dir, "test.lock")

	missingStatusPath := filepath.Join(dir, "missing-status")

	type args struct {
		ctx      context.Context
		packages []string
		opts     EnsurePackagesOptions
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		errSub  string
	}{
		{
			name: "empty package list returns nil",
			args: args{
				ctx:      context.Background(),
				packages: nil,
				opts:     EnsurePackagesOptions{DpkgStatusFile: statusPath},
			},
			wantErr: false,
		},
		{
			name: "all packages already installed",
			args: args{
				ctx:      context.Background(),
				packages: []string{"bash", "fuse3"},
				opts: EnsurePackagesOptions{
					DpkgStatusFile: statusPath,
					Stdout:         io.Discard,
					Stderr:         io.Discard,
				},
			},
			wantErr: false,
		},
		{
			name: "install missing via fake sudo",
			args: args{
				ctx:      context.Background(),
				packages: []string{"bash", "missing-pkg"},
				opts: EnsurePackagesOptions{
					DpkgStatusFile: statusPath,
					Stdout:         io.Discard,
					Stderr:         io.Discard,
					LockPath:       lockPath,
					SudoBinary:     fakeOK,
					AptGetBinary:   "apt-get",
				},
			},
			wantErr: false,
		},
		{
			name: "update failure propagates apt-get error",
			args: args{
				ctx:      context.Background(),
				packages: []string{"bash", "missing-pkg"},
				opts: EnsurePackagesOptions{
					DpkgStatusFile: statusPath,
					Stdout:         io.Discard,
					Stderr:         io.Discard,
					LockPath:       lockPath,
					SudoBinary:     fakeFail,
					AptGetBinary:   "apt-get",
				},
			},
			wantErr: true,
			errSub:  "apt-get update",
		},
		{
			name: "dpkg status unreadable",
			args: args{
				ctx:      context.Background(),
				packages: []string{"bash"},
				opts: EnsurePackagesOptions{
					DpkgStatusFile: missingStatusPath,
					Stdout:         io.Discard,
					Stderr:         io.Discard,
				},
			},
			wantErr: true,
			errSub:  "read dpkg status",
		},
		{
			name: "empty package name returns error",
			args: args{
				ctx:      context.Background(),
				packages: []string{"bash", ""},
				opts: EnsurePackagesOptions{
					DpkgStatusFile: statusPath,
					Stdout:         io.Discard,
					Stderr:         io.Discard,
				},
			},
			wantErr: true,
			errSub:  "empty package name",
		},
		{
			name: "duplicate packages deduplicated",
			args: args{
				ctx:      context.Background(),
				packages: []string{"bash", "fuse3", "bash"},
				opts: EnsurePackagesOptions{
					DpkgStatusFile: statusPath,
					Stdout:         io.Discard,
					Stderr:         io.Discard,
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := EnsurePackages(tt.args.ctx, tt.args.packages, tt.args.opts)
			if (err != nil) != tt.wantErr {
				t.Errorf("EnsurePackages() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errSub != "" && !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("EnsurePackages() error = %v, want substring %q", err, tt.errSub)
			}
		})
	}
}

func TestEnsurePackagesLockPathEnv(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status")
	if err := os.WriteFile(statusPath, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}
	envLock := filepath.Join(dir, "env.lock")
	t.Setenv(AptLockPathEnv, envLock)
	fakeOK := writeFakeSudo(t, dir, "sudo-ok", 0)
	var stdout, stderr bytes.Buffer
	err := EnsurePackages(
		context.Background(), []string{"missing-pkg"}, EnsurePackagesOptions{
			DpkgStatusFile: statusPath,
			Stdout:         &stdout,
			Stderr:         &stderr,
			SudoBinary:     fakeOK,
			AptGetBinary:   "apt-get",
		},
	)
	if err != nil {
		t.Fatalf("EnsurePackages via env lock: %v", err)
	}
	if _, err := os.Stat(envLock); err != nil {
		t.Errorf("env-based lock path not created: %v", err)
	}
	if !strings.Contains(stdout.String(), "install") {
		t.Errorf("expected install log, got: %q", stdout.String())
	}
}

func TestEnsurePackagesLockAcquireFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file lock semantics differ on windows")
	}

	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status")
	if err := os.WriteFile(statusPath, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("seed blocker: %v", err)
	}
	// Lock path inside a non-directory file -> open fails with ENOTDIR.
	badLock := filepath.Join(blocker, "sub.lock")

	err := EnsurePackages(
		context.Background(), []string{"missing-pkg"}, EnsurePackagesOptions{
			DpkgStatusFile: statusPath,
			Stdout:         io.Discard,
			Stderr:         io.Discard,
			LockPath:       badLock,
		},
	)
	if err == nil || !strings.Contains(err.Error(), "acquire apt lock") {
		t.Fatalf("expected lock acquire error, got %v", err)
	}
}

func TestEnsurePackagesDefaultsStdoutStderr(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status")
	if err := os.WriteFile(statusPath, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	err := EnsurePackages(
		context.Background(), []string{"bash"}, EnsurePackagesOptions{
			DpkgStatusFile: statusPath,
		},
	)
	if err != nil {
		t.Fatalf("EnsurePackages default writers: %v", err)
	}
}

// TestEnsurePackagesDefaultStatusFile covers the defaultDpkgStatusFile fallback
// branch: empty DpkgStatusFile must resolve to the real dpkg status database.
func TestEnsurePackagesDefaultStatusFile(t *testing.T) {
	if _, err := os.Stat(defaultDpkgStatusFile); err != nil {
		t.Skipf("system dpkg status file not available: %v", err)
	}
	err := EnsurePackages(
		context.Background(), []string{"bash"}, EnsurePackagesOptions{},
	)
	if err != nil {
		t.Fatalf("EnsurePackages with default status file: %v", err)
	}
}

func Test_runAptGet(t *testing.T) {
	dir := t.TempDir()
	fakeOK := writeFakeSudo(t, dir, "sudo-ok", 0)
	fakeFail := writeFakeSudo(t, dir, "sudo-fail", 4)

	type args struct {
		ctx  context.Context
		sudo string
		apt  string
		args []string
	}
	tests := []struct {
		name       string
		args       args
		wantStdout string
		wantStderr string
		wantErr    bool
	}{
		{
			name: "successful run captures stdout",
			args: args{
				ctx:  context.Background(),
				sudo: fakeOK,
				apt:  "apt-get",
				args: []string{"update"},
			},
			wantStdout: "sudo: apt-get update\n",
			wantStderr: "",
			wantErr:    false,
		},
		{
			name: "missing sudo binary errors",
			args: args{
				ctx:  context.Background(),
				sudo: filepath.Join(dir, "does-not-exist"),
				apt:  "apt-get",
				args: []string{"update"},
			},
			wantStdout: "",
			wantStderr: "",
			wantErr:    true,
		},
		{
			name: "non-zero exit returns error",
			args: args{
				ctx:  context.Background(),
				sudo: fakeFail,
				apt:  "apt-get",
				args: []string{"install", "foo"},
			},
			wantStdout: "sudo: apt-get install foo\n",
			wantStderr: "",
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout := &bytes.Buffer{}
			stderr := &bytes.Buffer{}
			err := runAptGet(
				tt.args.ctx, tt.args.sudo, tt.args.apt, stdout, stderr,
				tt.args.args...,
			)
			if (err != nil) != tt.wantErr {
				t.Errorf("runAptGet() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if gotStdout := stdout.String(); gotStdout != tt.wantStdout {
				t.Errorf("runAptGet() stdout = %q, want %q", gotStdout, tt.wantStdout)
			}
			if gotStderr := stderr.String(); gotStderr != tt.wantStderr {
				t.Errorf("runAptGet() stderr = %q, want %q", gotStderr, tt.wantStderr)
			}
		})
	}
}

func Test_runAptGetCancel(t *testing.T) {
	dir := t.TempDir()
	// Script that sleeps long enough for context cancellation to fire.
	path := filepath.Join(dir, "sudo-sleep")
	body := "#!/bin/sh\nsleep 30\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake sudo: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	err := runAptGet(ctx, path, "apt-get", io.Discard, io.Discard)
	if err == nil {
		t.Fatal("runAptGet() expected error on context cancel, got nil")
	}
}

func Test_runAptGetCancelKillError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("syscall.Kill not available on windows")
	}
	tests := []struct {
		name    string
		killErr error
		wantNil bool // cmd.Run returns nil when Cancel returns ErrProcessDone
		wantErr error
	}{
		{
			// ESRCH → os.ErrProcessDone tells exec the process is already done;
			// cmd.Run succeeds (returns nil) rather than surfacing a kill error.
			name:    "ESRCH maps to ErrProcessDone, Run returns nil",
			killErr: syscall.ESRCH,
			wantNil: true,
		},
		{
			name:    "other kill error propagates through Run",
			killErr: syscall.EPERM,
			wantErr: syscall.EPERM,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sudo-sleep")
			// Script exits on its own quickly; the mocked killFn never sends a
			// real signal, so the process must not block forever.
			if err := os.WriteFile(path, []byte("#!/bin/sh\nsleep 1\n"), 0o755); err != nil {
				t.Fatalf("write fake sudo: %v", err)
			}
			orig := killFn
			t.Cleanup(func() { killFn = orig })
			killFn = func(_ int, _ syscall.Signal) error { return tt.killErr }
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()
			err := runAptGet(ctx, path, "apt-get", io.Discard, io.Discard)
			if tt.wantNil {
				if err != nil {
					t.Fatalf("runAptGet() error = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("runAptGet() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func Test_readInstalledPackages(t *testing.T) {
	dir := t.TempDir()
	goodPath := filepath.Join(dir, "status")
	if err := os.WriteFile(goodPath, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}
	missingPath := filepath.Join(dir, "missing-status")
	trailingPath := filepath.Join(dir, "trailing-status")
	if err := os.WriteFile(trailingPath,
		[]byte("Package: curl\nStatus: install ok installed\n"),
		0o644,
	); err != nil {
		t.Fatalf("write trailing sample: %v", err)
	}
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}
	heldPath := write("held-status", "Package: vim\nStatus: hold ok installed\n")
	fieldsPath := write("fields-status", "garbage\npackage:\tcurl\n"+
		"Description: tool\n Package: fake\nSTATUS:  install  ok  installed\n")
	statesPath := write("states-status", "Package: a\nStatus: install ok half-installed\n\n"+
		"Package: b\nStatus: install reinstreq installed\n\n"+
		"Package: c\nStatus: purge ok not-installed\n")
	crlfPath := write("crlf-status", "Package: crlf\r\nStatus: install ok installed\r\n\r\n")

	type args struct {
		path string
	}
	tests := []struct {
		name    string
		args    args
		want    map[string]bool
		wantErr bool
	}{
		{
			name:    "parses installed packages skipping deinstall",
			args:    args{path: goodPath},
			want:    map[string]bool{"bash": true, "fuse3": true},
			wantErr: false,
		},
		{
			name:    "missing file returns error",
			args:    args{path: missingPath},
			want:    nil,
			wantErr: true,
		},
		{
			name:    "trailing record without blank line is flushed",
			args:    args{path: trailingPath},
			want:    map[string]bool{"curl": true},
			wantErr: false,
		},
		{
			name:    "held package counts as installed",
			args:    args{path: heldPath},
			want:    map[string]bool{"vim": true},
			wantErr: false,
		},
		{
			name:    "field names ignore case and spacing, continuations are skipped",
			args:    args{path: fieldsPath},
			want:    map[string]bool{"curl": true},
			wantErr: false,
		},
		{
			name:    "other states are not installed",
			args:    args{path: statesPath},
			want:    map[string]bool{},
			wantErr: false,
		},
		{
			name:    "CRLF line endings",
			args:    args{path: crlfPath},
			want:    map[string]bool{"crlf": true},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readInstalledPackages(tt.args.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("readInstalledPackages() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("readInstalledPackages() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_acquireFileLock(t *testing.T) {
	dir := t.TempDir()
	goodPath := filepath.Join(dir, "ok.lock")
	badParent := filepath.Join(dir, "blocker")
	if err := os.WriteFile(badParent, []byte("x"), 0o644); err != nil {
		t.Fatalf("seed blocker: %v", err)
	}
	badPath := filepath.Join(badParent, "sub.lock") // open fails: ENOTDIR

	type args struct {
		ctx  context.Context
		path string
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		errSub  string
	}{
		{
			name:    "acquires and releases flock",
			args:    args{ctx: context.Background(), path: goodPath},
			wantErr: false,
		},
		{
			name: "context canceled before flock aborts",
			args: args{ctx: func() context.Context {
				c, cancel := context.WithCancel(context.Background())
				cancel()
				return c
			}(), path: goodPath},
			wantErr: true,
			errSub:  context.Canceled.Error(),
		},
		{
			name:    "open failure returns error",
			args:    args{ctx: context.Background(), path: badPath},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unlock, err := acquireFileLock(tt.args.ctx, tt.args.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("acquireFileLock() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil {
				if tt.errSub != "" && !strings.Contains(err.Error(), tt.errSub) {
					t.Errorf("acquireFileLock() error = %v, want substring %q", err, tt.errSub)
				}
				return
			}
			if unlock == nil {
				t.Fatalf("unlock func is nil")
			}
			unlock()
			// Re-lock the same path to verify release worked.
			unlock2, err := acquireFileLock(context.Background(), tt.args.path)
			if err != nil {
				t.Fatalf("reacquire after release failed: %v", err)
			}
			unlock2()
		})
	}
}

func Test_acquireFileLockIdempotent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("flock not available on windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "idem.lock")
	unlock, err := acquireFileLock(context.Background(), path)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	// Second call must not panic or deadlock.
	unlock()
	unlock()
}

func Test_acquireFileLockContention(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("flock not available on windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "contention.lock")
	unlock, err := acquireFileLock(context.Background(), path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	busy := busyLockSignal(t)

	// Second concurrent acquire must wait until the holder releases.
	type result struct {
		unlock func()
		err    error
	}
	secondDone := make(chan result, 1)
	go func() {
		u, err := acquireFileLock(context.Background(), path)
		secondDone <- result{u, err}
	}()
	waitEvent(t, busy, "second acquire attempt")
	select {
	case <-secondDone:
		t.Fatalf("second acquire returned while the lock was held")
	default:
	}
	unlock()
	select {
	case res := <-secondDone:
		if res.err != nil {
			t.Fatalf("second acquire after release failed: %v", res.err)
		}
		res.unlock()
	case <-time.After(lockPatience):
		t.Fatalf("second acquire did not complete after release")
	}
}

// Test_readInstalledPackagesLongField feeds a 2 MiB field of an unrelated
// package, which must not break the lookup, and a directory, whose read fails.
func Test_readInstalledPackagesLongField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status")
	huge := "Package: big\nDescription: " + strings.Repeat("a", 2*1024*1024) +
		"\n\n" + dpkgSample
	if err := os.WriteFile(path, []byte(huge), 0o644); err != nil {
		t.Fatalf("write huge: %v", err)
	}
	got, err := readInstalledPackages(path)
	want := map[string]bool{"bash": true, "fuse3": true}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("readInstalledPackages() = %v, %v, want %v", got, err, want)
	}
	if _, err := readInstalledPackages(dir); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("expected a read error for a directory, got %v", err)
	}
}

// TestEnsurePackagesDefaultBinaries covers the `sudo == ""` and `apt == ""`
// fallback branches by putting fake `sudo` and `apt-get` binaries on PATH.
func TestEnsurePackagesDefaultBinaries(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-oriented shell wrapper test")
	}

	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status")
	if err := os.WriteFile(statusPath, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	fakeBin := filepath.Join(dir, "bin")
	if err := os.Mkdir(fakeBin, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	for _, name := range []string{"sudo", "apt-get"} {
		p := filepath.Join(fakeBin, name)
		body := "#!/bin/sh\nexit 0\n"
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	// Prepend our fake bin dir to PATH; runAptGet uses os.Environ.
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
	var stdout, stderr bytes.Buffer
	err := EnsurePackages(
		context.Background(), []string{"bash", "missing-pkg"},
		EnsurePackagesOptions{
			DpkgStatusFile: statusPath,
			Stdout:         &stdout,
			Stderr:         &stderr,
			LockPath:       filepath.Join(dir, "lock"),
		},
	)
	if err != nil {
		t.Fatalf("EnsurePackages default binaries: %v", err)
	}
	if !strings.Contains(stdout.String(), "install") {
		t.Errorf("expected install log, got: %q", stdout.String())
	}
}

// TestEnsurePackagesInstallError covers the `apt-get install` failure branch:
// the fake sudo exits 0 for `update` but non-zero for `install`.
func TestEnsurePackagesInstallError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-oriented shell wrapper test")
	}

	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status")
	if err := os.WriteFile(statusPath, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	// sudo wrapper: exit 0 unless "install" appears in argv.
	sudoPath := filepath.Join(dir, "sudo")
	sudoBody := `#!/bin/sh
for a in "$@"; do if [ "$a" = "install" ]; then exit 9; fi; done
echo "sudo: $*"
exit 0
`
	if err := os.WriteFile(sudoPath, []byte(sudoBody), 0o755); err != nil {
		t.Fatalf("write fake sudo: %v", err)
	}
	aptPath := filepath.Join(dir, "apt-get")
	if err := os.WriteFile(aptPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake apt-get: %v", err)
	}
	err := EnsurePackages(
		context.Background(), []string{"bash", "missing-pkg"},
		EnsurePackagesOptions{
			DpkgStatusFile: statusPath,
			Stdout:         io.Discard,
			Stderr:         io.Discard,
			LockPath:       filepath.Join(dir, "lock"),
			SudoBinary:     sudoPath,
			AptGetBinary:   aptPath,
		},
	)
	if err == nil || !strings.Contains(err.Error(), "apt-get install") {
		t.Fatalf("expected apt-get install error, got %v", err)
	}
}

// TestEnsurePackagesDefaultLockPath covers the `lockPath == ""` branch falling
// back to DefaultAptLockPath when neither opts.LockPath nor env is set.
func TestEnsurePackagesDefaultLockPath(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-oriented shell wrapper test")
	}
	t.Setenv(AptLockPathEnv, "")

	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status")
	if err := os.WriteFile(statusPath, []byte(dpkgSample), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}
	fakeBin := filepath.Join(dir, "bin")
	if err := os.Mkdir(fakeBin, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	for _, name := range []string{"sudo", "apt-get"} {
		p := filepath.Join(fakeBin, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
	// DefaultAptLockPath is a const pointing to /var/lock/... which is not
	// writable as non-root, so the test asserts that lock acquisition fails
	// with an error mentioning the default path.
	err := EnsurePackages(
		context.Background(), []string{"bash", "missing-pkg"},
		EnsurePackagesOptions{
			DpkgStatusFile: statusPath,
			Stdout:         io.Discard,
			Stderr:         io.Discard,
		},
	)
	if err == nil {
		// On hosts where /var/lock happens to be writable, this succeeds.
		return
	}
	if !strings.Contains(err.Error(), "acquire apt lock") {
		t.Fatalf("expected lock acquire error referencing default path, got %v", err)
	}
	if !strings.Contains(err.Error(), DefaultAptLockPath) {
		t.Errorf("expected error to mention %q, got %v", DefaultAptLockPath, err)
	}
}

// Test_acquireFileLockFlockError covers the branch where flock itself returns
// an error (not caused by context cancellation and not an open failure).
func Test_acquireFileLockFlockError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "flock-err.lock")
	sentinel := errors.New("injected flock error")
	orig := flockFn
	t.Cleanup(func() { flockFn = orig })
	flockFn = func(fd, how int) error {
		if how == unix.LOCK_EX|unix.LOCK_NB {
			return sentinel
		}
		return orig(fd, how)
	}
	_, err := acquireFileLock(context.Background(), path)
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel flock error, got %v", err)
	}
}

// lockPatience bounds the wait for an event that comes at once on a healthy
// host; it only catches a hang.
const lockPatience = 30 * time.Second

// busyLockSignal wraps flockFn to report each attempt refused because the lock
// is held, so a test knows a caller is waiting.
func busyLockSignal(t *testing.T) <-chan struct{} {
	t.Helper()
	orig := flockFn
	busy := make(chan struct{}, 1)
	flockFn = func(fd, how int) error {
		err := orig(fd, how)
		if errors.Is(err, unix.EWOULDBLOCK) {
			select {
			case busy <- struct{}{}:
			default:
			}
		}
		return err
	}
	t.Cleanup(func() { flockFn = orig })
	return busy
}

func waitEvent(t *testing.T, events <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-events:
	case <-time.After(lockPatience):
		t.Fatalf("%s did not happen", what)
	}
}

// lockFileDescriptors lists the descriptors of this process open on path.
func lockFileDescriptors(t *testing.T, path string) []int {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	var fds []int
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err == nil && target == resolved {
			fd, err := strconv.Atoi(entry.Name())
			if err != nil {
				t.Fatal(err)
			}
			fds = append(fds, fd)
		}
	}
	return fds
}

// lockFileAccess returns the access mode the descriptor fd was opened with.
func lockFileAccess(t *testing.T, fd int) int {
	t.Helper()
	info, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(fd))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(info), "\n") {
		if value, ok := strings.CutPrefix(line, "flags:"); ok {
			flags, err := strconv.ParseInt(strings.TrimSpace(value), 8, 64)
			if err != nil {
				t.Fatal(err)
			}
			return int(flags) & unix.O_ACCMODE
		}
	}
	t.Fatalf("no flags for descriptor %d", fd)
	return 0
}

func Test_acquireFileLockCanceled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "canceled.lock")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireFileLock(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a canceled call must not touch the lock file: %v", err)
	}
}

// lockAttemptSignal wraps flockFn to report each attempt to take the lock
// before it is made, whether the attempt waits or not.
func lockAttemptSignal(t *testing.T) <-chan struct{} {
	t.Helper()
	orig := flockFn
	attempts := make(chan struct{}, 1)
	flockFn = func(fd, how int) error {
		if how&unix.LOCK_EX != 0 {
			select {
			case attempts <- struct{}{}:
			default:
			}
		}
		return orig(fd, how)
	}
	t.Cleanup(func() { flockFn = orig })
	return attempts
}

func Test_acquireFileLockCancelWhileBusy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("lock descriptors are counted via /proc/self/fd")
	}
	for _, tt := range []struct {
		name      string
		hold      func(t *testing.T, path string) (release func())
		holderFDs int
	}{
		{"holder in this process", func(t *testing.T, path string) func() {
			unlock, err := acquireFileLock(context.Background(), path)
			if err != nil {
				t.Fatalf("hold the lock: %v", err)
			}
			return unlock
		}, 1},
		{"holder in another process", func(t *testing.T, path string) func() {
			cmd := exec.Command("flock", path, "sh", "-c", "echo locked; read x")
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			release := func() {
				_ = stdin.Close()
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			ready := make(chan error, 1)
			go func() {
				line, err := bufio.NewReader(stdout).ReadString('\n')
				if err == nil && line != "locked\n" {
					err = fmt.Errorf("unexpected output %q", line)
				}
				ready <- err
			}()
			select {
			case err := <-ready:
				if err != nil {
					release()
					t.Fatalf("flock holder: %v", err)
				}
			case <-time.After(lockPatience):
				release()
				t.Fatal("flock holder did not take the lock")
			}
			return release
		}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "busy.lock")
			release := tt.hold(t, path)
			defer release()
			attempts := lockAttemptSignal(t)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, err := acquireFileLock(ctx, path)
				done <- err
			}()
			// Canceling only after the first attempt makes a wait that
			// ignores the context hang below.
			waitEvent(t, attempts, "lock attempt")
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected context.Canceled, got %v", err)
				}
			case <-time.After(lockPatience):
				t.Fatal("cancellation did not end the wait for the lock")
			}
			if fds := lockFileDescriptors(t, path); len(fds) != tt.holderFDs {
				t.Fatalf("descriptors open on the lock file: %v, want %d of the holder",
					fds, tt.holderFDs)
			}
		})
	}
}

// Test_acquireFileLockKeepsNoState locks many files: even a few bytes a call
// keeps per path after unlock add up to more than the limit.
func Test_acquireFileLockKeepsNoState(t *testing.T) {
	dir := t.TempDir()
	liveHeap := func() int64 {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}
	before := liveHeap()
	for i := range 10000 {
		path := filepath.Join(dir, strconv.Itoa(i)+".lock")
		unlock, err := acquireFileLock(context.Background(), path)
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		unlock()
	}
	if grown := liveHeap() - before; grown > 64<<10 {
		t.Fatalf("live heap grew by %d bytes after the locks were released", grown)
	}
}

func Test_acquireFileLockMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mode.lock")
	for _, step := range []string{"new file", "own empty file with another mode"} {
		unlock, err := acquireFileLock(context.Background(), path)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		unlock()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if info.Mode().Perm() != 0o666 {
			t.Fatalf("%s: mode %v, want 0666", step, info.Mode())
		}
		if err := os.Chmod(path, 0o444); err != nil {
			t.Fatal(err)
		}
	}
}

// Test_acquireFileLockReadOnly inspects the descriptor itself, since root
// could open these files for writing as well.
func Test_acquireFileLockReadOnly(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("descriptor access modes are read via /proc/self/fdinfo")
	}
	dir := t.TempDir()
	full := filepath.Join(dir, "full.lock")
	if err := os.WriteFile(full, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o444); err != nil {
		t.Fatal(err)
	}
	// The umask may trim the modes that the checks below expect.
	for _, file := range []string{full, target} {
		if err := os.Chmod(file, 0o444); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(dir, "foreign.lock")
	if err := os.WriteFile(foreign, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Only root can give a file away, so another owner is reported by fstat.
	fstat := fstatFn
	t.Cleanup(func() { fstatFn = fstat })
	for _, tt := range []struct {
		name, path, file string
		mode             fs.FileMode
	}{
		{"non-empty file", full, full, 0o444},
		{"own empty file behind a symlink", link, target, 0o444},
		{"empty file of another user", foreign, foreign, 0o600},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fstatFn = fstat
			if tt.path == foreign {
				fstatFn = func(fd int, st *unix.Stat_t) error {
					err := fstat(fd, st)
					st.Uid = uint32(os.Geteuid()) + 1
					return err
				}
			}
			unlock, err := acquireFileLock(context.Background(), tt.path)
			if err != nil {
				t.Fatal(err)
			}
			fds := lockFileDescriptors(t, tt.path)
			if len(fds) != 1 || lockFileAccess(t, fds[0]) != unix.O_RDONLY {
				t.Fatalf("descriptors %v, want one read-only", fds)
			}
			unlock()
			info, err := os.Stat(tt.file)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != tt.mode {
				t.Fatalf("mode %v, want %v", info.Mode(), tt.mode)
			}
		})
	}
}

func Test_acquireFileLockOtherFileKeepsMode(t *testing.T) {
	for _, tt := range []struct {
		name  string
		shift func(*unix.Stat_t)
	}{
		{"other inode", func(st *unix.Stat_t) { st.Ino++ }},
		{"other device", func(st *unix.Stat_t) { st.Dev++ }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "swapped.lock")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			// lstat sees another regular file, as after a swap between the
			// open and the check, so the opened file keeps its mode.
			lstat := lstatFn
			t.Cleanup(func() { lstatFn = lstat })
			lstatFn = func(name string, st *unix.Stat_t) error {
				err := lstat(name, st)
				tt.shift(st)
				return err
			}
			unlock, err := acquireFileLock(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("mode %v, want 0600", info.Mode())
			}
		})
	}
}

func Test_acquireFileLockNotRegular(t *testing.T) {
	dir := t.TempDir()
	directory := filepath.Join(dir, "dir.lock")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.lock")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{directory, fifo} {
		done := make(chan error, 1)
		go func() {
			_, err := acquireFileLock(context.Background(), path)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("%s: expected a not-regular-file error, got %v", path, err)
			}
		case <-time.After(lockPatience):
			t.Fatalf("%s: opening the lock path hung", path)
		}
	}
}

func Test_acquireFileLockMetadataErrors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("lock descriptors are counted via /proc/self/fd")
	}
	sentinel := errors.New("injected metadata error")
	failPath := func(string, *unix.Stat_t) error { return sentinel }
	tests := []struct {
		name string
		set  func()
		want string
	}{
		{"fstat", func() {
			fstatFn = func(int, *unix.Stat_t) error { return sentinel }
		}, sentinel.Error()},
		{"lstat", func() { lstatFn = failPath }, sentinel.Error()},
		{"fchmod", func() {
			fchmodFn = func(int, uint32) error { return sentinel }
		}, sentinel.Error()},
		{"stat", func() { statFn = failPath }, sentinel.Error()},
		{"replaced path", func() {
			statFn = func(path string, st *unix.Stat_t) error {
				err := unix.Stat(path, st)
				st.Ino++
				return err
			}
		}, "the lock path was replaced"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fstat, lstat, stat, fchmod := fstatFn, lstatFn, statFn, fchmodFn
			t.Cleanup(func() {
				fstatFn, lstatFn, statFn, fchmodFn = fstat, lstat, stat, fchmod
			})
			// An own empty file with mode 0600 takes every metadata step.
			path := filepath.Join(t.TempDir(), "meta.lock")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			tt.set()
			_, err := acquireFileLock(context.Background(), path)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %q, got %v", tt.want, err)
			}
			if fds := lockFileDescriptors(t, path); len(fds) != 0 {
				t.Fatalf("descriptors left open on the lock file: %v", fds)
			}
		})
	}
}

func TestEnsurePackagesRejectsNames(t *testing.T) {
	missingStatus := filepath.Join(t.TempDir(), "missing-status")
	for _, tt := range []struct {
		pkg  string
		want string
	}{
		{"", "empty package name provided"},
		{"foo:amd64", `bad package name "foo:amd64"`},
		{"foo=1.0", `bad package name "foo=1.0"`},
		{"foo/stable", `bad package name "foo/stable"`},
		{"Foo", `bad package name "Foo"`},
		{"foo bar", `bad package name "foo bar"`},
		{"curl-", `bad package name "curl-"`},
		{"-foo", `bad package name "-foo"`},
		{".foo", `bad package name ".foo"`},
	} {
		var stdout bytes.Buffer
		err := EnsurePackages(context.Background(), []string{"bash", tt.pkg},
			EnsurePackagesOptions{
				DpkgStatusFile: missingStatus,
				Stdout:         &stdout,
				Stderr:         io.Discard,
			})
		if err == nil || err.Error() != tt.want || stdout.Len() != 0 {
			t.Fatalf("%q: error %v, output %q, want %q and no output", tt.pkg, err,
				stdout.String(), tt.want)
		}
	}
	// Plain names pass the check and reach the status file.
	err := EnsurePackages(context.Background(),
		[]string{"g++", "libc6", "0ad", "lib.x-y", "c"}, EnsurePackagesOptions{
			DpkgStatusFile: missingStatus,
			Stdout:         io.Discard,
			Stderr:         io.Discard,
		})
	if err == nil || !strings.Contains(err.Error(), "read dpkg status") {
		t.Fatalf("expected a status read error for plain names, got %v", err)
	}
}

// TestEnsurePackagesRereadsStatus holds the lock while EnsurePackages waits,
// changes the status file, then releases the lock.
func TestEnsurePackagesRereadsStatus(t *testing.T) {
	for _, tt := range []struct {
		name    string
		change  func(path string) error
		want    string
		wantApt string
	}{
		{"packages installed meanwhile", func(path string) error {
			return os.WriteFile(path, []byte(dpkgSample+
				"\nPackage: curl\nStatus: install ok installed\n"), 0o644)
		}, "", ""},
		{"package removed meanwhile", func(path string) error {
			return os.WriteFile(path,
				[]byte("Package: curl\nStatus: install ok installed\n"), 0o644)
		}, "", "apt-get update\napt-get install --no-install-recommends -y -- bash\n"},
		{"status unreadable meanwhile", os.Remove, "read dpkg status", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			statusPath := filepath.Join(dir, "status")
			if err := os.WriteFile(statusPath, []byte(dpkgSample), 0o644); err != nil {
				t.Fatalf("write sample: %v", err)
			}
			lockPath := filepath.Join(dir, "lock")
			sudoLog := filepath.Join(dir, "sudo.log")
			sudo := filepath.Join(dir, "sudo")
			body := "#!/bin/sh\necho \"$*\" >> '" + sudoLog + "'\n"
			if err := os.WriteFile(sudo, []byte(body), 0o755); err != nil {
				t.Fatalf("write fake sudo: %v", err)
			}
			unlock, err := acquireFileLock(context.Background(), lockPath)
			if err != nil {
				t.Fatalf("hold the lock: %v", err)
			}
			defer unlock()
			busy := busyLockSignal(t)
			done := make(chan error, 1)
			go func() {
				done <- EnsurePackages(context.Background(), []string{"bash", "curl"},
					EnsurePackagesOptions{
						DpkgStatusFile: statusPath,
						Stdout:         io.Discard,
						Stderr:         io.Discard,
						LockPath:       lockPath,
						SudoBinary:     sudo,
						AptGetBinary:   "apt-get",
					})
			}()
			waitEvent(t, busy, "EnsurePackages lock attempt")
			if err := tt.change(statusPath); err != nil {
				t.Fatal(err)
			}
			unlock()
			select {
			case err := <-done:
				if tt.want == "" && err != nil ||
					tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
					t.Fatalf("EnsurePackages() error = %v, want %q", err, tt.want)
				}
			case <-time.After(lockPatience):
				t.Fatal("EnsurePackages did not finish after the lock was released")
			}
			log, err := os.ReadFile(sudoLog)
			if tt.wantApt == "" && !errors.Is(err, fs.ErrNotExist) ||
				tt.wantApt != "" && string(log) != tt.wantApt {
				t.Fatalf("apt-get calls %q %v, want %q", log, err, tt.wantApt)
			}
		})
	}
}
