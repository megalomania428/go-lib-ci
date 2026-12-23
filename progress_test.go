// cspell:ignore EWMA vbauerster
package ci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
)

func ptrBool(b bool) *bool { return &b }

// checkPipeDeadline fails t unless a pipe passed to use still honors a write
// deadline afterwards. Nobody reads the pipe, so a write past its buffer ends
// at the deadline, unless Fd has switched the pipe to blocking mode.
func checkPipeDeadline(t *testing.T, use func(w *os.File)) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	use(w)
	if err := w.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.Write(make([]byte, 1<<20))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("Write to a full pipe = %v, want %v",
				err, os.ErrDeadlineExceeded)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Write to a full pipe ignored the deadline")
	}
}

func Test_useCIRenderer(t *testing.T) {
	trueVal, falseVal := true, false
	t.Run("CIMode forced true", func(t *testing.T) {
		if !useCIRenderer(os.Stdout, &trueVal) {
			t.Error("expected true when ciMode=true")
		}
	})
	t.Run("CIMode forced false", func(t *testing.T) {
		if useCIRenderer(os.Stdout, &falseVal) {
			t.Error("expected false when ciMode=false")
		}
	})
	t.Run("non-file stderr is CI", func(t *testing.T) {
		if !useCIRenderer(&bytes.Buffer{}, nil) {
			t.Error("expected true for non-*os.File stderr")
		}
	})
	t.Run("os.File non-tty is CI", func(t *testing.T) {
		// /dev/null is a file but not a terminal.
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Skip("cannot open /dev/null:", err)
		}
		defer f.Close()
		if !useCIRenderer(f, nil) {
			t.Error("expected true for non-tty os.File")
		}
	})
	t.Run("a pipe keeps its write deadline", func(t *testing.T) {
		checkPipeDeadline(t, func(w *os.File) {
			if !useCIRenderer(w, nil) {
				t.Error("expected true for a pipe")
			}
		})
	})
	t.Run("nil os.File is CI", func(t *testing.T) {
		if !useCIRenderer((*os.File)(nil), nil) {
			t.Error("expected true for nil *os.File")
		}
	})
}

func Test_noopWriteCloser_Close(t *testing.T) {
	buf := &bytes.Buffer{}
	n := noopWriteCloser{Writer: buf}
	if _, err := n.Write([]byte("payload")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if buf.String() != "payload" {
		t.Errorf("buf = %q, want %q", buf.String(), "payload")
	}
	if err := n.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
}

func Test_noopProgressBar_WrapReader(t *testing.T) {
	n := noopProgressBar{}
	src := strings.NewReader("hello")
	rc := n.WrapReader(src)
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "hello" {
		t.Errorf("data = %q, want %q", got, "hello")
	}
	if err := rc.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
}

func Test_noopProgressBar_WrapReader_PassesThroughReadCloser(t *testing.T) {
	n := noopProgressBar{}
	src := io.NopCloser(strings.NewReader("hello"))
	rc := n.WrapReader(src)
	if rc != src {
		t.Errorf("WrapReader() did not return the original io.ReadCloser")
	}
}

func Test_noopProgressBar_WrapWriter(t *testing.T) {
	n := noopProgressBar{}
	buf := &bytes.Buffer{}
	wc := n.WrapWriter(buf)
	if _, err := wc.Write([]byte("hello")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if buf.String() != "hello" {
		t.Errorf("buf = %q, want %q", buf.String(), "hello")
	}
	if err := wc.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
}

func Test_noopProgressBar_AddBytes(_ *testing.T) {
	// AddBytes on the no-op implementation must not panic.
	noopProgressBar{}.AddBytes(1024)
}

func Test_noopProgressBar_SetTotal(_ *testing.T) {
	// SetTotal on the no-op implementation must not panic.
	noopProgressBar{}.SetTotal(2048)
}

func Test_noopProgressBar_Finish(_ *testing.T) {
	// Finish on the no-op implementation must not panic, with or without an
	// error.
	noopProgressBar{}.Finish(nil)
	noopProgressBar{}.Finish(errors.New("boom"))
}

func Test_ciCountingReadCloser_Close(t *testing.T) {
	t.Run("nil closer is a no-op", func(t *testing.T) {
		c := ciCountingReadCloser{Reader: strings.NewReader("x")}
		if err := c.Close(); err != nil {
			t.Errorf("Close() error = %v, want nil", err)
		}
	})
	t.Run("closer is invoked", func(t *testing.T) {
		called := false
		c := ciCountingReadCloser{
			Reader: strings.NewReader("x"),
			closer: func() error {
				called = true
				return nil
			},
		}
		if err := c.Close(); err != nil {
			t.Errorf("Close() error = %v, want nil", err)
		}
		if !called {
			t.Error("expected closer to be invoked")
		}
	})
	t.Run("closer error propagates", func(t *testing.T) {
		wantErr := errors.New("close failed")
		c := ciCountingReadCloser{
			Reader: strings.NewReader("x"),
			closer: func() error { return wantErr },
		}
		if err := c.Close(); !errors.Is(err, wantErr) {
			t.Errorf("Close() error = %v, want %v", err, wantErr)
		}
	})
}

func Test_ciCountingWriteCloser_Write(t *testing.T) {
	buf := &bytes.Buffer{}
	r := newCIRenderer(io.Discard, 100, false)
	c := &ciCountingWriteCloser{w: buf, bar: r}
	n, err := c.Write([]byte("hello"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if n != 5 {
		t.Errorf("n = %d, want 5", n)
	}
	if buf.String() != "hello" {
		t.Errorf("buf = %q, want %q", buf.String(), "hello")
	}
	if got := r.counter.Load(); got != 5 {
		t.Errorf("counter = %d, want 5", got)
	}
}

func Test_ciCountingWriteCloser_Close(t *testing.T) {
	r := newCIRenderer(io.Discard, 100, false)
	c := &ciCountingWriteCloser{w: io.Discard, bar: r}
	if err := c.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
}

func Test_ciProgressBar_WrapReader(t *testing.T) {
	t.Run("non-closer source", func(t *testing.T) {
		r := newCIRenderer(io.Discard, 100, false)
		p := &ciProgressBar{r: r}
		src := strings.NewReader("hello")
		rc := p.WrapReader(src)
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(got) != "hello" {
			t.Errorf("data = %q, want %q", got, "hello")
		}
		if gotCounter := r.counter.Load(); gotCounter != 5 {
			t.Errorf("counter = %d, want 5", gotCounter)
		}
		if err := rc.Close(); err != nil {
			t.Errorf("Close() error = %v, want nil", err)
		}
	})
	t.Run("closer source is closed", func(t *testing.T) {
		r := newCIRenderer(io.Discard, 100, false)
		p := &ciProgressBar{r: r}
		src := io.NopCloser(strings.NewReader("hello"))
		rc := p.WrapReader(src)
		if _, err := io.ReadAll(rc); err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Errorf("Close() error = %v, want nil", err)
		}
	})
}

func Test_ciProgressBar_WrapWriter(t *testing.T) {
	r := newCIRenderer(io.Discard, 100, false)
	p := &ciProgressBar{r: r}
	buf := &bytes.Buffer{}
	wc := p.WrapWriter(buf)
	if _, err := wc.Write([]byte("hello")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if buf.String() != "hello" {
		t.Errorf("buf = %q, want %q", buf.String(), "hello")
	}
	if gotCounter := r.counter.Load(); gotCounter != 5 {
		t.Errorf("counter = %d, want 5", gotCounter)
	}
	if err := wc.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
}

func Test_ciProgressBar_AddBytes(t *testing.T) {
	r := newCIRenderer(io.Discard, 100, false)
	p := &ciProgressBar{r: r}
	p.AddBytes(42)
	if got := r.counter.Load(); got != 42 {
		t.Errorf("counter = %d, want 42", got)
	}
}

func Test_ciProgressBar_SetTotal(t *testing.T) {
	r := newCIRenderer(io.Discard, 100, false)
	p := &ciProgressBar{r: r}
	p.SetTotal(555)
	if got := r.total.Load(); got != 555 {
		t.Errorf("total = %d, want 555", got)
	}
}

func Test_ciProgressBar_Finish(t *testing.T) {
	out := &bytes.Buffer{}
	r := newCIRenderer(out, 10, false)
	r.Start(context.Background())
	r.AddBytes(5)
	r.frame()
	r.AddBytes(5)
	p := &ciProgressBar{r: r}
	p.Finish(nil)
	if out.String() == "" {
		t.Error("expected Finish to flush a final line")
	}
}

func Test_mpbCountingWriteCloser_Write(t *testing.T) {
	// Total is left unknown (0), so the bar is indeterminate and Finish
	// routes it through SetTotal(-1, true) to set the final total to
	// whatever was actually written, avoiding a deadlock in
	// mpb.Progress.Wait() when current never reaches a preset total.
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
	})
	m, ok := p.(*mpbProgressBar)
	if !ok {
		t.Fatal("expected *mpbProgressBar")
	}
	buf := &bytes.Buffer{}
	c := &mpbCountingWriteCloser{w: buf, bar: m}
	n, err := c.Write([]byte("hello"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if n != 5 {
		t.Errorf("n = %d, want 5", n)
	}
	if buf.String() != "hello" {
		t.Errorf("buf = %q, want %q", buf.String(), "hello")
	}
	p.Finish(nil)
}

func Test_mpbCountingWriteCloser_Close(t *testing.T) {
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
	})
	m, ok := p.(*mpbProgressBar)
	if !ok {
		t.Fatal("expected *mpbProgressBar")
	}
	c := &mpbCountingWriteCloser{w: io.Discard, bar: m}
	if err := c.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
	p.Finish(nil)
}

func Test_mpbProgressBar_WrapReader(t *testing.T) {
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
		Total:  5,
	})
	src := strings.NewReader("hello")
	rc := p.WrapReader(src)
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "hello" {
		t.Errorf("data = %q, want %q", got, "hello")
	}
	if err := rc.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
	p.Finish(nil)
}

func Test_mpbProgressBar_WrapWriter(t *testing.T) {
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
		Total:  5,
	})
	buf := &bytes.Buffer{}
	wc := p.WrapWriter(buf)
	if _, err := wc.Write([]byte("hello")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if buf.String() != "hello" {
		t.Errorf("buf = %q, want %q", buf.String(), "hello")
	}
	if err := wc.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
	p.Finish(nil)
}

func Test_mpbProgressBar_AddBytes(_ *testing.T) {
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
		Total:  100,
	})
	// AddBytes must not panic on the mpb-backed implementation. It reaches
	// the preset total; the bar completes only in Finish.
	p.AddBytes(100)
	p.Finish(nil)
}

// Test_mpbProgressBar_AddBytes_NonPositive covers the early-return branch:
// a zero or negative increment must not touch the underlying mpb.Bar.
func Test_mpbProgressBar_AddBytes_NonPositive(_ *testing.T) {
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
		Total:  100,
	})
	p.AddBytes(0)
	p.AddBytes(-1)
	p.Finish(errors.New("unused"))
}

// Test_mpbProgressBar_AddBytes_LargeIncrement covers an increment larger
// than math.MaxInt32, which reaches mpb as a single int64 EWMA increment.
func Test_mpbProgressBar_AddBytes_LargeIncrement(_ *testing.T) {
	const total = int64(math.MaxInt32) + 10
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
		Total:  total,
	})
	p.AddBytes(total)
	p.Finish(nil)
}

func Test_mpbProgressBar_SetTotal(_ *testing.T) {
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
		Total:  0,
	})
	// SetTotal must not panic on the mpb-backed implementation.
	p.SetTotal(200)
	p.Finish(nil)
}

// Test_mpbProgressBar_SetTotal_NonPositive covers the guard branch: a zero
// or negative total must not reach the underlying mpb.Bar, since mpb treats
// a negative total as "freeze at current counter" rather than "unknown",
// which would falsely mark an in-progress bar as complete.
func Test_mpbProgressBar_SetTotal_NonPositive(_ *testing.T) {
	p := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: io.Discard,
		CIMode: ptrBool(false),
		Total:  -1,
	})
	p.SetTotal(0)
	p.SetTotal(-1)
	p.Finish(errors.New("unused"))
}

func Test_mpbProgressBar_Finish(t *testing.T) {
	t.Run("success does not panic", func(_ *testing.T) {
		p := NewProgressBar(context.Background(), ProgressOptions{
			Stderr: io.Discard,
			CIMode: ptrBool(false),
			Total:  10,
		})
		p.AddBytes(10)
		p.Finish(nil)
	})
	t.Run("error aborts without panic", func(_ *testing.T) {
		p := NewProgressBar(context.Background(), ProgressOptions{
			Stderr: io.Discard,
			CIMode: ptrBool(false),
			Total:  10,
		})
		p.Finish(errors.New("boom"))
	})
	// Finish must abort a bar of known size instead of hanging in p.Wait()
	// forever when fewer bytes were written than Total.
	t.Run("success with unreached total does not deadlock", func(t *testing.T) {
		p := NewProgressBar(context.Background(), ProgressOptions{
			Stderr: io.Discard,
			CIMode: ptrBool(false),
			Total:  10000,
		})
		p.AddBytes(5000)
		done := make(chan struct{})
		go func() {
			p.Finish(nil)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Finish did not return: p.Wait() deadlocked")
		}
	})
}

// TestNewProgressBar_NilContext verifies that a nil context is replaced with
// Background so the CI renderer loop does not panic on ctx.Done().
func TestNewProgressBar_NilContext(_ *testing.T) {
	var ctx context.Context
	bar := NewProgressBar(ctx, ProgressOptions{
		Total:  1,
		Stderr: io.Discard,
		CIMode: ptrBool(true),
	})
	bar.AddBytes(1)
	bar.Finish(nil)
}

// TestNewProgressBar_NoOp verifies that NoProgressBar produces a bar that
// forwards bytes unchanged and never writes to Stderr.
func TestNewProgressBar_NoOp(t *testing.T) {
	stderr := &bytes.Buffer{}
	bar := NewProgressBar(context.Background(), ProgressOptions{
		NoProgressBar: true,
		Stderr:        stderr,
	})
	rc := bar.WrapReader(strings.NewReader("upload payload"))
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "upload payload" {
		t.Errorf("data = %q, want %q", got, "upload payload")
	}
	if err := rc.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
	bar.AddBytes(10)
	bar.SetTotal(100)
	bar.Finish(nil)
	if stderr.Len() != 0 {
		t.Errorf("Stderr = %q, want empty", stderr.String())
	}
}

// TestNewProgressBar_CIRenderer_ForwardMatchesReverseInBytes checks that the
// same input in forward and reverse CI mode produces the same number of
// printed lines, and that the fill direction differs as documented.
func TestNewProgressBar_CIRenderer_ForwardMatchesReverseInBytes(t *testing.T) {
	const total = int64(4096)

	run := func(reverse bool) string {
		stderr := &bytes.Buffer{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		bar := NewProgressBar(ctx, ProgressOptions{
			CIMode:  ptrBool(true),
			Total:   total,
			Stderr:  stderr,
			Reverse: reverse,
		})
		// Add bytes below the total in two steps, calling frame()
		// deterministically between them, so a mid-transfer frame is
		// captured (cur < total) before Finish reports the final 100% line.
		cp := bar.(*ciProgressBar)
		bar.AddBytes(total / 4)
		cp.r.frame()
		bar.AddBytes(total / 4)
		cp.r.frame()
		bar.Finish(nil)
		return stderr.String()
	}

	forward := run(false)
	reverse := run(true)

	forwardLines := strings.Count(forward, "\n")
	reverseLines := strings.Count(reverse, "\n")
	if forwardLines != reverseLines {
		t.Errorf(
			"line count mismatch: forward=%d reverse=%d", forwardLines, reverseLines,
		)
	}
	if !strings.Contains(forward, "[===") || !strings.Contains(forward, ">-") {
		t.Errorf("forward output missing expected substrings: %q", forward)
	}
	if !strings.Contains(reverse, "-<") || !strings.Contains(reverse, "===]") {
		t.Errorf("reverse output missing expected substrings: %q", reverse)
	}
}

// TestNewProgressBar_WrapWriter_CountsBytes writes 10000 bytes through
// WrapWriter and checks that the final CI line reports 100%.
func TestNewProgressBar_WrapWriter_CountsBytes(t *testing.T) {
	stderr := &bytes.Buffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bar := NewProgressBar(ctx, ProgressOptions{
		CIMode: ptrBool(true),
		Total:  10000,
		Stderr: stderr,
	})
	cp := bar.(*ciProgressBar)
	wc := bar.WrapWriter(io.Discard)
	payload := bytes.Repeat([]byte("y"), 10000)
	if _, err := wc.Write(payload[:5000]); err != nil {
		t.Fatalf("Write: %v", err)
	}
	cp.r.frame()
	if _, err := wc.Write(payload[5000:]); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := wc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	cp.r.frame()
	bar.Finish(nil)
	lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
	if len(lines) == 0 || lines[len(lines)-1] == "" {
		t.Fatal("expected at least one printed line")
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "100%") {
		t.Errorf("last line = %q, want it to contain 100%%", last)
	}
}

// TestNewProgressBar_MpbMode_ReverseCopiesPayload checks that the mpb
// renderer with Reverse: true does not panic and copies every byte through.
func TestNewProgressBar_MpbMode_ReverseCopiesPayload(t *testing.T) {
	stderr := &bytes.Buffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bar := NewProgressBar(ctx, ProgressOptions{
		Name:    "upload.bin",
		CIMode:  ptrBool(false),
		Total:   1000,
		Stderr:  stderr,
		Reverse: true,
	})
	payload := strings.Repeat("z", 1000)
	dst := &bytes.Buffer{}
	rc := bar.WrapReader(strings.NewReader(payload))
	if _, err := io.Copy(dst, rc); err != nil {
		t.Fatalf("io.Copy: %v", err)
	}
	_ = rc.Close()
	bar.Finish(nil)
	if dst.String() != payload {
		t.Errorf("copied payload mismatch: got %d bytes, want %d",
			dst.Len(), len(payload))
	}
}

// TestNewProgressBar_DefaultStderr checks that an omitted Stderr falls back
// to os.Stderr without panicking.
func TestNewProgressBar_DefaultStderr(_ *testing.T) {
	bar := NewProgressBar(context.Background(), ProgressOptions{
		CIMode: ptrBool(true),
	})
	bar.Finish(nil)
}

// TestNewProgressBar_SetTotalAfterStart exercises the exact path downloadOnce
// takes: the bar starts indeterminate (Total: -1) so the wave animation
// covers connect/TLS, then SetTotal is called once the response arrives.
func TestNewProgressBar_SetTotalAfterStart(t *testing.T) {
	var buf bytes.Buffer
	bar := NewProgressBar(context.Background(), ProgressOptions{
		Total:  -1,
		Stderr: &buf,
		CIMode: ptrBool(true),
	})
	bar.SetTotal(10)
	src := bytes.NewReader(bytes.Repeat([]byte("x"), 10))
	wrapped := bar.WrapReader(src)
	if _, err := io.Copy(io.Discard, wrapped); err != nil {
		t.Fatalf("io.Copy: %v", err)
	}
	_ = wrapped.Close()
	bar.Finish(nil)
	if strings.Contains(buf.String(), "100%") {
		t.Fatalf("did not expect 100%% for a tiny transfer, got %q", buf.String())
	}
}

// TestCIRenderer_SmallTransferSuppressesFinal100 checks that when the transfer
// is small enough that no mid-progress frame is ever printed, Stop does not
// emit a lone 100% line. This covers the "previous output was empty" branch
// of printPVIfChanged/Stop.
func TestCIRenderer_SmallTransferSuppressesFinal100(t *testing.T) {
	var buf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bar := NewProgressBar(ctx, ProgressOptions{
		CIMode:      ptrBool(true),
		Total:       10,
		Stderr:      &buf,
		RefreshRate: time.Hour,
	})
	bar.AddBytes(10)
	bar.Finish(nil)
	if strings.Contains(buf.String(), "100%") {
		t.Fatalf("did not expect 100%% for tiny transfer, got %q", buf.String())
	}
}

// TestCIRenderer_FinalNotDuplicatedAfter100 checks that when the tick loop
// already printed a 100% line, Stop does not print a second one. This covers
// the "lastPct >= 100" branch of Stop.
func TestCIRenderer_FinalNotDuplicatedAfter100(t *testing.T) {
	var buf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bar := NewProgressBar(ctx, ProgressOptions{
		CIMode: ptrBool(true),
		Total:  4096,
		Stderr: &buf,
	})
	cp := bar.(*ciProgressBar)
	bar.AddBytes(1024)
	cp.r.frame()
	bar.AddBytes(3072)
	cp.r.frame()
	bar.Finish(nil)
	if strings.Count(buf.String(), "100%") != 1 {
		t.Fatalf("expected exactly one 100%% line, got %q", buf.String())
	}
}

func Test_ciRenderer_doubleStart(_ *testing.T) {
	r := newCIRenderer(io.Discard, 100, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Start(ctx)
	r.Start(ctx) // second call is a no-op
	cancel()
	r.Stop()
}

func Test_ciRenderer_SetTotal(t *testing.T) {
	r := newCIRenderer(io.Discard, -1, false)
	r.SetTotal(1024)
	if got := r.total.Load(); got != 1024 {
		t.Errorf("SetTotal: got %d, want 1024", got)
	}
}

func Test_ciRenderer_AddBytes(t *testing.T) {
	r := newCIRenderer(io.Discard, 0, false)
	r.AddBytes(100)
	r.AddBytes(0) // zero must not change counter
	if got := r.counter.Load(); got != 100 {
		t.Errorf("AddBytes: got %d, want 100", got)
	}
}

func Test_ciRenderer_loopTickerFires(t *testing.T) {
	// syncWriter counts writes atomically so we can check from the test
	// goroutine without a data race on bytes.Buffer.
	var written atomic.Int64
	w := writerFunc(func(p []byte) (int, error) {
		written.Add(int64(len(p)))
		return len(p), nil
	})
	r := newCIRenderer(w, 0, false)
	r.mu.Lock()
	r.startedAt = time.Now()
	r.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	// Wait until at least one ticker frame has been printed.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if written.Load() > 0 {
			break
		}
		time.Sleep(ciRefreshPeriod)
	}
	cancel()
	r.Stop()
	if written.Load() == 0 {
		t.Error("loop must call frame() on ticker tick")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func Test_printPVIfChanged_suppressedWhenUnchanged(t *testing.T) {
	buf := &bytes.Buffer{}
	r := newCIRenderer(buf, 1000, false)
	r.mu.Lock()
	r.startedAt = time.Now()
	now := time.Now()
	r.printPVIfChanged(500, 1000, now)
	first := buf.Len()
	// Same bar position, same pct, within 1s window → must be suppressed.
	r.printPVIfChanged(500, 1000, now.Add(100*time.Millisecond))
	r.mu.Unlock()
	if buf.Len() != first {
		t.Error("expected suppression when nothing changed within 1s")
	}
}

func Test_renderWaveLine_barBoundaries(t *testing.T) {
	r := newCIRenderer(io.Discard, 0, false)
	r.mu.Lock()
	defer r.mu.Unlock()
	// Drive barPos to the right boundary and back.
	for i := 0; i < ciBarWidth*2; i++ {
		r.renderWaveLine(ciBarWidth, true)
		// barPos is clamped to [0, ciBarWidth-ciBarMarkerLen-1].
		if r.barPos < 0 || r.barPos > ciBarWidth-ciBarMarkerLen-1 {
			t.Fatalf("barPos out of range: %d at iteration %d", r.barPos, i)
		}
	}
}

func Test_humanBytes(t *testing.T) {
	tests := []struct {
		n     int64
		short bool
		want  string
	}{
		{-1, true, "0B"},
		{0, true, "0B"},
		{1023, true, "1023B"},
		{1024, true, "1.0K"},
		{1536, true, "1.5K"},
		{100 * 1024, true, "100K"},
		{1024 * 1024, true, "1.0M"},
		{1024 * 1024 * 1024, true, "1.0G"},
		{1024 * 1024 * 1024 * 1024, true, "1.0T"},
		{512 * 1024 * 1024 * 1024 * 1024, true, "512T"},
		// P-range: force into petabyte to hit last suffix.
		{1024 * 1024 * 1024 * 1024 * 1024, true, "1.0P"},
		{-1, false, "0 B"},
		{0, false, "0 B"},
		{1023, false, "1023 B"},
		{1024, false, "1.0 KiB"},
		{1024 * 1024, false, "1.0 MiB"},
		{1024 * 1024 * 1024, false, "1.0 GiB"},
		// The unit and the digits follow the rounded value.
		{1048575, true, "1.0M"},
		{102349, true, "100K"},
		{104857599, true, "100M"},
		{1048575, false, "1.0 MiB"},
		{math.MaxInt64, true, "8.0E"},
	}
	for _, tt := range tests {
		got := humanBytes(tt.n, tt.short)
		if got != tt.want {
			t.Errorf("humanBytes(%d, short=%v) = %q, want %q", tt.n, tt.short, got, tt.want)
		}
	}
}

func Test_formatDuration(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "0:00:00"},
		{0, "0:00:00"},
		{time.Second, "0:00:01"},
		{66 * time.Second, "0:01:06"},
		{358 * time.Second, "0:05:58"},
		{3661 * time.Second, "1:01:01"},
		{2*time.Second - time.Nanosecond, "0:00:01"},
	}
	for _, tt := range tests {
		got := formatDuration(tt.d)
		if got != tt.want {
			t.Errorf("formatDuration(%v) = %q, want %q", tt.d, got, tt.want)
		}
	}
}

func Test_formatSeconds(t *testing.T) {
	tests := []struct {
		secs int64
		want string
	}{
		{0, "0:00:00"},
		{3661, "1:01:01"},
		{1_000_000_000, "277777:46:40"},
		{math.MaxInt64, "2562047788015215:30:07"},
	}
	for _, tt := range tests {
		if got := formatSeconds(tt.secs); got != tt.want {
			t.Errorf("formatSeconds(%d) = %q, want %q", tt.secs, got, tt.want)
		}
	}
}

func Test_ciCountingReader_Read(t *testing.T) {
	r := newCIRenderer(io.Discard, 0, false)
	t.Run("forwards bytes and counts", func(t *testing.T) {
		cr := &countingReader{r: strings.NewReader("hello"), onRead: r.AddBytes}
		buf := make([]byte, 5)
		n, err := cr.Read(buf)
		if err != nil && err != io.EOF {
			t.Fatalf("unexpected error: %v", err)
		}
		if n != 5 {
			t.Errorf("read %d bytes, want 5", n)
		}
		if r.counter.Load() != 5 {
			t.Errorf("counter = %d, want 5", r.counter.Load())
		}
	})
	t.Run("zero-read does not increment", func(t *testing.T) {
		r2 := newCIRenderer(io.Discard, 0, false)
		cr := &countingReader{r: strings.NewReader("x"), onRead: r2.AddBytes}
		buf := make([]byte, 0)
		_, _ = cr.Read(buf)
		if r2.counter.Load() != 0 {
			t.Errorf("counter must stay 0 on zero-length read")
		}
	})
	t.Run("error propagates", func(t *testing.T) {
		r3 := newCIRenderer(io.Discard, 0, false)
		cr := &countingReader{r: &errReader{err: errors.New("ci-boom")}, onRead: r3.AddBytes}
		_, err := cr.Read(make([]byte, 4))
		if err == nil || !strings.Contains(err.Error(), "ci-boom") {
			t.Errorf("expected ci-boom error, got %v", err)
		}
	})
}

func Test_newCIRenderer(t *testing.T) {
	type args struct {
		total int64
	}
	tests := []struct {
		name      string
		args      args
		wantTotal int64
	}{
		{name: "negative total stored as-is", args: args{total: -1}, wantTotal: -1},
		{name: "zero total stored", args: args{total: 0}, wantTotal: 0},
		{name: "positive total stored", args: args{total: 1024}, wantTotal: 1024},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &bytes.Buffer{}
			got := newCIRenderer(out, tt.args.total, false)
			if got == nil {
				t.Fatal("newCIRenderer returned nil")
			}
			if got.total.Load() != tt.wantTotal {
				t.Errorf("total = %d, want %d", got.total.Load(), tt.wantTotal)
			}
			if got.out != io.Writer(out) {
				t.Error("out writer not wired")
			}
			if got.stop == nil || got.done == nil {
				t.Error("stop/done channels must be allocated")
			}
			if got.barMove != 1 || got.tick != 150 {
				t.Errorf("default state mismatch: barMove=%d tick=%d",
					got.barMove, got.tick)
			}
			if out.String() != "" {
				t.Errorf("ctor must not write, got %q", out.String())
			}
		})
	}
}

func Test_ciRenderer_Start(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "start spawns loop that exits on context cancel"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, 100, false)
			ctx, cancel := context.WithCancel(context.Background())
			r.Start(ctx)
			if !r.started {
				t.Error("Start must set started flag")
			}
			if r.startedAt.IsZero() {
				t.Error("Start must record startedAt")
			}
			cancel()
			select {
			case <-r.done:
			case <-time.After(time.Second):
				t.Fatal("loop did not exit after context cancel")
			}
		})
	}
}

func Test_ciRenderer_Stop(t *testing.T) {
	tests := []struct {
		name         string
		startFirst   bool
		total        int64
		counter      int64 // value stored in r.counter before Stop; -1 means leave at zero
		lastBar      int
		lastPct      int  // percentage of the last printed frame, if any
		hadPrinted   bool // whether the renderer already printed a frame
		wantContains string
		wantOmit     string
		elements     progressElements // 0 keeps the full line
		wantEmpty    bool
	}{
		{name: "stop before start does not panic",
			startFirst: false, total: 0, counter: -1, lastBar: 0},
		{name: "stop after full download prints final 100 percent line",
			startFirst: true, total: 1024, counter: 1024, lastBar: 10,
			lastPct: 50, hadPrinted: true, wantContains: "100%"},
		{name: "stop after partial download does not print 100 percent",
			startFirst: true, total: 1024, counter: 512, lastBar: 10,
			lastPct: 50, hadPrinted: true, wantOmit: "100%"},
		{name: "stop with zero total prints no final line",
			startFirst: true, total: 0, counter: -1, lastBar: 10,
			lastPct: 50, hadPrinted: true, wantOmit: "100%"},
		{name: "stop without any prior print prints no final line",
			startFirst: true, total: 1024, counter: 1024, lastBar: 10,
			wantOmit: "100%"},
		{name: "stop after prior 100 percent print does not duplicate it",
			startFirst: true, total: 1024, counter: 1024, lastBar: 10,
			lastPct: 100, hadPrinted: true, wantOmit: "100%"},
		{name: "stop prints nothing when the final line is empty",
			startFirst: true, total: 1024, counter: 1024, lastBar: 10,
			lastPct: 50, hadPrinted: true,
			elements: elementsOf(ProgressElementETA), wantEmpty: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			r := newCIRenderer(buf, tt.total, false)
			if tt.startFirst {
				ctx, cancel := context.WithCancel(context.Background())
				r.Start(ctx)
				defer cancel()
				r.mu.Lock()
				r.startedAt = time.Now()
				r.lastBar = tt.lastBar
				r.lastPct = tt.lastPct
				if tt.elements != 0 {
					r.elements = tt.elements
				}
				if tt.hadPrinted {
					r.lastPrint = time.Now()
				}
				r.mu.Unlock()
			}
			if tt.counter >= 0 {
				r.counter.Store(tt.counter)
			}
			r.Stop()
			got := buf.String()
			if tt.wantContains != "" && !strings.Contains(got, tt.wantContains) {
				t.Errorf("Stop output = %q, want substring %q", got, tt.wantContains)
			}
			if tt.wantOmit != "" && strings.Contains(got, tt.wantOmit) {
				t.Errorf("Stop output = %q, must not contain %q", got, tt.wantOmit)
			}
			if tt.wantEmpty && got != "" {
				t.Errorf("Stop output = %q, want empty", got)
			}
		})
	}
}

// Test_ciRenderer_doubleStop exercises the stopped-flag branch in Stop:
// after the first call closes r.stop, the second call must see stopped and
// skip close (which would panic on an already-closed channel).
func Test_ciRenderer_doubleStop(_ *testing.T) {
	r := newCIRenderer(io.Discard, 0, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Start(ctx)
	r.Stop()
	r.Stop() // second call must not panic on an already-closed stop channel
}

func Test_ciRenderer_loop(t *testing.T) {
	tests := []struct {
		name    string
		trigger func(r *ciRenderer, cancel context.CancelFunc)
	}{
		{
			name: "loop exits when context canceled",
			trigger: func(_ *ciRenderer, cancel context.CancelFunc) {
				time.AfterFunc(20*time.Millisecond, cancel)
			},
		},
		{
			name: "loop exits when stop channel closed",
			trigger: func(r *ciRenderer, _ context.CancelFunc) {
				time.AfterFunc(20*time.Millisecond, func() { close(r.stop) })
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, 0, false)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tt.trigger(r, cancel)
			r.loop(ctx)
			select {
			case <-r.done:
			default:
				t.Fatal("loop must close done channel on exit")
			}
		})
	}
}

func Test_ciRenderer_frame(t *testing.T) {
	tests := []struct {
		name         string
		counter      int64
		total        int64
		wantNonEmpty bool
		wantContains string
	}{
		{name: "zero counter prints wave line", counter: 0, total: 1024, wantNonEmpty: true},
		{name: "bytes received with unknown total prints wave plus bytes",
			counter: 512, total: -1, wantContains: "B"},
		{name: "bytes received with known total prints pv line",
			counter: 512, total: 1024, wantContains: "%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			r := newCIRenderer(buf, tt.total, false)
			r.startedAt = time.Now()
			r.counter.Store(tt.counter)
			r.frame()
			got := buf.String()
			if tt.wantNonEmpty && got == "" {
				t.Errorf("frame output empty, want a wave line")
			}
			if tt.wantContains != "" && !strings.Contains(got, tt.wantContains) {
				t.Errorf("frame output = %q, want substring %q",
					got, tt.wantContains)
			}
		})
	}
}

func Test_ciRenderer_updateSpeed(t *testing.T) {
	type fields struct {
		speedEWMA   float64
		speedLastAt time.Time
		speedLastN  int64
	}
	type args struct {
		cur int64
		now time.Time
	}
	base := time.Now()
	tests := []struct {
		name             string
		fields           fields
		args             args
		wantEWMAExact    float64
		wantEWMAPositive bool
		wantEWMAAtMost   float64
		wantLastAtSet    bool
	}{
		{
			name: "first call initializes timestamp without computing EWMA",
			fields: fields{speedEWMA: 0,
				speedLastAt: time.Time{}, speedLastN: 0},
			args:          args{cur: 0, now: base},
			wantEWMAExact: 0, wantLastAtSet: true,
		},
		{
			name:          "zero dt leaves EWMA untouched",
			fields:        fields{speedEWMA: 0, speedLastAt: base, speedLastN: 0},
			args:          args{cur: 1000, now: base},
			wantEWMAExact: 0,
		},
		{
			name:             "positive dt computes positive EWMA",
			fields:           fields{speedEWMA: 0, speedLastAt: base, speedLastN: 0},
			args:             args{cur: 1000, now: base.Add(time.Second)},
			wantEWMAPositive: true,
		},
		{
			name:           "negative instantaneous rate must not raise EWMA",
			fields:         fields{speedEWMA: 500, speedLastAt: base, speedLastN: 1000},
			args:           args{cur: 0, now: base.Add(time.Second)},
			wantEWMAAtMost: 500,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, 0, false)
			r.speedEWMA = tt.fields.speedEWMA
			r.speedLastAt = tt.fields.speedLastAt
			r.speedLastN = tt.fields.speedLastN
			r.updateSpeed(tt.args.cur, tt.args.now)
			if tt.wantLastAtSet && r.speedLastAt.IsZero() {
				t.Error("updateSpeed must set speedLastAt on first call")
			}
			if tt.wantEWMAPositive && r.speedEWMA <= 0 {
				t.Errorf("expected positive EWMA, got %f", r.speedEWMA)
			}
			if tt.wantEWMAAtMost > 0 && r.speedEWMA > tt.wantEWMAAtMost {
				t.Errorf("EWMA must not exceed %f, got %f",
					tt.wantEWMAAtMost, r.speedEWMA)
			}
			if !tt.wantEWMAPositive && tt.wantEWMAAtMost == 0 &&
				r.speedEWMA != tt.wantEWMAExact {
				t.Errorf("EWMA = %f, want %f", r.speedEWMA, tt.wantEWMAExact)
			}
		})
	}
}

func Test_ciRenderer_printPVIfChanged(t *testing.T) {
	type fields struct {
		lastBar   int
		lastPrint time.Time
		lastPct   int
		elements  progressElements // 0 keeps the full line
	}
	type args struct {
		cur   int64
		total int64
		now   time.Time
	}
	now := time.Now()
	tests := []struct {
		name        string
		fields      fields
		args        args
		wantPrinted bool
	}{
		{
			name:        "first call always prints",
			fields:      fields{lastBar: 0, lastPrint: time.Time{}},
			args:        args{cur: 500, total: 1000, now: now},
			wantPrinted: true,
		},
		{
			name:        "bar advance forces print within window",
			fields:      fields{lastBar: 0, lastPrint: now},
			args:        args{cur: 900, total: 1000, now: now},
			wantPrinted: true,
		},
		{
			name:        "stale entry older than one second prints",
			fields:      fields{lastBar: -1, lastPrint: now.Add(-2 * time.Second)},
			args:        args{cur: 500, total: 1000, now: now},
			wantPrinted: true,
		},
		{
			name: "duplicate 100 percent after prior 100 percent print is suppressed",
			fields: fields{
				lastBar: -1, lastPrint: now.Add(-2 * time.Second), lastPct: 100,
			},
			args:        args{cur: 1000, total: 1000, now: now},
			wantPrinted: false,
		},
		{
			name: "without bar the same integer percent is suppressed",
			fields: fields{
				lastBar: 50, lastPrint: now, elements: elementsOf(ProgressElementPercent),
			},
			args:        args{cur: 505, total: 1000, now: now},
			wantPrinted: false,
		},
		{
			name: "without bar a new integer percent prints",
			fields: fields{
				lastBar: 50, lastPrint: now, elements: elementsOf(ProgressElementPercent),
			},
			args:        args{cur: 510, total: 1000, now: now},
			wantPrinted: true,
		},
		{
			name: "empty line is not printed",
			fields: fields{
				lastBar: -1, lastPrint: now.Add(-2 * time.Second), lastPct: 50,
				elements: elementsOf(ProgressElementETA),
			},
			args:        args{cur: 1000, total: 1000, now: now},
			wantPrinted: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			r := newCIRenderer(buf, tt.args.total, false)
			r.startedAt = now
			r.lastBar = tt.fields.lastBar
			r.lastPrint = tt.fields.lastPrint
			r.lastPct = tt.fields.lastPct
			if tt.fields.elements != 0 {
				r.elements = tt.fields.elements
			}
			before := buf.Len()
			r.printPVIfChanged(tt.args.cur, tt.args.total, tt.args.now)
			printed := buf.Len() > before
			if printed != tt.wantPrinted {
				t.Errorf("printPVIfChanged printed=%v, want %v (buf=%q)",
					printed, tt.wantPrinted, buf.String())
			}
		})
	}
}

func Test_ciRenderer_renderFinalLine(t *testing.T) {
	type args struct {
		cur   int64
		total int64
	}
	tests := []struct {
		name         string
		args         args
		wantContains string
	}{
		{name: "complete renders 100 percent",
			args: args{cur: 1024, total: 1024}, wantContains: "100%"},
		{name: "partial renders percent value",
			args: args{cur: 256, total: 1024}, wantContains: "%"},
		{name: "overflow clamps to 100 percent",
			args: args{cur: 2048, total: 1024}, wantContains: "100%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, tt.args.total, false)
			r.startedAt = time.Now()
			got := r.renderFinalLine(tt.args.cur, tt.args.total)
			if !strings.Contains(got, tt.wantContains) {
				t.Errorf("ciRenderer.renderFinalLine() = %q, want substring %q",
					got, tt.wantContains)
			}
		})
	}
}

func Test_ciRenderer_pvLine(t *testing.T) {
	type fields struct {
		speedEWMA float64
		elements  progressElements // 0 keeps the full line
		reverse   bool
		elapsed   time.Duration
	}
	type args struct {
		cur   int64
		total int64
	}
	// The examples transfer 109 of 112 MiB at 78.7 MiB/s, one second in.
	example := func(reverse bool, elems ...ProgressElement) fields {
		return fields{
			speedEWMA: 82523750, elements: elementsOf(elems...), reverse: reverse,
			elapsed: time.Second,
		}
	}
	exampleArgs := args{cur: 109 << 20, total: 112 << 20}
	all := []ProgressElement{
		ProgressElementBytes, ProgressElementElapsed, ProgressElementSpeed,
		ProgressElementBar, ProgressElementPercent, ProgressElementETA,
	}
	tests := []struct {
		name           string
		fields         fields
		args           args
		wantFilledGt0  bool
		wantPct        int
		wantContains   string
		wantOmitString string
		wantLine       string // exact line, checked when not empty
		wantStep       int    // throttling step, checked with wantLine
	}{
		{
			name:          "mid transfer shows ETA",
			fields:        fields{speedEWMA: 0},
			args:          args{cur: 512, total: 1024},
			wantFilledGt0: true, wantPct: 50, wantContains: "ETA",
		},
		{
			name:          "complete hides ETA at 100 percent",
			fields:        fields{speedEWMA: 0},
			args:          args{cur: 1024, total: 1024},
			wantFilledGt0: false, wantPct: 100, wantOmitString: "ETA",
		},
		{
			name:          "overflow clamps to 100 percent",
			fields:        fields{speedEWMA: 0},
			args:          args{cur: 2048, total: 1024},
			wantFilledGt0: false, wantPct: 100, wantContains: "100%",
		},
		{
			name:          "positive EWMA keeps ETA",
			fields:        fields{speedEWMA: 1024},
			args:          args{cur: 256, total: 1024},
			wantFilledGt0: true, wantPct: 25, wantContains: "ETA",
		},
		{
			name: "example full line reversed", fields: example(true, all...),
			args: exampleArgs, wantPct: 97, wantStep: 31,
			wantLine: "109M/112M 0:00:01 [78.7M/s] [<===============================]" +
				"  97% ETA 0:00:00",
		},
		{
			name: "example full line forward", fields: example(false, all...),
			args: exampleArgs, wantPct: 97, wantStep: 31,
			wantLine: "109M/112M 0:00:01 [78.7M/s] [===============================>]" +
				"  97% ETA 0:00:00",
		},
		{
			name: "example without bar",
			fields: example(true, ProgressElementETA, ProgressElementPercent,
				ProgressElementSpeed, ProgressElementElapsed, ProgressElementBytes),
			args: exampleArgs, wantPct: 97, wantStep: 97,
			wantLine: "109M/112M 0:00:01 [78.7M/s]  97% ETA 0:00:00",
		},
		{
			name: "example without bytes and bar",
			fields: example(true, ProgressElementElapsed, ProgressElementSpeed,
				ProgressElementPercent, ProgressElementETA),
			args: exampleArgs, wantPct: 97, wantStep: 97,
			wantLine: "0:00:01 [78.7M/s]  97% ETA 0:00:00",
		},
		{
			name: "example elapsed speed and ETA",
			fields: example(true, ProgressElementElapsed, ProgressElementSpeed,
				ProgressElementETA),
			args: exampleArgs, wantPct: 97, wantStep: 97,
			wantLine: "0:00:01 [78.7M/s] ETA 0:00:00",
		},
		{
			name: "example elapsed percent and ETA",
			fields: example(true, ProgressElementElapsed, ProgressElementPercent,
				ProgressElementETA),
			args: exampleArgs, wantPct: 97, wantStep: 97,
			wantLine: "0:00:01  97% ETA 0:00:00",
		},
		{
			name:   "example bytes and ETA",
			fields: example(true, ProgressElementETA, ProgressElementBytes),
			args:   exampleArgs, wantPct: 97, wantStep: 97,
			wantLine: "109M/112M ETA 0:00:00",
		},
		{
			name: "only bytes", fields: example(false, ProgressElementBytes),
			args: exampleArgs, wantPct: 97, wantStep: 97, wantLine: "109M/112M",
		},
		{
			name: "only elapsed", fields: example(false, ProgressElementElapsed),
			args: exampleArgs, wantPct: 97, wantStep: 97, wantLine: "0:00:01",
		},
		{
			name: "only speed", fields: example(false, ProgressElementSpeed),
			args: exampleArgs, wantPct: 97, wantStep: 97, wantLine: "[78.7M/s]",
		},
		{
			name: "only bar", fields: example(false, ProgressElementBar),
			args: exampleArgs, wantPct: 97, wantStep: 74,
			wantLine: "[" + strings.Repeat("=", 74) + ">--]",
		},
		{
			name: "only percent", fields: example(false, ProgressElementPercent),
			args: exampleArgs, wantPct: 97, wantStep: 97, wantLine: " 97%",
		},
		{
			name: "only ETA", fields: example(false, ProgressElementETA),
			args: exampleArgs, wantPct: 97, wantStep: 97, wantLine: "ETA 0:00:00",
		},
		{
			name: "unknown speed shows no estimate",
			fields: fields{
				elements: elementsOf(ProgressElementPercent, ProgressElementETA),
			},
			args: args{cur: 512, total: 1024}, wantPct: 50, wantStep: 50,
			wantLine: " 50% ETA -:--:--",
		},
		{
			name:   "a byte per second is still an unknown speed",
			fields: fields{speedEWMA: 1, elements: elementsOf(ProgressElementETA)},
			args:   args{cur: 512, total: 1024}, wantPct: 50, wantStep: 50,
			wantLine: "ETA -:--:--",
		},
		{
			name: "a known speed gives an estimate",
			fields: fields{
				speedEWMA: 1024,
				elements:  elementsOf(ProgressElementPercent, ProgressElementETA),
			},
			args: args{cur: 256, total: 1024}, wantPct: 25, wantStep: 25,
			wantLine: " 25% ETA 0:00:00",
		},
		{
			name:   "99.6 percent is floored",
			fields: fields{elements: elementsOf(ProgressElementPercent)},
			args:   args{cur: 996, total: 1000}, wantPct: 99, wantStep: 99,
			wantLine: " 99%",
		},
		{
			name:   "29 of 100 is 29 percent",
			fields: fields{elements: elementsOf(ProgressElementPercent)},
			args:   args{cur: 29, total: 100}, wantPct: 29, wantStep: 29,
			wantLine: " 29%",
		},
		{
			name:   "a huge size keeps a long estimate",
			fields: fields{speedEWMA: 2, elements: elementsOf(ProgressElementETA)},
			args:   args{cur: 1, total: math.MaxInt64}, wantPct: 0, wantStep: 0,
			wantLine: "ETA 1281023894007607:45:04",
		},
		{
			name:    "a huge unfinished size stays below 100 percent",
			fields:  fields{elements: elementsOf(ProgressElementPercent)},
			args:    args{cur: math.MaxInt64 - 1, total: math.MaxInt64},
			wantPct: 99, wantStep: 99, wantLine: " 99%",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, tt.args.total, tt.fields.reverse)
			r.speedEWMA = tt.fields.speedEWMA
			if tt.fields.elements != 0 {
				r.elements = tt.fields.elements
			}
			start := time.Now()
			r.startedAt = start
			got, filled, pct := r.pvLine(tt.args.cur, tt.args.total, start.Add(tt.fields.elapsed))
			if len(got) == 0 {
				t.Error("pvLine must produce a non-empty line")
			}
			if tt.wantFilledGt0 && filled <= 0 {
				t.Errorf("pvLine filled = %d, want > 0", filled)
			}
			if pct != tt.wantPct {
				t.Errorf("pvLine pct = %d, want %d", pct, tt.wantPct)
			}
			if tt.wantContains != "" && !strings.Contains(got, tt.wantContains) {
				t.Errorf("pvLine = %q, want substring %q", got, tt.wantContains)
			}
			if tt.wantOmitString != "" && strings.Contains(got, tt.wantOmitString) {
				t.Errorf("pvLine = %q, must not contain %q", got, tt.wantOmitString)
			}
			if tt.wantLine != "" && (got != tt.wantLine || filled != tt.wantStep) {
				t.Errorf("pvLine = %q, step %d, want %q, step %d",
					got, filled, tt.wantLine, tt.wantStep)
			}
		})
	}
}

func Test_ciRenderer_renderWaveLine(t *testing.T) {
	type args struct {
		w       int
		advance bool
	}
	tests := []struct {
		name             string
		barPos           int
		args             args
		wantLen          int
		wantStateChanges bool
		wantBarPos       int // marker start after the call
	}{
		{name: "advance mutates tick and barPos", barPos: 0,
			args: args{w: ciBarWidth, advance: true}, wantLen: ciBarWidth,
			wantStateChanges: true, wantBarPos: 1},
		{name: "no advance leaves state intact", barPos: 0,
			args: args{w: ciBarWidth, advance: false}, wantLen: ciBarWidth,
			wantStateChanges: false, wantBarPos: 0},
		{name: "barPos at right edge does not panic", barPos: ciBarWidth - ciBarMarkerLen - 1,
			args: args{w: ciBarWidth, advance: false}, wantLen: ciBarWidth,
			wantStateChanges: false, wantBarPos: ciBarWidth - ciBarMarkerLen - 1},
		{name: "narrower line pulls the marker inside",
			barPos: ciBarWidth - ciBarMarkerLen - 1, args: args{w: 30, advance: false},
			wantLen: 30, wantStateChanges: true, wantBarPos: 30 - ciBarMarkerLen - 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, 0, false)
			r.barPos = tt.barPos
			tickBefore, posBefore := r.tick, r.barPos
			got := r.renderWaveLine(tt.args.w, tt.args.advance)
			if len(got) != tt.wantLen {
				t.Errorf("ciRenderer.renderWaveLine() len = %d, want %d",
					len(got), tt.wantLen)
			}
			if r.barPos != tt.wantBarPos {
				t.Errorf("barPos = %d, want %d", r.barPos, tt.wantBarPos)
			}
			changed := r.tick != tickBefore || r.barPos != posBefore
			if changed != tt.wantStateChanges {
				t.Errorf("state changed=%v, want %v (tick %d→%d, barPos %d→%d)",
					changed, tt.wantStateChanges,
					tickBefore, r.tick, posBefore, r.barPos)
			}
		})
	}
}

// elementsOf builds a progress element set for test tables.
func elementsOf(elems ...ProgressElement) progressElements {
	return newProgressElements(elems)
}

// waveOf renders the first wave frame of a fresh renderer, w columns wide.
func waveOf(w int) string {
	return newCIRenderer(io.Discard, 0, false).renderWaveLine(w, true)
}

var mpbSpeedRe = regexp.MustCompile(`([0-9]+\.[0-9]{2}) (b|KiB|MiB|GiB|TiB)/s`)

// hasNonZeroSpeed reports whether mpb output shows a non-zero EWMA speed.
func hasNonZeroSpeed(s string) bool {
	for _, m := range mpbSpeedRe.FindAllStringSubmatch(s, -1) {
		if m[1] != "0.00" {
			return true
		}
	}
	return false
}

func Test_newProgressElements(t *testing.T) {
	type args struct {
		elems []ProgressElement
	}
	tests := []struct {
		name string
		args args
		want progressElements
	}{
		{name: "bytes", args: args{elems: []ProgressElement{ProgressElementBytes}}, want: 1},
		{name: "elapsed", args: args{elems: []ProgressElement{ProgressElementElapsed}},
			want: 2},
		{name: "speed", args: args{elems: []ProgressElement{ProgressElementSpeed}}, want: 4},
		{name: "bar", args: args{elems: []ProgressElement{ProgressElementBar}}, want: 8},
		{name: "percent", args: args{elems: []ProgressElement{ProgressElementPercent}},
			want: 16},
		{name: "ETA", args: args{elems: []ProgressElement{ProgressElementETA}}, want: 32},
		{name: "no elements", args: args{}, want: 0},
		{
			name: "duplicates and order are ignored",
			args: args{elems: []ProgressElement{
				ProgressElementETA, ProgressElementBytes, ProgressElementETA,
			}},
			want: 33,
		},
		{
			name: "unknown values are ignored",
			args: args{elems: []ProgressElement{-1, ProgressElementETA + 1, ProgressElementBar}},
			want: 8,
		},
		{
			name: "all elements make the full line",
			args: args{elems: []ProgressElement{
				ProgressElementBytes, ProgressElementElapsed, ProgressElementSpeed,
				ProgressElementBar, ProgressElementPercent, ProgressElementETA,
			}},
			want: progressAllElements,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := newProgressElements(tt.args.elems); got != tt.want {
				t.Errorf("newProgressElements() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_newProgressConfig(t *testing.T) {
	type args struct {
		opts []ProgressOption
	}
	buf := &bytes.Buffer{}
	tests := []struct {
		name string
		args args
		want progressConfig
	}{
		{name: "no options", args: args{}, want: progressConfig{}},
		{
			name: "name",
			args: args{opts: []ProgressOption{WithProgressName("pkg")}},
			want: progressConfig{opts: ProgressOptions{Name: "pkg"}},
		},
		{
			name: "total",
			args: args{opts: []ProgressOption{WithProgressTotal(42)}},
			want: progressConfig{opts: ProgressOptions{Total: 42}},
		},
		{
			name: "stderr",
			args: args{opts: []ProgressOption{WithProgressStderr(buf)}},
			want: progressConfig{opts: ProgressOptions{Stderr: buf}},
		},
		{
			name: "CI mode on",
			args: args{opts: []ProgressOption{WithProgressCIMode(true)}},
			want: progressConfig{opts: ProgressOptions{CIMode: ptrBool(true)}},
		},
		{
			name: "CI mode off",
			args: args{opts: []ProgressOption{WithProgressCIMode(false)}},
			want: progressConfig{opts: ProgressOptions{CIMode: ptrBool(false)}},
		},
		{
			name: "no progress bar",
			args: args{opts: []ProgressOption{WithProgressNoProgressBar(true)}},
			want: progressConfig{opts: ProgressOptions{NoProgressBar: true}},
		},
		{
			name: "reverse",
			args: args{opts: []ProgressOption{WithProgressReverse(true)}},
			want: progressConfig{opts: ProgressOptions{Reverse: true}},
		},
		{
			name: "refresh rate",
			args: args{opts: []ProgressOption{WithProgressRefreshRate(time.Second)}},
			want: progressConfig{opts: ProgressOptions{RefreshRate: time.Second}},
		},
		{
			name: "elements",
			args: args{opts: []ProgressOption{
				WithProgressElements(ProgressElementBar, ProgressElementBytes),
			}},
			want: progressConfig{
				elements: elementsOf(ProgressElementBytes, ProgressElementBar), custom: true,
			},
		},
		{
			name: "elements without arguments select an empty set",
			args: args{opts: []ProgressOption{WithProgressElements()}},
			want: progressConfig{custom: true},
		},
		{
			name: "last elements option wins",
			args: args{opts: []ProgressOption{
				WithProgressElements(ProgressElementBytes),
				WithProgressElements(ProgressElementETA),
			}},
			want: progressConfig{elements: elementsOf(ProgressElementETA), custom: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := newProgressConfig(tt.args.opts); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("newProgressConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewProgress(t *testing.T) {
	type args struct {
		ctx  context.Context
		opts []ProgressOption
	}
	// stopped makes the CI render loop exit at once, so only the frames
	// driven by the test are printed.
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	ciOut, noBarOut, noBytesOut := &bytes.Buffer{}, &bytes.Buffer{}, &bytes.Buffer{}
	addOut, writeOut := &bytes.Buffer{}, &bytes.Buffer{}
	// canceledOut collects the output of the mpb bar built on the already
	// canceled stopped context; live and ciLive are canceled by their cases
	// after the bar is built.
	canceledOut := &bytes.Buffer{}
	live, stopLive := context.WithCancel(context.Background())
	defer stopLive()
	ciLive, stopCILive := context.WithCancel(context.Background())
	defer stopCILive()
	elapsedRe := regexp.MustCompile(`[0-9]:[0-9]{2}:[0-9]{2}`)
	// mpb renders into the non-terminal buffers only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	tests := []struct {
		name  string
		args  args
		want  ProgressBar
		check func(t *testing.T, got ProgressBar) // replaces want when set
	}{
		{
			name: "empty element set in CI mode renders nothing",
			args: args{ctx: context.Background(), opts: []ProgressOption{
				WithProgressCIMode(true), WithProgressStderr(io.Discard),
				WithProgressElements(),
			}},
			want: noopProgressBar{},
		},
		{
			name: "unknown elements in mpb mode render nothing",
			args: args{ctx: context.Background(), opts: []ProgressOption{
				WithProgressCIMode(false), WithProgressStderr(io.Discard),
				WithProgressElements(-1),
			}},
			want: noopProgressBar{},
		},
		{
			name: "no progress bar wins over elements",
			args: args{ctx: context.Background(), opts: []ProgressOption{
				WithProgressNoProgressBar(true), WithProgressElements(ProgressElementBar),
			}},
			want: noopProgressBar{},
		},
		{
			name: "no elements option renders the full line",
			args: args{ctx: stopped, opts: []ProgressOption{
				WithProgressCIMode(true), WithProgressStderr(io.Discard),
			}},
			check: func(t *testing.T, got ProgressBar) {
				cp, ok := got.(*ciProgressBar)
				if !ok {
					t.Fatalf("NewProgress() = %T, want *ciProgressBar", got)
				}
				defer cp.Finish(nil)
				if cp.r.elements != progressAllElements {
					t.Errorf("elements = %b, want %b", cp.r.elements, progressAllElements)
				}
			},
		},
		{
			name: "CI mode switches from unknown to known size",
			args: args{ctx: stopped, opts: []ProgressOption{
				WithProgressCIMode(true), WithProgressStderr(ciOut), WithProgressTotal(-1),
				WithProgressElements(ProgressElementPercent, ProgressElementBytes),
			}},
			check: func(t *testing.T, got ProgressBar) {
				cp, ok := got.(*ciProgressBar)
				if !ok {
					t.Fatalf("NewProgress() = %T, want *ciProgressBar", got)
				}
				<-cp.r.done
				ciOut.Reset()
				cp.AddBytes(512)
				cp.r.frame()
				cp.r.frame()
				cp.SetTotal(1024)
				cp.r.frame()
				cp.Finish(nil)
				want := "512B\n512B/1.0K  50%\n"
				if s := ciOut.String(); s != want {
					t.Errorf("output = %q, want %q", s, want)
				}
			},
		},
		{
			name: "mpb without bar element draws no bar",
			args: args{ctx: context.Background(), opts: []ProgressOption{
				WithProgressCIMode(false), WithProgressStderr(noBarOut), WithProgressTotal(100),
				WithProgressRefreshRate(time.Millisecond),
				WithProgressElements(ProgressElementPercent, ProgressElementBytes),
			}},
			check: func(t *testing.T, got ProgressBar) {
				got.AddBytes(100)
				got.Finish(nil)
				s := noBarOut.String()
				if !strings.Contains(s, "100%") || !strings.Contains(s, " / ") ||
					strings.Contains(s, "|") {
					t.Errorf("output = %q, want percent and counters without a bar", s)
				}
			},
		},
		{
			name: "mpb without bytes element draws no counters",
			args: args{ctx: context.Background(), opts: []ProgressOption{
				WithProgressCIMode(false), WithProgressStderr(noBytesOut), WithProgressTotal(100),
				WithProgressRefreshRate(time.Millisecond),
				WithProgressElements(ProgressElementETA, ProgressElementBar,
					ProgressElementSpeed, ProgressElementElapsed),
			}},
			check: func(t *testing.T, got ProgressBar) {
				got.AddBytes(100)
				got.Finish(nil)
				s := noBytesOut.String()
				if !strings.Contains(s, "|") || !elapsedRe.MatchString(s) ||
					strings.Contains(s, " / ") || strings.Contains(s, "%") {
					t.Errorf("output = %q, want bar and elapsed time without counters", s)
				}
			},
		},
		{
			name: "mpb AddBytes feeds the EWMA speed",
			args: args{ctx: context.Background(), opts: []ProgressOption{
				WithProgressCIMode(false), WithProgressStderr(addOut),
				WithProgressRefreshRate(time.Millisecond),
			}},
			check: func(t *testing.T, got ProgressBar) {
				for i := 0; i < 12; i++ {
					time.Sleep(2 * time.Millisecond)
					got.AddBytes(1024)
				}
				got.Finish(nil)
				if s := addOut.String(); !hasNonZeroSpeed(s) {
					t.Errorf("output = %q, want a non-zero speed", s)
				}
			},
		},
		{
			name: "mpb WrapWriter feeds the EWMA speed",
			args: args{ctx: context.Background(), opts: []ProgressOption{
				WithProgressCIMode(false), WithProgressStderr(writeOut),
				WithProgressRefreshRate(time.Millisecond),
			}},
			check: func(t *testing.T, got ProgressBar) {
				w := got.WrapWriter(io.Discard)
				for i := 0; i < 12; i++ {
					time.Sleep(2 * time.Millisecond)
					if _, err := w.Write(make([]byte, 1024)); err != nil {
						t.Fatalf("Write: %v", err)
					}
				}
				if err := w.Close(); err != nil {
					t.Errorf("Close() error = %v, want nil", err)
				}
				got.Finish(nil)
				if s := writeOut.String(); !hasNonZeroSpeed(s) {
					t.Errorf("output = %q, want a non-zero speed", s)
				}
			},
		},
		{
			name: "mpb on a canceled context renders nothing",
			args: args{ctx: stopped, opts: []ProgressOption{
				WithProgressCIMode(false), WithProgressStderr(canceledOut), WithProgressTotal(100),
			}},
			check: func(t *testing.T, got ProgressBar) {
				if _, ok := got.(noopProgressBar); !ok {
					t.Errorf("NewProgress() = %T, want noopProgressBar", got)
				}
				exerciseBar(t, got)
				if s := canceledOut.String(); s != "" {
					t.Errorf("output = %q, want empty", s)
				}
			},
		},
		{
			name: "mpb bar canceled after creation stays safe",
			args: args{ctx: live, opts: []ProgressOption{
				WithProgressCIMode(false), WithProgressStderr(io.Discard), WithProgressTotal(100),
			}},
			check: func(t *testing.T, got ProgressBar) {
				mp, ok := got.(*mpbProgressBar)
				if !ok {
					t.Fatalf("NewProgress() = %T, want *mpbProgressBar", got)
				}
				stopLive()
				// Once the bar has stopped, mpb hands out no proxy reader any more.
				mp.bar.Wait()
				exerciseBar(t, got)
			},
		},
		{
			// The output is not checked: the render loop may still print
			// frames until it notices the canceled context.
			name: "CI on a canceled context stays safe",
			args: args{ctx: stopped, opts: []ProgressOption{
				WithProgressCIMode(true), WithProgressStderr(io.Discard), WithProgressTotal(100),
			}},
			check: func(t *testing.T, got ProgressBar) {
				if _, ok := got.(*ciProgressBar); !ok {
					t.Fatalf("NewProgress() = %T, want *ciProgressBar", got)
				}
				exerciseBar(t, got)
			},
		},
		{
			name: "CI canceled after start keeps the bar safe",
			args: args{ctx: ciLive, opts: []ProgressOption{
				WithProgressCIMode(true), WithProgressStderr(io.Discard), WithProgressTotal(100),
			}},
			check: func(t *testing.T, got ProgressBar) {
				cp, ok := got.(*ciProgressBar)
				if !ok {
					t.Fatalf("NewProgress() = %T, want *ciProgressBar", got)
				}
				got.AddBytes(50)
				stopCILive()
				<-cp.r.done
				exerciseBar(t, got)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewProgress(tt.args.ctx, tt.args.opts...)
			if tt.check != nil {
				tt.check(t, got)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NewProgress() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_ciRenderer_composeLine(t *testing.T) {
	type fields struct {
		elements progressElements
	}
	type args struct {
		cur int64
		now time.Time
	}
	start := time.Now()
	at := args{cur: 109 << 20, now: start.Add(time.Second)}
	tests := []struct {
		name   string
		fields fields
		args   args
		want   string
	}{
		{name: "only bytes", fields: fields{elementsOf(ProgressElementBytes)}, args: at,
			want: "109M"},
		{name: "only elapsed", fields: fields{elementsOf(ProgressElementElapsed)}, args: at,
			want: "0:00:01"},
		{name: "only speed", fields: fields{elementsOf(ProgressElementSpeed)}, args: at,
			want: "[78.7M/s]"},
		{name: "only bar draws a full-width wave",
			fields: fields{elementsOf(ProgressElementBar)}, args: at, want: waveOf(ciBarWidth)},
		{name: "percent and ETA are hidden",
			fields: fields{elementsOf(ProgressElementPercent, ProgressElementETA)}, args: at,
			want: ""},
		{name: "bytes and bar",
			fields: fields{elementsOf(ProgressElementBar, ProgressElementBytes)},
			args:   at, want: "109M " + waveOf(ciBarWidth-5)},
		{name: "full line", fields: fields{progressAllElements}, args: at,
			want: "109M 0:00:01 [78.7M/s] " + waveOf(ciBarWidth-23)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, -1, false)
			r.elements = tt.fields.elements
			r.startedAt = start
			r.speedEWMA = 82523750
			if got := r.composeLine(tt.args.cur, tt.args.now); got != tt.want {
				t.Errorf("ciRenderer.composeLine() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_ciRenderer_printComposeIfDue(t *testing.T) {
	type fields struct {
		elements    progressElements
		lastCompose time.Time
	}
	type args struct {
		cur int64
		now time.Time
	}
	now := time.Now()
	at := args{cur: 512, now: now}
	tests := []struct {
		name        string
		fields      fields
		args        args
		wantPrinted bool
	}{
		{name: "first line prints", fields: fields{elements: progressAllElements},
			args: at, wantPrinted: true},
		{name: "line within a second is suppressed",
			fields: fields{
				elements: progressAllElements, lastCompose: now.Add(-999 * time.Millisecond),
			},
			args: at, wantPrinted: false},
		{name: "line a second later prints",
			fields: fields{elements: progressAllElements, lastCompose: now.Add(-time.Second)},
			args:   at, wantPrinted: true},
		{name: "empty line is not printed",
			fields: fields{elements: elementsOf(ProgressElementPercent, ProgressElementETA)},
			args:   at, wantPrinted: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			r := newCIRenderer(buf, -1, false)
			r.elements = tt.fields.elements
			r.lastCompose = tt.fields.lastCompose
			r.startedAt = now
			r.printComposeIfDue(tt.args.cur, tt.args.now)
			printed := buf.Len() > 0
			if printed != tt.wantPrinted {
				t.Errorf("printComposeIfDue printed=%v, want %v (buf=%q)",
					printed, tt.wantPrinted, buf.String())
			}
			wantLast := tt.fields.lastCompose
			if tt.wantPrinted {
				wantLast = tt.args.now
			}
			if !r.lastCompose.Equal(wantLast) {
				t.Errorf("lastCompose = %v, want %v", r.lastCompose, wantLast)
			}
		})
	}
}

func TestNewProgressBar(t *testing.T) {
	type args struct {
		ctx  context.Context
		opts ProgressOptions
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	live, stopLive := context.WithCancel(context.Background())
	defer stopLive()
	canceledOut := &bytes.Buffer{}
	// mpb renders into non-terminal writers only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	tests := []struct {
		name  string
		args  args
		want  ProgressBar                         // nil accepts any bar
		check func(t *testing.T, got ProgressBar) // runs after want is compared
	}{
		{
			name: "mpb on a canceled context renders nothing",
			args: args{ctx: canceled, opts: ProgressOptions{
				Total: 100, Stderr: canceledOut, CIMode: ptrBool(false),
			}},
			want: noopProgressBar{},
			check: func(t *testing.T, got ProgressBar) {
				exerciseBar(t, got)
				if s := canceledOut.String(); s != "" {
					t.Errorf("output = %q, want empty", s)
				}
			},
		},
		{
			name: "mpb bar canceled after creation stays safe",
			args: args{ctx: live, opts: ProgressOptions{
				Total: 100, Stderr: io.Discard, CIMode: ptrBool(false),
			}},
			check: func(t *testing.T, got ProgressBar) {
				mp, ok := got.(*mpbProgressBar)
				if !ok {
					t.Fatalf("NewProgressBar() = %T, want *mpbProgressBar", got)
				}
				stopLive()
				// Once the bar has stopped, mpb hands out no proxy reader any more.
				mp.bar.Wait()
				exerciseBar(t, got)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewProgressBar(tt.args.ctx, tt.args.opts)
			if tt.want != nil && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NewProgressBar() = %v, want %v", got, tt.want)
			}
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func Test_newProgress(t *testing.T) {
	type args struct {
		ctx context.Context
		cfg progressConfig
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	seamOut := &bytes.Buffer{}
	addBar := mpbAddBar
	defer func() { mpbAddBar = addBar }()
	// mpb renders into non-terminal writers only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	mpbConfig := func(w io.Writer) progressConfig {
		return progressConfig{opts: ProgressOptions{
			Total: 10, Stderr: w, CIMode: ptrBool(false),
		}}
	}
	tests := []struct {
		name string
		args args
		want ProgressBar // nil accepts any bar
		// runs repeats the call, each time on a fresh child of args.ctx.
		runs int
		// beforeAdd runs between creating the mpb container and adding the
		// bar; cancel cancels the context of the current call.
		beforeAdd func(p *mpb.Progress, cancel context.CancelFunc)
		check     func(t *testing.T) // runs after all the calls
	}{
		{
			name: "canceled before the call starts no goroutines",
			args: args{ctx: canceled, cfg: mpbConfig(io.Discard)},
			want: noopProgressBar{},
			runs: 1,
		},
		{
			name: "canceled between container and bar renders nothing",
			args: args{ctx: context.Background(), cfg: mpbConfig(seamOut)},
			want: noopProgressBar{},
			runs: 1,
			beforeAdd: func(p *mpb.Progress, cancel context.CancelFunc) {
				cancel()
				// Waiting for the container to stop makes adding the bar fail.
				p.Shutdown()
			},
			check: func(t *testing.T) {
				if s := seamOut.String(); s != "" {
					t.Errorf("output = %q, want empty", s)
				}
			},
		},
		{
			name: "cancel concurrent with adding the bar never panics",
			args: args{ctx: context.Background(), cfg: mpbConfig(io.Discard)},
			runs: 200,
			beforeAdd: func(_ *mpb.Progress, cancel context.CancelFunc) {
				go cancel()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			for i := 0; i < tt.runs; i++ {
				ctx, cancel := context.WithCancel(tt.args.ctx)
				mpbAddBar = func(
					p *mpb.Progress, total int64, filler mpb.BarFiller,
					options ...mpb.BarOption,
				) (*mpb.Bar, error) {
					if tt.beforeAdd != nil {
						tt.beforeAdd(p, cancel)
					}
					return addBar(p, total, filler, options...)
				}
				got := newProgress(ctx, tt.args.cfg)
				if tt.want != nil && !reflect.DeepEqual(got, tt.want) {
					t.Errorf("newProgress() = %v, want %v", got, tt.want)
				}
				exerciseBar(t, got)
				cancel()
			}
			mpbAddBar = addBar
			if tt.check != nil {
				tt.check(t)
			}
			waitGoroutines(t, before)
		})
	}
}

// exerciseBar calls every ProgressBar method the way a transfer does and
// fails unless all of them return within 5s; the wrappers must pass the data
// through unchanged. The results are checked only after all the methods have
// returned, so a late method never reports into a finished test.
func exerciseBar(t *testing.T, bar ProgressBar) {
	t.Helper()
	var read []byte
	var readErr, readCloseErr, writeErr, writeCloseErr error
	var written int
	var sink bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		bar.AddBytes(3)
		bar.SetTotal(10)
		r := bar.WrapReader(strings.NewReader("abc"))
		read, readErr = io.ReadAll(r)
		readCloseErr = r.Close()
		w := bar.WrapWriter(&sink)
		written, writeErr = w.Write([]byte("abc"))
		writeCloseErr = w.Close()
		bar.Finish(nil)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ProgressBar methods did not return within 5s")
	}
	if readErr != nil || string(read) != "abc" {
		t.Errorf("WrapReader read %q, %v, want %q, nil", read, readErr, "abc")
	}
	if readCloseErr != nil {
		t.Errorf("WrapReader Close() error = %v, want nil", readCloseErr)
	}
	if writeErr != nil || written != 3 {
		t.Errorf("WrapWriter wrote %d, %v, want 3, nil", written, writeErr)
	}
	if writeCloseErr != nil {
		t.Errorf("WrapWriter Close() error = %v, want nil", writeCloseErr)
	}
	if s := sink.String(); s != "abc" {
		t.Errorf("WrapWriter passed %q, want %q", s, "abc")
	}
}

// waitGoroutines fails unless the number of goroutines drops back to at most
// want within 5s: mpb ends some of its goroutines only after Shutdown or Wait
// has returned.
func waitGoroutines(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > want {
		if time.Now().After(deadline) {
			t.Errorf("goroutines = %d, want at most %d", runtime.NumGoroutine(), want)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// prefixWriter marks every Write; the WriteString it gets from bytes.Buffer
// would skip the mark.
type prefixWriter struct{ bytes.Buffer }

func (w *prefixWriter) Write(b []byte) (int, error) {
	w.WriteString("> ")
	return w.Buffer.Write(b)
}

func Test_logLine(t *testing.T) {
	// mpb renders into the non-terminal buffers only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	newBar := func(out io.Writer) ProgressBar {
		return NewProgressBar(context.Background(), ProgressOptions{
			Stderr: out, CIMode: ptrBool(false), Total: -1,
		})
	}
	const line = "==> x failed: a\rb\x1b[2Kc\r\n"
	t.Run("above a bar the line is sanitized, elsewhere it is raw", func(t *testing.T) {
		out, other := &bytes.Buffer{}, &bytes.Buffer{}
		bar := newBar(out)
		logLine(out, line)
		logLine(other, line)
		bar.Finish(nil)
		const clean = "==> x failed: a b [2Kc\n"
		got := out.String()
		if !strings.Contains(got, clean) || strings.Contains(got, "a\rb") {
			t.Errorf("output with a bar = %q, want it to contain %q", got, clean)
		}
		if other.String() != line {
			t.Errorf("output without a bar = %q, want %q", other.String(), line)
		}
		logLine(out, line)
		if !strings.HasSuffix(out.String(), line) {
			t.Errorf("output after Finish = %q, want suffix %q", out.String(), line)
		}
	})
	t.Run("a finished container falls back to the writer", func(t *testing.T) {
		out := &bytes.Buffer{}
		p := mpb.New(mpb.WithOutput(io.Discard))
		p.Wait()
		addTTYBar(out, p)
		defer removeTTYBar(p)
		logLine(out, line)
		if out.String() != line {
			t.Errorf("output = %q, want %q", out.String(), line)
		}
	})
	t.Run("a finished newer container yields to an older bar", func(t *testing.T) {
		out := &bytes.Buffer{}
		// The older bar draws only in Finish, so a line written past it is in
		// out before Finish.
		bar := NewProgressBar(context.Background(), ProgressOptions{
			Stderr: out, CIMode: ptrBool(false), Total: -1, RefreshRate: time.Hour,
		})
		p := mpb.New(mpb.WithOutput(io.Discard))
		p.Wait()
		addTTYBar(out, p)
		defer removeTTYBar(p)
		logLine(out, line)
		before := out.String()
		bar.Finish(nil)
		const clean = "==> x failed: a b [2Kc\n"
		got := out.String()
		if before != "" || !strings.Contains(got, clean) ||
			strings.Contains(got, "a\rb") {
			t.Errorf("output = %q then %q, want empty then %q", before, got, clean)
		}
	})
	t.Run("a line without a bar goes through Write", func(t *testing.T) {
		for _, opts := range [][]mpb.ContainerOption{nil, mpbContainerOptions} {
			saved := mpbContainerOptions
			mpbContainerOptions = opts
			w := &prefixWriter{}
			logLine(w, line)
			mpbContainerOptions = saved
			if got := w.String(); got != "> "+line {
				t.Errorf("output = %q, want %q", got, "> "+line)
			}
		}
	})
	t.Run("a writer no bar draws on is written without the lock", func(t *testing.T) {
		saved := mpbContainerOptions
		mpbContainerOptions = nil
		defer func() { mpbContainerOptions = saved }()
		w := writerFunc(func(b []byte) (int, error) {
			logLine(io.Discard, "nested\n")
			return len(b), nil
		})
		done := make(chan struct{})
		go func() {
			logLine(w, line)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("logLine blocked on a writer that logs a line itself")
		}
	})
	t.Run("a canceled bar draws its final frame before the line", func(t *testing.T) {
		const clean = "==> x failed: a b [2Kc\n"
		for range 100 {
			out := &bytes.Buffer{}
			ctx, cancel := context.WithCancel(context.Background())
			bar := NewProgressBar(ctx, ProgressOptions{
				Stderr: out, CIMode: ptrBool(false), Total: -1,
			})
			cancel()
			logLine(out, line)
			bar.Finish(nil)
			// The line either went through the bar or was written after its
			// final frame, which would erase it on a terminal.
			got := out.String()
			if !strings.HasSuffix(got, line) && !strings.Contains(got, clean) {
				t.Fatalf("output = %q, want suffix %q or %q above the bar",
					got, line, clean)
			}
		}
	})
	t.Run("a container stopped without Finish leaves the registry", func(t *testing.T) {
		out := &bytes.Buffer{}
		ctx, cancel := context.WithCancel(context.Background())
		bar := NewProgressBar(ctx, ProgressOptions{
			Stderr: out, CIMode: ptrBool(false), Total: -1,
		}).(*mpbProgressBar)
		cancel()
		bar.p.Shutdown()
		logLine(out, line)
		ttyBarsMu.Lock()
		registered := false
		for _, b := range ttyBars {
			registered = registered || b.p == bar.p
		}
		ttyBarsMu.Unlock()
		if registered || !strings.HasSuffix(out.String(), line) {
			t.Errorf("registered = %v, output %q, want false and suffix %q",
				registered, out.String(), line)
		}
	})
	t.Run("a pipe keeps its write deadline", func(t *testing.T) {
		saved := mpbContainerOptions
		mpbContainerOptions = nil
		defer func() { mpbContainerOptions = saved }()
		checkPipeDeadline(t, func(w *os.File) { logLine(w, "x\n") })
		if mpbDraws((*os.File)(nil)) {
			t.Error("mpbDraws(nil *os.File) = true, want false")
		}
	})
	t.Run("Retry prints above the bar", func(t *testing.T) {
		out := &bytes.Buffer{}
		bar := newBar(out)
		calls := 0
		err := Retry(context.Background(), RetryOptions{Name: "x", Stderr: out,
			BackoffOptions: BackoffOptions{MaxRetriesTime: time.Second,
				BackoffInitial: time.Millisecond, BackoffStep: time.Millisecond,
				BackoffCap: time.Millisecond}}, func(context.Context) error {
			calls++
			if calls == 1 {
				return errors.New("a\rb")
			}
			return nil
		})
		bar.Finish(nil)
		const want = "==> x failed: a b, sleep 1ms, elapsed 0s of 1s\n"
		if err != nil || !strings.Contains(out.String(), want) {
			t.Errorf("Retry() = %v, output %q, want it to contain %q", err, out, want)
		}
	})
	t.Run("the stall watchdog prints above the bar", func(t *testing.T) {
		out := &bytes.Buffer{}
		bar := newBar(out)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		watchdog(ctx, cancel, &atomic.Bool{}, &atomic.Int64{}, time.Millisecond, 1, out,
			"x\r")
		bar.Finish(nil)
		const want = "==> x : transfer stalled (<1 B in 1ms), aborting\n"
		if !strings.Contains(out.String(), want) {
			t.Errorf("output = %q, want it to contain %q", out.String(), want)
		}
	})
}

// stoppedCIBar builds a CI bar of the elems on a canceled context and waits
// for its render loop to exit, so only the frames driven by the test are
// printed.
func stoppedCIBar(
	t *testing.T, out io.Writer, total int64, elems ...ProgressElement,
) *ciProgressBar {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cp, ok := NewProgress(ctx, WithProgressCIMode(true),
		WithProgressStderr(io.Discard), WithProgressTotal(total),
		WithProgressElements(elems...)).(*ciProgressBar)
	if !ok {
		t.Fatal("NewProgress() did not return a *ciProgressBar")
	}
	<-cp.r.done
	// The loop may draw a frame before it sees the canceled context, so the
	// bar writes to out only once the loop is done.
	cp.r.out = out
	return cp
}

// waitCollected runs the garbage collector until done reports true and fails
// t after 30s.
func waitCollected(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("the dropped bar was not cleaned up within 30s")
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
}

func Test_ciRenderer_finalLine(t *testing.T) {
	bytesPercent := elementsOf(ProgressElementBytes, ProgressElementPercent)
	tests := []struct {
		name     string
		total    int64
		cur      int64
		printed  bool     // a pv-style line was printed
		lastPct  int      // percentage of that line
		shown    [2]int64 // count and size of that line
		compose  int64    // count of the last unknown-size line, -1 for none
		elements progressElements
		want     string
	}{
		{name: "a full transfer after a partial line prints 100%",
			total: 1024, cur: 1024, printed: true, lastPct: 50,
			shown: [2]int64{512, 1024}, compose: -1, elements: bytesPercent,
			want: "1.0K/1.0K 100%"},
		{name: "a partial transfer that moved on prints its percentage",
			total: 1024, cur: 768, printed: true, lastPct: 50,
			shown: [2]int64{512, 1024}, compose: -1, elements: bytesPercent,
			want: "768B/1.0K  75%"},
		{name: "a new size alone prints a final line",
			total: 2048, cur: 512, printed: true,
			shown: [2]int64{512, 1024}, compose: -1, elements: bytesPercent,
			want: "512B/2.0K  25%"},
		{name: "a partial transfer unchanged since the last line prints nothing",
			total: 1024, cur: 512, printed: true, lastPct: 50,
			shown: [2]int64{512, 1024}, compose: -1, elements: bytesPercent},
		{name: "new bytes print a line that looks like the last one",
			total: 1000, cur: 502, printed: true, lastPct: 50,
			shown: [2]int64{501, 1000}, compose: -1,
			elements: elementsOf(ProgressElementPercent), want: " 50%"},
		{name: "no bytes print nothing",
			total: 0, cur: 0, printed: true, compose: 0, elements: bytesPercent},
		{name: "a known size without a prior line prints nothing",
			total: 1024, cur: 1024, compose: -1, elements: bytesPercent},
		{name: "a printed 100% is not repeated",
			total: 1024, cur: 1024, printed: true, lastPct: 100,
			shown: [2]int64{1024, 1024}, compose: -1, elements: bytesPercent},
		{name: "an empty final line is not printed",
			total: 1024, cur: 1024, printed: true, lastPct: 50,
			shown: [2]int64{512, 1024}, compose: -1,
			elements: elementsOf(ProgressElementETA)},
		{name: "an unknown size prints the bytes that changed",
			total: 0, cur: 2048, compose: 1024, elements: bytesPercent,
			want: "2.0K"},
		{name: "an unknown size unchanged since the last line prints nothing",
			total: 0, cur: 2048, compose: 2048, elements: bytesPercent},
		{name: "an unknown size without a prior line prints nothing",
			total: 0, cur: 2048, compose: -1, elements: bytesPercent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, tt.total, false)
			r.elements = tt.elements
			now := time.Now()
			r.startedAt = now
			if tt.printed {
				r.lastPrint = now
			}
			r.lastPct = tt.lastPct
			r.lastShownBytes, r.lastShownTotal = tt.shown[0], tt.shown[1]
			if tt.compose >= 0 {
				r.lastCompose, r.lastComposeBytes = now, tt.compose
			}
			if got := r.finalLine(tt.cur, tt.total); got != tt.want {
				t.Errorf("finalLine(%d, %d) = %q, want %q", tt.cur, tt.total, got, tt.want)
			}
		})
	}
}

// TestCIRenderer_FinalLine drives a CI bar through its public methods and
// checks every line it prints, the final one included.
func TestCIRenderer_FinalLine(t *testing.T) {
	tests := []struct {
		name  string
		total int64
		steps func(cp *ciProgressBar)
		want  string
	}{
		{
			name: "an unchanged partial transfer prints no final line", total: 1024,
			steps: func(cp *ciProgressBar) {
				cp.AddBytes(512)
				cp.r.frame()
			},
			want: "512B/1.0K  50%\n",
		},
		{
			name: "an unknown size prints its final bytes", total: -1,
			steps: func(cp *ciProgressBar) {
				cp.AddBytes(512)
				cp.r.frame()
				cp.AddBytes(512)
			},
			want: "512B\n1.0K\n",
		},
		{
			name: "an unknown size without new bytes prints no final line", total: -1,
			steps: func(cp *ciProgressBar) {
				cp.AddBytes(512)
				cp.r.frame()
			},
			want: "512B\n",
		},
		{
			name: "a new size after 100% prints its own progress", total: 10,
			steps: func(cp *ciProgressBar) {
				cp.AddBytes(5)
				cp.r.frame()
				cp.AddBytes(5)
				cp.r.frame()
				cp.SetTotal(20)
				cp.SetTotal(20)
				cp.AddBytes(10)
			},
			want: "5B/10B  50%\n10B/10B 100%\n20B/20B 100%\n",
		},
		{
			name: "a new size prints a line in the next frame", total: 1000,
			steps: func(cp *ciProgressBar) {
				cp.AddBytes(500)
				cp.r.frame()
				cp.AddBytes(500)
				cp.SetTotal(2000)
				cp.r.frame()
				cp.AddBytes(500)
			},
			want: "500B/1000B  50%\n1000B/2.0K  50%\n1.5K/2.0K  75%\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &bytes.Buffer{}
			cp := stoppedCIBar(t, out, tt.total,
				ProgressElementBytes, ProgressElementPercent)
			tt.steps(cp)
			cp.Finish(nil)
			if got := out.String(); got != tt.want {
				t.Errorf("output = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestCIRenderer_FinalLineIgnoresError checks that the CI output of
// Finish(err) equals the output of Finish(nil), for a full, a partial and an
// unknown-size transfer.
func TestCIRenderer_FinalLineIgnoresError(t *testing.T) {
	elems := []ProgressElement{ProgressElementBytes, ProgressElementSpeed,
		ProgressElementBar, ProgressElementPercent, ProgressElementETA}
	tests := []struct {
		name        string
		total       int64
		first, more int64
		last        string // substring of the final line
	}{
		{name: "a full transfer", total: 1024, first: 512, more: 512, last: "100%"},
		{name: "a partial transfer", total: 1024, first: 512, more: 256, last: " 75%"},
		{name: "an unknown size", total: -1, first: 512, more: 512, last: "1.0K "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var outputs [2]string
			for i, err := range []error{nil, errors.New("boom")} {
				out := &bytes.Buffer{}
				cp := stoppedCIBar(t, out, tt.total, elems...)
				cp.AddBytes(tt.first)
				cp.r.frame()
				cp.AddBytes(tt.more)
				cp.Finish(err)
				outputs[i] = out.String()
			}
			lines := strings.Split(strings.TrimSuffix(outputs[0], "\n"), "\n")
			if len(lines) != 2 || !strings.Contains(lines[1], tt.last) {
				t.Errorf("output = %q, want 2 lines, the last with %q", outputs[0], tt.last)
			}
			if outputs[1] != outputs[0] {
				t.Errorf("output with an error = %q, want %q", outputs[1], outputs[0])
			}
		})
	}
}

func Test_ciRenderer_AddBytes_saturates(t *testing.T) {
	r := newCIRenderer(io.Discard, 0, false)
	r.AddBytes(math.MaxInt64 - 1)
	r.AddBytes(2)
	r.AddBytes(math.MaxInt64)
	if got := r.counter.Load(); got != math.MaxInt64 {
		t.Errorf("counter = %d, want %d", got, int64(math.MaxInt64))
	}
}

func Test_ciRenderer_headParts_hugeSpeed(t *testing.T) {
	r := newCIRenderer(io.Discard, 0, false)
	r.elements = elementsOf(ProgressElementSpeed)
	r.speedEWMA = 1e30
	got := r.headParts("", time.Now())
	if want := []string{"[8.0E/s]"}; !reflect.DeepEqual(got, want) {
		t.Errorf("headParts() = %q, want %q", got, want)
	}
}

// flushBuffer records its content at every Flush and fails the Flush.
type flushBuffer struct {
	bytes.Buffer
	flushed []string
}

func (b *flushBuffer) Flush() error {
	b.flushed = append(b.flushed, b.String())
	return errors.New("flush failed")
}

func TestCIRenderer_FlushesEveryLine(t *testing.T) {
	out := &flushBuffer{}
	cp := stoppedCIBar(t, out, 1024, ProgressElementBytes, ProgressElementPercent)
	cp.AddBytes(512)
	cp.r.frame()
	cp.AddBytes(512)
	cp.Finish(nil)
	want := []string{"512B/1.0K  50%\n", "512B/1.0K  50%\n1.0K/1.0K 100%\n"}
	if !reflect.DeepEqual(out.flushed, want) {
		t.Errorf("contents at Flush = %q, want %q", out.flushed, want)
	}
}

func TestCIRenderer_OneWritePerLine(t *testing.T) {
	var writes []string
	w := writerFunc(func(p []byte) (int, error) {
		writes = append(writes, string(p))
		return len(p), nil
	})
	cp := stoppedCIBar(t, w, -1, ProgressElementBytes, ProgressElementPercent)
	cp.r.frame() // the wave
	cp.AddBytes(512)
	cp.r.frame() // the unknown-size line
	cp.SetTotal(1024)
	cp.r.frame() // the pv-style line
	cp.AddBytes(256)
	cp.Finish(nil) // the final line
	if len(writes) != 4 {
		t.Fatalf("writes = %q, want 4", writes)
	}
	for _, s := range writes {
		if strings.Count(s, "\n") != 1 || !strings.HasSuffix(s, "\n") {
			t.Errorf("write %q, want one whole line", s)
		}
	}
}

func TestCIRenderer_WriteErrorsAreIgnored(t *testing.T) {
	calls := 0
	w := writerFunc(func([]byte) (int, error) {
		calls++
		return 0, errors.New("broken stderr")
	})
	cp := stoppedCIBar(t, w, 10, ProgressElementBytes, ProgressElementPercent)
	cp.r.frame()
	cp.AddBytes(5)
	cp.r.frame()
	cp.AddBytes(5)
	cp.Finish(nil)
	// The wave, the 50% line and the final 100% line: a failed write counts
	// as printed.
	if calls != 3 {
		t.Errorf("writes = %d, want 3", calls)
	}
}

func TestCIRenderer_LineAboveTTYBar(t *testing.T) {
	// mpb renders into the non-terminal buffer only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	out := &bytes.Buffer{}
	// The bar draws only in Finish, so a line written past it is in out
	// before Finish.
	bar := NewProgressBar(context.Background(), ProgressOptions{
		Stderr: out, CIMode: ptrBool(false), Total: -1, RefreshRate: time.Hour,
	})
	r := newCIRenderer(out, 0, false)
	r.frame()
	before := out.String()
	bar.Finish(nil)
	wave := waveOf(ciBarWidth) + "\n"
	if before != "" || !strings.Contains(out.String(), wave) {
		t.Errorf("output = %q then %q, want empty then %q above the bar",
			before, out.String(), wave)
	}
}

func TestNewProgress_CIFramesIgnoreRefreshRate(t *testing.T) {
	var lines atomic.Int64
	w := writerFunc(func(p []byte) (int, error) {
		lines.Add(1)
		return len(p), nil
	})
	bar := NewProgress(context.Background(), WithProgressCIMode(true),
		WithProgressStderr(w), WithProgressRefreshRate(time.Hour))
	defer bar.Finish(nil)
	deadline := time.Now().Add(30 * time.Second)
	for lines.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("no CI frames within 30s with a one-hour RefreshRate")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A faster RefreshRate does not speed the frames up either: every frame
	// draws the wave, at most one per ciRefreshPeriod.
	var fast atomic.Int64
	fw := writerFunc(func(p []byte) (int, error) {
		fast.Add(1)
		return len(p), nil
	})
	start := time.Now()
	fastBar := NewProgress(context.Background(), WithProgressCIMode(true),
		WithProgressStderr(fw), WithProgressRefreshRate(time.Millisecond))
	time.Sleep(250 * time.Millisecond)
	n := fast.Load()
	limit := int64(time.Since(start)/ciRefreshPeriod) + 1
	fastBar.Finish(nil)
	if n > limit {
		t.Errorf("%d CI frames with a 1ms RefreshRate, want at most %d", n, limit)
	}
}

func Test_ciRenderer_updateSpeed_average(t *testing.T) {
	base := time.Now()
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	tests := []struct {
		name      string
		speed     float64
		hasBase   bool
		baseAt    int // ms
		baseBytes int64
		bytes     int64
		updateAt  int // ms
		want      float64
		wantAt    int // ms
		wantBytes int64
	}{
		{name: "the first call sets the base without a speed"},
		{name: "the first call keeps the bytes as the base",
			bytes: 700, wantBytes: 700},
		{name: "zero dt leaves the speed untouched",
			hasBase: true, bytes: 1000},
		{name: "the first rate is taken as is",
			hasBase: true, bytes: 1000, updateAt: 1000,
			want: 1000, wantAt: 1000, wantBytes: 1000},
		{name: "a later rate is averaged with alpha 1 - e^-dt",
			speed: 500, hasBase: true, baseBytes: 1000, bytes: 3000, updateAt: 1000,
			want: 1448.1808382428428, wantAt: 1000, wantBytes: 3000},
		{name: "a longer dt weights the new rate more",
			speed: 500, hasBase: true, bytes: 2000, updateAt: 2000,
			want: 932.3323583724323, wantAt: 2000, wantBytes: 2000},
		{name: "a negative instantaneous rate only decays the speed",
			speed: 500, hasBase: true, baseBytes: 1000, updateAt: 1000,
			want: 183.9397205857212, wantAt: 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newCIRenderer(io.Discard, 0, false)
			r.speedEWMA = tt.speed
			if tt.hasBase {
				r.speedLastAt, r.speedLastN = at(tt.baseAt), tt.baseBytes
			}
			r.updateSpeed(tt.bytes, at(tt.updateAt))
			if math.Abs(r.speedEWMA-tt.want) > 1e-6 {
				t.Errorf("speed = %v, want %v", r.speedEWMA, tt.want)
			}
			if !r.speedLastAt.Equal(at(tt.wantAt)) || r.speedLastN != tt.wantBytes {
				t.Errorf("base = %v, %d, want %v, %d",
					r.speedLastAt, r.speedLastN, at(tt.wantAt), tt.wantBytes)
			}
		})
	}

	// frame feeds the bytes counted since the previous frame to the average.
	r := newCIRenderer(io.Discard, 1<<20, false)
	r.AddBytes(1)
	r.frame()
	time.Sleep(10 * time.Millisecond)
	r.AddBytes(1 << 10)
	r.frame()
	if r.speedEWMA <= 0 {
		t.Errorf("speed after two frames = %v, want above 0", r.speedEWMA)
	}
}

func Test_ciRenderer_speedAndElapsedLines(t *testing.T) {
	out := &bytes.Buffer{}
	r := newCIRenderer(out, 0, false)
	r.elements = elementsOf(ProgressElementElapsed, ProgressElementSpeed)
	start := time.Now()
	r.startedAt = start
	for _, f := range []struct {
		ms    int
		bytes int64
	}{{0, 1 << 20}, {1000, 2 << 20}, {2000, 5 << 20}, {3500, 23 << 20 / 4}} {
		now := start.Add(time.Duration(f.ms) * time.Millisecond)
		r.updateSpeed(f.bytes, now)
		r.printComposeIfDue(f.bytes, now)
	}
	want := "0:00:00 [0B/s]\n0:00:01 [1.0M/s]\n0:00:02 [2.3M/s]\n0:00:03 [915K/s]\n"
	if got := out.String(); got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func Test_ciRenderer_unknownSizeWave(t *testing.T) {
	out := &bytes.Buffer{}
	r := newCIRenderer(out, 0, false)
	r.elements = elementsOf(ProgressElementBar)
	start := time.Now()
	r.startedAt = start
	r.frame()
	for _, ms := range []int{100, 200, 1200} {
		now := start.Add(time.Duration(ms) * time.Millisecond)
		r.updateSpeed(512, now)
		r.printComposeIfDue(512, now)
	}
	var want string
	for _, s := range []string{"-##=-#", " #=#=-#", " ##=#=-#"} {
		want += fmt.Sprintf("%-79s\n", s)
	}
	if got := out.String(); got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestCIRenderer_AbandonedBarStops(t *testing.T) {
	out := &bytes.Buffer{}
	r := func() *ciRenderer {
		bar := NewProgress(context.Background(), WithProgressCIMode(true),
			WithProgressStderr(out), WithProgressTotal(1024))
		bar.AddBytes(512)
		return bar.(*ciProgressBar).r
	}()
	waitCollected(t, func() bool {
		select {
		case <-r.done:
			return true
		default:
			return false
		}
	})
	printed := out.String()
	r.Stop()
	if got := out.String(); got != printed {
		t.Errorf("Stop after cleanup printed %q, want nothing", got[len(printed):])
	}

	// With the render loop stopped before the drop no frame can follow, so
	// any line after the frame below would be a final line.
	out.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r = func() *ciRenderer {
		bar := NewProgress(ctx, WithProgressCIMode(true),
			WithProgressStderr(io.Discard), WithProgressTotal(1024),
			WithProgressElements(ProgressElementBytes, ProgressElementPercent))
		cr := bar.(*ciProgressBar).r
		<-cr.done
		// As in stoppedCIBar, out is attached once the loop is done.
		cr.out = out
		bar.AddBytes(256)
		cr.frame()
		bar.AddBytes(256)
		return cr
	}()
	waitCollected(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.finalPrinted
	})
	r.Stop()
	if got, want := out.String(), "256B/1.0K  25%\n"; got != want {
		t.Errorf("output of a dropped bar = %q, want %q", got, want)
	}
}

func TestNewProgress_AbandonedTTYBarIsRemoved(t *testing.T) {
	// The registry lists only containers that draw, here with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	out := &bytes.Buffer{}
	p := func() *mpb.Progress {
		bar := NewProgress(context.Background(), WithProgressCIMode(false),
			WithProgressStderr(out), WithProgressTotal(1024))
		bar.AddBytes(512)
		return bar.(*mpbProgressBar).p
	}()
	waitCollected(t, func() bool {
		ttyBarsMu.Lock()
		defer ttyBarsMu.Unlock()
		for _, b := range ttyBars {
			if b.p == p {
				return false
			}
		}
		return true
	})
	// The container is removed from the registry after its last frame, so
	// out is complete here. That frame erases the bar and draws nothing.
	if s := out.String(); !strings.HasSuffix(s, "\x1b[J") {
		t.Errorf("output ends with %q, want the bar erased", s[max(0, len(s)-80):])
	}
}

func TestNewProgress_TTYFinish(t *testing.T) {
	// mpb renders into the non-terminal buffers only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	percentRe := regexp.MustCompile(`[0-9]+%`)
	tests := []struct {
		name       string
		total      int64
		setTotal   int64 // passed to SetTotal when positive
		add        int64
		err        error
		wantLast   string // last percentage drawn
		wantFailed bool
	}{
		{name: "an error marks the bar failed",
			total: 100, add: 40, err: errors.New("boom"),
			wantLast: "40%", wantFailed: true},
		{name: "an error marks a bar that reached its size failed",
			total: 100, add: 100, err: errors.New("boom"),
			wantLast: "100%", wantFailed: true},
		{name: "a full success is not marked failed",
			total: 100, add: 100, wantLast: "100%"},
		{name: "a new size applies to a bar created with a size",
			total: 100, setTotal: 200, add: 100, wantLast: "50%"},
		{name: "an unfinished success is not marked failed",
			total: 100, add: 40, wantLast: "40%"},
		{name: "a size given later keeps an unfinished bar unfinished",
			total: -1, setTotal: 100, add: 40, wantLast: "40%"},
		{name: "a size given later completes a bar that reached it",
			total: -1, setTotal: 100, add: 100, wantLast: "100%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &bytes.Buffer{}
			bar := NewProgress(context.Background(), WithProgressCIMode(false),
				WithProgressStderr(out), WithProgressTotal(tt.total),
				WithProgressRefreshRate(time.Millisecond),
				WithProgressElements(ProgressElementPercent))
			if tt.setTotal > 0 {
				bar.SetTotal(tt.setTotal)
			}
			bar.AddBytes(tt.add)
			bar.Finish(tt.err)
			s := out.String()
			frame := lastFrame(s)
			last := ""
			if all := percentRe.FindAllString(frame, -1); len(all) > 0 {
				last = all[len(all)-1]
			}
			if last != tt.wantLast ||
				strings.Contains(frame, "[failed]") != tt.wantFailed ||
				strings.Contains(s, "boom") {
				t.Errorf("output = %q, want the last frame at %q, failed %v and "+
					"no error text", s, tt.wantLast, tt.wantFailed)
			}
		})
	}
}

// TestNewProgress_TTYBarAtItsSizeAwaitsFinish checks that a bar which
// reached its size stays open until Finish, so Finish(err) still marks it
// failed even if its frames are drawn in between.
func TestNewProgress_TTYBarAtItsSizeAwaitsFinish(t *testing.T) {
	// mpb renders into the non-terminal buffer only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	out := &bytes.Buffer{}
	bar := NewProgress(context.Background(), WithProgressCIMode(false),
		WithProgressStderr(out), WithProgressTotal(100),
		WithProgressRefreshRate(time.Millisecond),
		WithProgressElements(ProgressElementPercent))
	bar.AddBytes(100)
	if bar.(*mpbProgressBar).bar.Completed() {
		t.Error("the bar completed before Finish")
	}
	bar.Finish(errors.New("boom"))
	s := out.String()
	frame := lastFrame(s)
	if !strings.Contains(frame, "100%") || !strings.Contains(frame, "[failed]") ||
		strings.Contains(s, "boom") {
		t.Errorf("output = %q, want the last frame at 100%% marked [failed]", s)
	}
}

// lastFrame returns what mpb drew after it last erased its bars.
func lastFrame(s string) string {
	if i := strings.LastIndex(s, "\x1b[J"); i >= 0 {
		return s[i+len("\x1b[J"):]
	}
	return s
}

func Test_clampedETA(t *testing.T) {
	d := clampedETA{decor.EwmaETA(decor.ET_STYLE_GO, 60)}
	ewma, ok := d.Unwrap().(decor.EwmaDecorator)
	if !ok {
		t.Fatal("clampedETA does not unwrap to an EWMA decorator")
	}
	// A second per byte, past the warm-up of the moving average.
	for range 20 {
		ewma.EwmaUpdate(1, time.Second)
	}
	if got, _ := d.Decor(decor.Statistics{Total: 100, Current: 40}); got != "1m0s" {
		t.Errorf("estimate below the size = %q, want %q", got, "1m0s")
	}
	if got, _ := d.Decor(decor.Statistics{Total: 100, Current: 150}); got != "0s" {
		t.Errorf("estimate past the size = %q, want %q", got, "0s")
	}
}

// TestNewProgress_TTYBarPastItsSize checks that a bar counting more bytes
// than its size never draws a negative estimate.
func TestNewProgress_TTYBarPastItsSize(t *testing.T) {
	// mpb renders into the non-terminal buffer only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	out := &bytes.Buffer{}
	bar := NewProgress(context.Background(), WithProgressCIMode(false),
		WithProgressStderr(out), WithProgressTotal(1),
		WithProgressRefreshRate(time.Millisecond),
		WithProgressElements(ProgressElementETA))
	// A byte per 150ms, 12 times, takes the moving average past its warm-up
	// with the count over a second's worth of bytes past the size.
	for range 12 {
		time.Sleep(150 * time.Millisecond)
		bar.AddBytes(1)
	}
	time.Sleep(20 * time.Millisecond)
	bar.Finish(nil)
	if s := out.String(); strings.Contains(s, "-") {
		t.Errorf("output = %q, want no negative estimate", s)
	}
}

// blockingReader blocks its first Read or WriteTo until release is closed.
type blockingReader struct {
	entered chan struct{}
	release chan struct{}
}

func (r *blockingReader) Read([]byte) (int, error) {
	close(r.entered)
	<-r.release
	return 0, io.EOF
}

// blockingWriterTo is a blockingReader that is also an io.WriterTo.
type blockingWriterTo struct{ *blockingReader }

func (r blockingWriterTo) WriteTo(io.Writer) (int64, error) {
	_, err := r.Read(nil)
	return 0, err
}

// TestNewProgress_TTYReaderKeepsBar checks that a TTY bar dropped without
// Finish stays registered while a call on its reader blocks, the last use of
// that reader.
func TestNewProgress_TTYReaderKeepsBar(t *testing.T) {
	// The registry lists only containers that draw, here with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	tests := []struct {
		name string
		src  func(*blockingReader) io.Reader
		call func(io.ReadCloser)
	}{
		{name: "Read",
			src:  func(b *blockingReader) io.Reader { return b },
			call: func(r io.ReadCloser) { _, _ = r.Read(make([]byte, 1)) }},
		{name: "WriteTo",
			src:  func(b *blockingReader) io.Reader { return blockingWriterTo{b} },
			call: func(r io.ReadCloser) { _, _ = r.(io.WriterTo).WriteTo(io.Discard) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &blockingReader{entered: make(chan struct{}), release: make(chan struct{})}
			done := make(chan struct{})
			p := func() *mpb.Progress {
				bar := NewProgress(context.Background(), WithProgressCIMode(false),
					WithProgressStderr(io.Discard), WithProgressTotal(1024),
					WithProgressRefreshRate(time.Millisecond))
				r := bar.WrapReader(tt.src(b))
				go func() {
					tt.call(r)
					close(done)
				}()
				return bar.(*mpbProgressBar).p
			}()
			<-b.entered
			// A dropped bar is removed within a few frames of 1ms after the
			// collection; 500ms leaves it ample time.
			for range 10 {
				runtime.GC()
				time.Sleep(50 * time.Millisecond)
			}
			ttyBarsMu.Lock()
			registered := slices.ContainsFunc(ttyBars, func(tb ttyBar) bool {
				return tb.p == p
			})
			ttyBarsMu.Unlock()
			close(b.release)
			<-done
			if !registered {
				t.Error("the bar was removed while its reader was in use")
			}
		})
	}
}

func TestNewProgress_TTYNameControls(t *testing.T) {
	// mpb renders into the non-terminal buffer only with auto refresh.
	mpbContainerOptions = []mpb.ContainerOption{mpb.WithAutoRefresh()}
	defer func() { mpbContainerOptions = nil }()
	out := &bytes.Buffer{}
	bar := NewProgress(context.Background(), WithProgressCIMode(false),
		WithProgressStderr(out), WithProgressName("a\ab\r\nc"), WithProgressTotal(10),
		WithProgressRefreshRate(time.Millisecond),
		WithProgressElements(ProgressElementPercent))
	bar.AddBytes(10)
	bar.Finish(nil)
	if s := out.String(); !strings.Contains(s, "a b  c ") || strings.Contains(s, "\a") {
		t.Errorf("output = %q, want the name as %q", s, "a b  c ")
	}
}

func Test_mpbProgressBar_WrapReader_WriterTo(t *testing.T) {
	bar := NewProgress(context.Background(), WithProgressCIMode(false),
		WithProgressStderr(io.Discard), WithProgressTotal(6))
	defer bar.Finish(nil)
	wt, ok := bar.WrapReader(strings.NewReader("abc")).(io.WriterTo)
	if !ok {
		t.Fatal("WrapReader of an io.WriterTo is not an io.WriterTo")
	}
	var got bytes.Buffer
	if n, err := wt.WriteTo(&got); n != 3 || err != nil {
		t.Errorf("WriteTo() = %d, %v, want 3, nil", n, err)
	}
	plain := bar.WrapReader(struct{ io.Reader }{strings.NewReader("def")})
	if _, ok := plain.(io.WriterTo); ok {
		t.Error("WrapReader of a plain reader is an io.WriterTo")
	}
	data, err := io.ReadAll(plain)
	if err != nil || got.String()+string(data) != "abcdef" {
		t.Errorf("read %q, %q, %v, want %q", got.String(), data, err, "abcdef")
	}
}
