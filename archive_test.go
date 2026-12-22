// Package ci is documented in doc.go.
package ci

// cspell:ignore LZMA lzma axb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestArchiveTarXz(t *testing.T) { testArchive(t, ArchiveTarXz, false) }
func TestArchive7z(t *testing.T)    { testArchive(t, Archive7z, true) }

func testArchive(
	t *testing.T,
	pack func(context.Context, ...ArchiveOption) error,
	seven bool,
) {
	t.Helper()
	ctx := context.Background()
	for _, opts := range [][]ArchiveOption{nil, {WithArchiveSource("source")}} {
		if err := pack(ctx, opts...); !errors.Is(err, ErrMissingOption) {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	source, output := filepath.Join(dir, "-source"), filepath.Join(dir, "archive")
	part := filepath.Join(dir, ".archive.part")
	if err := os.WriteFile(source, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	keep := func(want string) {
		t.Helper()
		if data, err := os.ReadFile(output); err != nil || string(data) != want {
			t.Fatalf("archive = %q, %v; want %q", data, err, want)
		}
		if _, err := os.Lstat(part); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partial archive left: %v", err)
		}
	}
	if err := os.WriteFile(output, []byte("old archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	// tar writes the archive to stdout, into the partial file the call created; 7z
	// creates that file by name. Both print their arguments to stderr.
	script := testScript(t, "[[ ! -s '"+part+"' ]] || exit 9; "+
		"printf '%s\\n' \"$@\" >&2; printf 'warning' >&2; "+
		"if [[ $1 == a ]]; then exec >'"+part+"'; fi; printf 'new archive'")
	opts := []ArchiveOption{WithArchiveSource(source), WithArchiveOutput(output),
		WithArchiveBinary(script), WithArchiveStdout(&out), WithArchiveStderr(&diagnostic)}
	if err := pack(ctx, opts...); err != nil {
		t.Fatal(err)
	}
	keep("new archive")
	want := "-C\n" + dir + "\n--use-compress-program=xz -T0 -9e\n-cf\n-\n--\n-source\n"
	if seven {
		want = "a\n-t7z\n-m0=lzma2\n-mx=9\n-spd\n" + part + "\n--\n-source\n"
	}
	if out.Len() != 0 || diagnostic.String() != want+"warning" {
		t.Fatalf("%q %q", &out, &diagnostic)
	}
	failures := []string{"printf 'broken' >'" + part + "'; exit 3"}
	if seven {
		// From the parent of the script's directory the relative path cannot resolve
		// from Source's directory, whatever the depth of the working directory.
		scriptDir := filepath.Dir(script)
		t.Chdir(filepath.Dir(scriptDir))
		relative := filepath.Join(filepath.Base(scriptDir), filepath.Base(script))
		if err := pack(ctx, append(opts, WithArchiveBinary(relative))...); err != nil {
			t.Fatalf("relative program: %v", err)
		}
		keep("new archive")
		// tar always gets the partial file from the call, so only 7z can skip it.
		failures = append(failures, "exit 0")
	}
	if !seven {
		missingOutput := WithArchiveOutput(filepath.Join(dir, "missing", "archive"))
		if err := pack(ctx, append(opts, missingOutput)...); err == nil ||
			!strings.Contains(err.Error(), "create partial archive") {
			t.Fatalf("missing output directory: %v", err)
		}
		// The archive gets the mode tar gave the file it created by name.
		previous := syscall.Umask(0o002)
		err := pack(ctx, opts...)
		syscall.Umask(previous)
		if info, statErr := os.Stat(output); err != nil || statErr != nil ||
			info.Mode().Perm() != 0o664 {
			t.Fatalf("archive mode: %v %v %v", info, statErr, err)
		}
		// A network file system may report a failed write only when the file closes.
		original := closePartial
		t.Cleanup(func() { closePartial = original })
		closePartial = func(file *os.File) error {
			_ = file.Close()
			return errors.New("delayed write failed")
		}
		truncated := WithArchiveBinary(testScript(t, "printf truncated"))
		err = pack(ctx, append(opts, truncated)...)
		closePartial = original
		if err == nil || !strings.Contains(err.Error(), "close partial archive") {
			t.Fatalf("failed close: %v", err)
		}
		keep("new archive")
	}
	for _, body := range failures {
		if err := pack(ctx,
			append(opts, WithArchiveBinary(testScript(t, body)))...); err == nil {
			t.Fatalf("%s: expected failure", body)
		}
		keep("new archive")
	}
	if err := os.WriteFile(part, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, canceledOpts := range [][]ArchiveOption{opts, nil,
		{WithArchiveSource(filepath.Join(dir, "missing")), WithArchiveOutput(output)}} {
		if err := pack(canceled, canceledOpts...); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled context: %v", err)
		}
	}
	if data, err := os.ReadFile(part); err != nil || string(data) != "stale" {
		t.Fatalf("canceled context touched the partial archive: %q %v", data, err)
	}
	if err := os.Remove(part); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(part, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := pack(ctx, opts...); err == nil ||
		!strings.Contains(err.Error(), "remove stale partial archive") {
		t.Fatalf("stale partial directory: %v", err)
	}
	if err := os.RemoveAll(part); err != nil {
		t.Fatal(err)
	}
	keep("new archive")
	waitFile := func(path, what string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			if _, err := os.Stat(path); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cancelRun := func(started string, runOpts ...ArchiveOption) {
		t.Helper()
		running, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- pack(running, runOpts...) }()
		waitFile(started, "packer did not start")
		stop()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("canceled run succeeded")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("canceled run did not return")
		}
	}
	started := filepath.Join(dir, "started")
	hold := testScript(t, "printf 'partial' >'"+part+"'; : >'"+started+"'; exec sleep 60")
	cancelRun(started, append(opts, WithArchiveBinary(hold))...)
	keep("new archive")
	if !seven {
		// Like tar's xz child, a child that outlives the canceled tar writes where tar
		// told it to; with the default streams the call does not wait for it.
		lateStarted := filepath.Join(dir, "late-started")
		finished := filepath.Join(dir, "late-finished")
		late := testScript(t, "(sleep 0.5; if [[ $5 == - ]]; then printf late; else "+
			"printf late >\"$5\"; fi; : >'"+finished+"') & : >'"+lateStarted+"'; "+
			"exec sleep 60")
		cancelRun(lateStarted, WithArchiveSource(source), WithArchiveOutput(output),
			WithArchiveBinary(late))
		waitFile(finished, "late child did not finish")
		keep("new archive")
	}
	if err := pack(ctx, append(opts, WithArchiveOutput(source))...); err == nil {
		t.Fatal("same path")
	}
	replace := testScript(t, "printf 'broken' >'"+part+"'; rm '"+output+"'; "+
		"mkdir -p '"+output+"/child'")
	if err := pack(ctx, append(opts, WithArchiveBinary(replace))...); err == nil ||
		!strings.Contains(err.Error(), "replace archive") {
		t.Fatalf("replace error: %v", err)
	}
	if _, err := os.Lstat(part); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial archive left after failed replacement: %v", err)
	}
	if err := pack(ctx, opts...); err == nil ||
		!strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("output directory: %v", err)
	}
	if err := os.RemoveAll(output); err != nil {
		t.Fatal(err)
	}
	withDeletedCWD(t, func() {
		if err := pack(
			ctx,
			WithArchiveSource("relative"),
			WithArchiveOutput(output),
		); err == nil ||
			!strings.Contains(err.Error(), "resolve source") {
			t.Fatalf("%v", err)
		}
		if err := pack(
			ctx,
			WithArchiveSource(source),
			WithArchiveOutput("relative"),
		); err == nil ||
			!strings.Contains(err.Error(), "resolve output") {
			t.Fatalf("%v", err)
		}
		if !seven {
			return
		}
		if err := pack(ctx, WithArchiveSource(source), WithArchiveOutput(output),
			WithArchiveBinary(filepath.Join("bin", "7z"))); err == nil ||
			!strings.Contains(err.Error(), "resolve program") {
			t.Fatalf("%v", err)
		}
	})
}
func TestArchiveTarXzReal(t *testing.T) {
	dir := t.TempDir()
	file, output := filepath.Join(dir, "-binary"), filepath.Join(dir, "binary.txz")
	if err := os.WriteFile(file, []byte("small archive payload"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveTarXz(
		context.Background(),
		WithArchiveSource(file),
		WithArchiveOutput(output),
		WithArchiveStdout(io.Discard),
	); err != nil {
		t.Fatal(err)
	}
	list, err := CommandOutput(context.Background(), WithCommand("tar", "-tf", output))
	if err != nil || list != "-binary\n" {
		t.Fatalf("%q %v", list, err)
	}
}
func TestArchive7zReal(t *testing.T) {
	dir := t.TempDir()
	file, output := filepath.Join(dir, "-binary"), filepath.Join(dir, "binary.7z")
	const payload = "small archive payload"
	if err := os.WriteFile(file, []byte(payload), 0o755); err != nil {
		t.Fatal(err)
	}
	type args struct {
		ctx  context.Context
		opts []ArchiveOption
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "leading dash source",
			args: args{ctx: context.Background(), opts: []ArchiveOption{
				WithArchiveSource(file), WithArchiveOutput(output),
				WithArchiveStdout(io.Discard),
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Archive7z(tt.args.ctx, tt.args.opts...); (err != nil) != tt.wantErr {
				t.Fatalf("Archive7z() error = %v, wantErr %v", err, tt.wantErr)
			}
			got, err := CommandOutput(tt.args.ctx,
				WithCommand("7z", "x", "-so", output, "--", "-binary"))
			if err != nil || got != payload {
				t.Fatalf("archive payload = %q, error = %v", got, err)
			}
		})
	}
	wildcard, neighbor := filepath.Join(dir, "a?b"), filepath.Join(dir, "axb")
	for _, path := range []string{wildcard, neighbor} {
		if err := os.WriteFile(path, []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plain := filepath.Join(dir, "plain")
	if err := Archive7z(context.Background(), WithArchiveSource(wildcard),
		WithArchiveOutput(plain), WithArchiveStdout(io.Discard)); err != nil {
		t.Fatal(err)
	}
	list, err := CommandOutput(context.Background(),
		WithCommand("7z", "l", "-slt", plain), WithCommandStderr(io.Discard))
	if err != nil || !strings.Contains(list, "\nPath = a?b\n") ||
		strings.Contains(list, "\nPath = axb\n") {
		t.Fatalf("wildcard source listing = %q, error = %v", list, err)
	}
}

func Test_newArchiveConfig(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(source, "pkg.txz")
	rootOutput := filepath.Join(dir, "root.txz")
	for _, path := range []string{inside, rootOutput} {
		if err := os.WriteFile(path, []byte("old archive"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sibling := filepath.Join(dir, "pkg.txz")
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(realDir, "file")
	if err := os.WriteFile(realFile, []byte("old archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(realDir, alias); err != nil {
		t.Fatal(err)
	}
	aliasSource := filepath.Join(dir, "alias-pkg")
	if err := os.Symlink(source, aliasSource); err != nil {
		t.Fatal(err)
	}
	outLink := filepath.Join(dir, "out-link")
	if err := os.Symlink(source, outLink); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, "out-dir")
	if err := os.Mkdir(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	listSource := filepath.Join(dir, "@list")
	partSource := filepath.Join(dir, ".part-src.txz.part")
	for _, path := range []string{listSource, partSource} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hardSource := filepath.Join(dir, "hard-src")
	if err := os.WriteFile(hardSource, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	hardOutput := filepath.Join(dir, "hard.txz")
	hardPartOutput := filepath.Join(dir, "hard-part.txz")
	for _, path := range []string{hardOutput, filepath.Join(dir, ".hard-part.txz.part")} {
		if err := os.Link(hardSource, path); err != nil {
			t.Fatal(err)
		}
	}
	partTarget := filepath.Join(dir, ".part-link.txz.part")
	if err := os.WriteFile(partTarget, []byte("old archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	partLink := filepath.Join(dir, "part-link.txz")
	brokenSource := filepath.Join(dir, "broken")
	for _, link := range [][2]string{
		{partTarget, partLink}, {filepath.Join(dir, "nowhere"), brokenSource},
	} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(dir, "missing", "src")
	missingOutput := filepath.Join(dir, "missing", "out.txz")
	sevenOutput := filepath.Join(source, "pkg.7z")
	root := string(os.PathSeparator)
	type args struct {
		binary string
		opts   []ArchiveOption
	}
	type config struct{ source, output, binary string }
	tests := []struct {
		name    string
		args    args
		want    config
		wantErr bool
		errText string
	}{
		{
			name: "tar rejects nested output before removing it",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(source), WithArchiveOutput(inside),
				WithArchiveBinary("custom-tar"),
			}},
			wantErr: true,
		},
		{
			name: "7z rejects nested output",
			args: args{binary: "7z", opts: []ArchiveOption{
				WithArchiveSource(source), WithArchiveOutput(sevenOutput),
			}},
			wantErr: true,
		},
		{
			name: "tar rejects root source",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(root), WithArchiveOutput(rootOutput),
			}},
			wantErr: true,
			errText: "has no base name",
		},
		{
			name: "7z rejects root source",
			args: args{binary: "7z", opts: []ArchiveOption{
				WithArchiveSource(root), WithArchiveOutput(rootOutput),
			}},
			wantErr: true,
			errText: "has no base name",
		},
		{
			name: "7z rejects list file source",
			args: args{binary: "7z", opts: []ArchiveOption{
				WithArchiveSource(listSource), WithArchiveOutput(rootOutput),
			}},
			wantErr: true,
			errText: "as a list file",
		},
		{
			name: "rejects root output",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(source), WithArchiveOutput(root),
			}},
			wantErr: true,
			errText: "has no file name",
		},
		{
			name: "rejects missing source",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(missing), WithArchiveOutput(rootOutput),
			}},
			wantErr: true,
			errText: "inspect source",
		},
		{
			name: "rejects empty output directory",
			args: args{binary: "7z", opts: []ArchiveOption{
				WithArchiveSource(realFile), WithArchiveOutput(outDir),
			}},
			wantErr: true,
			errText: "is a directory",
		},
		{
			name: "rejects source equal to output through symlink",
			args: args{binary: "7z", opts: []ArchiveOption{
				WithArchiveSource(filepath.Join(alias, "file")),
				WithArchiveOutput(realFile),
			}},
			wantErr: true,
		},
		{
			name: "rejects output equal to symlinked source",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(aliasSource), WithArchiveOutput(aliasSource),
			}},
			wantErr: true,
		},
		{
			name: "tar rejects output inside source through symlink",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(aliasSource), WithArchiveOutput(inside),
			}},
			wantErr: true,
		},
		{
			name: "rejects output symlink to source",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(source), WithArchiveOutput(outLink),
			}},
			wantErr: true,
		},
		{
			name: "rejects partial file equal to source",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(partSource),
				WithArchiveOutput(filepath.Join(dir, "part-src.txz")),
			}},
			wantErr: true,
		},
		{
			name: "rejects output hard link to source",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(hardSource), WithArchiveOutput(hardOutput),
			}},
			wantErr: true,
		},
		{
			name: "rejects partial file hard link to source",
			args: args{binary: "7z", opts: []ArchiveOption{
				WithArchiveSource(hardSource), WithArchiveOutput(hardPartOutput),
			}},
			wantErr: true,
		},
		{
			name: "rejects output link to partial file",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(source), WithArchiveOutput(partLink),
			}},
			wantErr: true,
			errText: "links to the partial file",
		},
		{
			name: "7z rejects output under missing directory in symlinked source",
			args: args{binary: "7z", opts: []ArchiveOption{
				WithArchiveSource(source),
				WithArchiveOutput(filepath.Join(aliasSource, "new", "pkg.7z")),
			}},
			wantErr: true,
		},
		{
			name: "accepts broken symlink source",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(brokenSource), WithArchiveOutput(sibling),
			}},
			want: config{source: brokenSource, output: sibling, binary: "tar"},
		},
		{
			name: "tar accepts list file source",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(listSource), WithArchiveOutput(sibling),
			}},
			want: config{source: listSource, output: sibling, binary: "tar"},
		},
		{
			name: "accepts missing output directory",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(source), WithArchiveOutput(missingOutput),
			}},
			want: config{source: source, output: missingOutput, binary: "tar"},
		},
		{
			name: "tar accepts sibling sharing source prefix",
			args: args{binary: "tar", opts: []ArchiveOption{
				WithArchiveSource(source), WithArchiveOutput(sibling),
			}},
			want: config{source: source, output: sibling, binary: "tar"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newArchiveConfig(tt.args.binary, tt.args.opts)
			if (err != nil) != tt.wantErr {
				t.Fatalf("newArchiveConfig() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				errText := tt.errText
				if errText == "" {
					errText = "is the source or lies inside it"
				}
				if !strings.Contains(err.Error(), errText) {
					t.Fatalf("unexpected rejection: %v", err)
				}
				for _, path := range []string{inside, rootOutput, realFile, partTarget} {
					data, readErr := os.ReadFile(path)
					if readErr != nil || string(data) != "old archive" {
						t.Fatalf("existing archive modified: %q %v", data, readErr)
					}
				}
				for _, path := range []string{aliasSource, outLink, outDir, partLink} {
					if _, statErr := os.Lstat(path); statErr != nil {
						t.Fatalf("existing path removed: %v", statErr)
					}
				}
				return
			}
			if c := (config{got.source, got.output, got.binary}); c != tt.want ||
				got.stdout != os.Stdout || got.stderr != os.Stderr {
				t.Errorf("newArchiveConfig() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
