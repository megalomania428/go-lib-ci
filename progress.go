// Package ci is documented in doc.go.
// cspell:ignore barw Ewma Kibi KMGTPE Rbound vbauerster
package ci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
	"golang.org/x/term"
)

const (
	ciBarWidth = 79
	// ciBarMarkerLen is the length of the "-=O=-" bar marker. barPos is
	// clamped to [0, w-ciBarMarkerLen-1] so the marker fits within the line.
	ciBarMarkerLen  = 5
	ciRefreshPeriod = 100 * time.Millisecond
	ciWaveSineSteps = 200
	// defaultProgressRefresh is the mpb redraw period used as the zero-value
	// fallback for ProgressOptions.RefreshRate.
	defaultProgressRefresh = 150 * time.Millisecond
)

var ciSinusTable = func() [ciWaveSineSteps]int {
	var t [ciWaveSineSteps]int
	for i := 0; i < ciWaveSineSteps; i++ {
		v := math.Sin(float64(i) / float64(ciWaveSineSteps) * 2 * math.Pi)
		t[i] = int(v*500000 + 500000)
	}
	return t
}()

// ProgressElement is one element of the progress line. Elements are always
// rendered in the order of the declarations below, whatever order they are
// selected in. The examples below are the CI renderer output; in a terminal
// mpb draws its own form of each element, for example "7.26 MiB/s".
type ProgressElement int

const (
	// ProgressElementBytes is the byte counter, "109M/112M"; while the size
	// is unknown the CI renderer shows only the transferred bytes, "109M".
	ProgressElementBytes ProgressElement = iota
	// ProgressElementElapsed is the elapsed time, "0:00:01".
	ProgressElementElapsed
	// ProgressElementSpeed is the transfer speed, "[78.7M/s]".
	ProgressElementSpeed
	// ProgressElementBar is the bar, "[<====]"; while the size is unknown
	// the CI renderer draws a wave instead.
	ProgressElementBar
	// ProgressElementPercent is the completed percentage, "97%"; the CI
	// renderer hides it while the size is unknown.
	ProgressElementPercent
	// ProgressElementETA is the remaining time, "ETA 0:00:00"; the CI
	// renderer shows "ETA -:--:--" while the speed is at most a byte per
	// second, and hides it while the size is unknown and once the transfer
	// is complete.
	ProgressElementETA
)

// progressElements is a set of ProgressElement values, one bit per element.
type progressElements uint8

// progressAllElements is the full progress line, used when no set is given.
const progressAllElements progressElements = 1<<(ProgressElementETA+1) - 1

// newProgressElements builds a set from elems, ignoring duplicates and values
// outside the declared ProgressElement constants.
func newProgressElements(elems []ProgressElement) progressElements {
	var s progressElements
	for _, e := range elems {
		if e >= ProgressElementBytes && e <= ProgressElementETA {
			s |= 1 << e
		}
	}
	return s
}

func (s progressElements) has(e ProgressElement) bool { return s&(1<<e) != 0 }

// ciRenderer prints a progress bar with one frame per line, so that CI log
// viewers that do not honor carriage returns keep every frame in the log as
// a vertical trail.
//
// While no bytes have arrived yet it prints wave frames (a moving "-=O=-"
// marker plus four "#" characters walking along a sine curve), matching the
// look of curl's fly() in tool_cb_prg.c. Once the first byte is received and
// the size is known it switches to a pv-style line built from the selected
// elements, the full one being:
//
//	3.0M/20.0M 0:01:06 [18.6K/s] [====>-----------]  30% ETA 0:05:58
//
// A new line is printed whenever the progress bar advances by at least one
// character (without the bar element: whenever the integer percentage
// changes) or once per second, whichever comes first. While the size is
// unknown it prints the selected bytes, elapsed time and speed followed by a
// wave in place of the bar, once per second.
//
// Stop prints a final line only after a line of the same size kind, known or
// unknown, and only when the bytes or the known size changed since. A line
// goes out in one Write through logLine, so a terminal bar drawing on the
// same writer keeps its block, and a writer with a Flush() error method is
// flushed after it. Write and Flush errors are ignored.
type ciRenderer struct {
	out       io.Writer
	total     atomic.Int64
	counter   atomic.Int64
	stop      chan struct{}
	done      chan struct{}
	mu        sync.Mutex
	startedAt time.Time
	tick      int
	barPos    int
	barMove   int
	// lastBar is the throttling step of the last printed pv-style line: the
	// filled bar cells, or the integer percentage without the bar element.
	lastBar   int
	lastPrint time.Time
	// lastCompose is when the last unknown-size line was printed and
	// lastComposeBytes the count it showed.
	lastCompose      time.Time
	lastComposeBytes int64
	// elements is the set of line elements to render, never empty.
	elements progressElements
	// lastPct is the last percentage actually printed by printPVIfChanged,
	// and lastShownBytes and lastShownTotal the count and size it showed.
	// They are used so Stop does not repeat the last line or a 100% line
	// and does not draw a lone 100% frame without any prior output.
	lastPct        int
	lastShownBytes int64
	lastShownTotal int64
	// finalPrinted is set by Stop after it has handled the optional final
	// line, so a second Stop is a no-op without faking lastPct.
	finalPrinted bool
	// EWMA speed state, bytes per second.
	speedEWMA   float64
	speedLastAt time.Time
	speedLastN  int64
	started     bool
	// reverse fills the bar tail-first instead of head-first, used for
	// upload progress so the direction matches bytes leaving to the network.
	reverse bool
	// stopped is set under mu when stop is closed, so concurrent Stop
	// calls do not race on close(r.stop).
	stopped bool
}

func newCIRenderer(out io.Writer, total int64, reverse bool) *ciRenderer {
	r := &ciRenderer{
		out:      out,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		barMove:  1,
		tick:     150,
		reverse:  reverse,
		elements: progressAllElements,
	}
	r.total.Store(total)
	return r
}

// SetTotal updates the expected transfer size once known. A different size
// starts the lines over, its 100% line included: progress toward the
// previous size says nothing about the new one. A final line that would
// repeat the last printed one is still left out. The time of the last line
// is kept, so the line of the new size comes in the next frame.
func (r *ciRenderer) SetTotal(total int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.total.Load() != total {
		r.lastBar = -1
		r.lastPct = 0
	}
	r.total.Store(total)
}

func (r *ciRenderer) Start(ctx context.Context) {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return
	}
	r.started = true
	r.startedAt = time.Now()
	r.mu.Unlock()
	go r.loop(ctx)
}

func (r *ciRenderer) Stop() {
	r.mu.Lock()
	if !r.started {
		r.mu.Unlock()
		return
	}
	if !r.stopped {
		r.stopped = true
		close(r.stop)
	}
	r.mu.Unlock()
	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalPrinted {
		return
	}
	if final := r.finalLine(r.counter.Load(), r.total.Load()); final != "" {
		r.printLine(final)
	}
	r.finalPrinted = true
}

// finalLine returns the line Stop prints, or "" when it would add nothing: a
// final line follows only a line of the same size kind, known or unknown,
// and only when the bytes or the known size changed since, even if the text
// looks the same.
func (r *ciRenderer) finalLine(cur, total int64) string {
	switch {
	case cur == 0:
		return ""
	case total <= 0:
		if r.lastCompose.IsZero() || cur == r.lastComposeBytes {
			return ""
		}
		return r.composeLine(cur, time.Now())
	case r.lastPrint.IsZero() || r.lastPct >= 100 ||
		(cur == r.lastShownBytes && total == r.lastShownTotal):
		return ""
	}
	return r.renderFinalLine(cur, total)
}

// abandon stops the render loop of a bar dropped without Finish. It prints
// no final line and makes a later Stop print none either.
func (r *ciRenderer) abandon() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finalPrinted = true
	if !r.stopped {
		r.stopped = true
		close(r.stop)
	}
}

// AddBytes is called by the counting reader on every Read. The counter
// saturates at math.MaxInt64 instead of wrapping around to negative.
func (r *ciRenderer) AddBytes(n int64) {
	if n <= 0 {
		return
	}
	for {
		cur := r.counter.Load()
		next := cur + n
		if next < cur {
			next = math.MaxInt64
		}
		if r.counter.CompareAndSwap(cur, next) {
			return
		}
	}
}

// printLine writes one line through logLine, so a terminal bar drawing on
// the same writer prints it above its block, then flushes a buffered
// writer. Progress is decoration: write and flush errors are ignored.
func (r *ciRenderer) printLine(line string) {
	logLine(r.out, line+"\n")
	if f, ok := r.out.(interface{ Flush() error }); ok {
		_ = f.Flush()
	}
}

func (r *ciRenderer) loop(ctx context.Context) {
	defer close(r.done)
	ticker := time.NewTicker(ciRefreshPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.stop:
			return
		case <-ticker.C:
			r.frame()
		}
	}
}

func (r *ciRenderer) frame() {
	cur := r.counter.Load()
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur == 0 {
		r.printLine(r.renderWaveLine(ciBarWidth, true))
		return
	}
	r.updateSpeed(cur, now)
	total := r.total.Load()
	if total <= 0 {
		r.printComposeIfDue(cur, now)
		return
	}
	r.printPVIfChanged(cur, total, now)
}

// updateSpeed maintains an EWMA of the throughput in bytes per second with a
// ~1 second time constant, matching pv -r behavior.
func (r *ciRenderer) updateSpeed(cur int64, now time.Time) {
	if r.speedLastAt.IsZero() {
		r.speedLastAt = now
		r.speedLastN = cur
		return
	}
	dt := now.Sub(r.speedLastAt).Seconds()
	if dt <= 0 {
		return
	}
	inst := float64(cur-r.speedLastN) / dt
	if inst < 0 {
		inst = 0
	}
	const tau = 1.0
	alpha := 1 - math.Exp(-dt/tau)
	if r.speedEWMA == 0 {
		r.speedEWMA = inst
	} else {
		r.speedEWMA = alpha*inst + (1-alpha)*r.speedEWMA
	}
	r.speedLastAt = now
	r.speedLastN = cur
}

// printComposeIfDue prints the unknown-size line at most once per second.
// A line left empty by the selected elements is not printed.
func (r *ciRenderer) printComposeIfDue(cur int64, now time.Time) {
	if !r.lastCompose.IsZero() && now.Sub(r.lastCompose) < time.Second {
		return
	}
	line := r.composeLine(cur, now)
	if line == "" {
		return
	}
	r.printLine(line)
	r.lastCompose = now
	r.lastComposeBytes = cur
}

// composeLine renders the unknown-size line: the selected bytes (only the
// transferred count), elapsed time and speed, then a bare wave filling the
// rest of the ciBarWidth columns when the bar element is selected.
func (r *ciRenderer) composeLine(cur int64, now time.Time) string {
	parts := r.headParts(humanBytes(cur, true), now)
	if !r.elements.has(ProgressElementBar) {
		return strings.Join(parts, " ")
	}
	w := ciBarWidth
	for _, p := range parts {
		w -= len(p) + 1
	}
	return strings.Join(append(parts, r.renderWaveLine(w, true)), " ")
}

// headParts returns the selected elements that precede the bar: bytes, then
// elapsed time, then speed.
func (r *ciRenderer) headParts(bytes string, now time.Time) []string {
	var parts []string
	if r.elements.has(ProgressElementBytes) {
		parts = append(parts, bytes)
	}
	if r.elements.has(ProgressElementElapsed) {
		parts = append(parts, formatDuration(now.Sub(r.startedAt)))
	}
	if r.elements.has(ProgressElementSpeed) {
		parts = append(parts, "["+humanBytes(satInt64(r.speedEWMA), true)+"/s]")
	}
	return parts
}

func (r *ciRenderer) printPVIfChanged(cur, total int64, now time.Time) {
	line, step, pct := r.pvLine(cur, total, now)
	sinceLast := now.Sub(r.lastPrint)
	changed := r.lastPrint.IsZero() || step != r.lastBar || sinceLast >= time.Second
	if !changed {
		return
	}
	if pct >= 100 && (r.lastPrint.IsZero() || r.lastPct >= 100) {
		return
	}
	if line == "" {
		return
	}
	r.printLine(line)
	r.lastBar = step
	r.lastPct = pct
	r.lastPrint = now
	r.lastShownBytes = cur
	r.lastShownTotal = total
}

func (r *ciRenderer) renderFinalLine(cur, total int64) string {
	line, _, _ := r.pvLine(cur, total, time.Now())
	return line
}

// pvLine renders a pv-style progress line from the selected elements joined
// by single spaces, the full one being:
//
//	3.0M/20.0M 0:01:06 [18.6K/s] [====>-----------]  30% ETA 0:05:58
//
// The bar takes the columns left to ciBarWidth by the other elements, ETA is
// omitted once cur reaches total, and an empty selection yields "". It
// returns the line, the throttling step (the number of filled bar cells, or
// the integer percentage without the bar element) and the integer
// percentage. When r.reverse is true the filled region grows from the right
// edge of the bar instead of the left.
func (r *ciRenderer) pvLine(cur, total int64, now time.Time) (string, int, int) {
	if cur > total {
		cur = total
	}
	frac := float64(cur) / float64(total)
	// Floored in integers, since 29 / 100 * 100 is 28.999… in floats, and
	// below 100 until cur reaches total, so 100% never shows next to an
	// unfinished bar. cur <= total keeps the quotient below 2^64.
	hi, lo := bits.Mul64(uint64(cur), 100)
	q, _ := bits.Div64(hi, lo, uint64(total))
	pct := int(q)
	head := r.headParts(humanBytes(cur, true)+"/"+humanBytes(total, true), now)
	var tail []string
	if r.elements.has(ProgressElementPercent) {
		tail = append(tail, fmt.Sprintf("%3d%%", pct))
	}
	if r.elements.has(ProgressElementETA) && cur < total {
		tail = append(tail, "ETA "+r.eta(total-cur))
	}
	if !r.elements.has(ProgressElementBar) {
		return strings.Join(append(head, tail...), " "), int(pct), pct
	}
	barw := ciBarWidth - 2
	for _, p := range head {
		barw -= len(p) + 1
	}
	for _, p := range tail {
		barw -= len(p) + 1
	}
	filled := int(float64(barw) * frac)
	bar := make([]byte, barw)
	if r.reverse {
		for i := 0; i < barw; i++ {
			bar[i] = '-'
		}
		for i := barw - filled; i < barw; i++ {
			bar[i] = '='
		}
		head := barw - filled - 1
		if head >= 0 && cur < total {
			bar[head] = '<'
		}
	} else {
		for i := 0; i < filled; i++ {
			bar[i] = '='
		}
		head := filled
		if head < barw && cur < total {
			bar[head] = '>'
			head++
		}
		for i := head; i < barw; i++ {
			bar[i] = '-'
		}
	}
	head = append(head, "["+string(bar)+"]")
	return strings.Join(append(head, tail...), " "), filled, pct
}

// eta renders the time to transfer left more bytes at the current speed in
// whole seconds, without overflowing time.Duration on a huge size.
func (r *ciRenderer) eta(left int64) string {
	// At a byte per second or less the speed is unknown or stalled, and no
	// estimate is honest.
	if r.speedEWMA <= 1 {
		return "-:--:--"
	}
	return formatSeconds(satInt64(float64(left) / r.speedEWMA))
}

// humanBytes renders a byte count as a human-readable string. When short is
// true the output uses compact pv-style single-letter suffixes without spaces
// (e.g. "3.0M"). When short is false it uses IEC binary suffixes with spaces
// (e.g. "3.0 MiB"). The unit and the digits follow the rounded value, so
// 1048575 is "1.0M" rather than "1024K".
func humanBytes(n int64, short bool) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	const suffixes = "KMGTPE"
	if n < unit {
		if short {
			return fmt.Sprintf("%dB", n)
		}
		return fmt.Sprintf("%d B", n)
	}
	f, idx := float64(n)/unit, 0
	for f >= unit && idx < len(suffixes)-1 {
		f /= unit
		idx++
	}
	text := humanNumber(f, short)
	// Rounding can reach the next unit: 1048575 bytes would print 1024K.
	if strings.HasPrefix(text, "1024") && idx < len(suffixes)-1 {
		f /= unit
		idx++
		text = humanNumber(f, short)
	}
	if short {
		return fmt.Sprintf("%s%c", text, suffixes[idx])
	}
	return fmt.Sprintf("%s %ciB", text, suffixes[idx])
}

// humanNumber renders f with one decimal; a short number keeps the decimal
// only while it has at most two digits after rounding, so 99.96 is "100".
func humanNumber(f float64, short bool) string {
	text := fmt.Sprintf("%.1f", f)
	if short && len(text) > 4 {
		return fmt.Sprintf("%.0f", f)
	}
	return text
}

// formatDuration renders a duration as h:mm:ss, matching pv output like
// "0:01:06" and "0:05:58".
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return formatSeconds(int64(d / time.Second))
}

// formatSeconds renders whole seconds as h:mm:ss, hours unbounded.
func formatSeconds(total int64) string {
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	return fmt.Sprintf("%d:%02d:%02d", h, m, s)
}

// satInt64 converts a non-negative f to int64, saturating at math.MaxInt64
// where a plain conversion is undefined.
func satInt64(f float64) int64 {
	if f >= math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(f)
}

// renderWaveLine mirrors the fly() function from curl's tool_cb_prg.c. The
// "-=O=-" marker walks left-to-right, then right-to-left, while four "#"
// characters ride four sine waves shifted by 5 ticks each across w columns.
// The tick counter is advanced by 2 per frame, exactly like curl.
func (r *ciRenderer) renderWaveLine(w int, advance bool) string {
	buf := make([]byte, w)
	for i := 0; i < w; i++ {
		buf[i] = ' '
	}
	check := w - 2
	// A narrower line than the previous frame pulls the marker back inside.
	if maxPos := w - ciBarMarkerLen - 1; maxPos >= 0 && r.barPos > maxPos {
		r.barPos, r.barMove = maxPos, -1
	}
	if r.barPos >= 0 && r.barPos+ciBarMarkerLen <= w {
		copy(buf[r.barPos:], "-=O=-")
	}
	if check > 0 {
		for _, shift := range []int{0, 5, 10, 15} {
			pos := ciSinusTable[(r.tick+shift)%ciWaveSineSteps]/(1000000/check) + 1
			if pos >= 0 && pos < w {
				buf[pos] = '#'
			}
		}
	}
	if advance {
		r.tick += 2
		if r.tick >= ciWaveSineSteps {
			r.tick -= ciWaveSineSteps
		}
		r.barPos += r.barMove
		if r.barPos >= w-ciBarMarkerLen-1 {
			r.barMove = -1
			r.barPos = w - ciBarMarkerLen - 1
		} else if r.barPos < 0 {
			r.barMove = 1
			r.barPos = 0
		}
	}
	return string(buf)
}

type countingReader struct {
	r      io.Reader
	onRead func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.onRead(int64(n))
	}
	return n, err
}

// useCIRenderer decides whether the line-per-frame CI renderer should be used
// instead of the TTY-oriented mpb renderer. ciMode nil enables auto-detection
// based on whether stderr is a terminal; a non-nil value overrides it.
func useCIRenderer(stderr io.Writer, ciMode *bool) bool {
	if ciMode != nil {
		return *ciMode
	}
	f, ok := stderr.(*os.File)
	return !ok || !isTerminal(f)
}

// isTerminal reports whether f is a terminal. The descriptor is read through
// SyscallConn: Fd would switch a pipe to blocking mode and drop its deadlines.
func isTerminal(f *os.File) bool {
	rc, err := f.SyscallConn()
	if err != nil {
		return false
	}
	tty := false
	_ = rc.Control(func(fd uintptr) { tty = term.IsTerminal(int(fd)) })
	return tty
}

// ProgressOptions configures ProgressBar behavior. Zero values reproduce the
// defaults FetchURL applies today for downloads.
type ProgressOptions struct {
	// Name is printed before the byte counter in mpb mode, with its control
	// characters, line breaks included, drawn as spaces. An empty string is
	// fine: the bar is then rendered without a prefix.
	Name string
	// Total is the known full size of the stream in bytes. 0 or a negative
	// value leaves the size unknown: the CI renderer shows the wave
	// indicator without percentage and ETA, and mpb an indeterminate bar.
	Total int64
	// Stderr is where the bar is drawn. Defaults to os.Stderr. A writer with
	// a Flush() error method, such as *bufio.Writer, is flushed after every
	// CI line.
	Stderr io.Writer
	// CIMode forces the line-per-frame CI renderer (true) or mpb (false).
	// nil means auto-detection via term.IsTerminal(Stderr), as in FetchURL.
	CIMode *bool
	// NoProgressBar disables rendering entirely.
	NoProgressBar bool
	// Reverse fills the bar visually right-to-left. Used for uploads so the
	// direction matches bytes "leaking" into the network. Has no effect on
	// the wave phase (when Total is unknown).
	Reverse bool
	// RefreshRate overrides the mpb redraw period only; the CI renderer
	// always refreshes at ciRefreshPeriod. <= 0 means defaultProgressRefresh.
	RefreshRate time.Duration
}

// ProgressOption configures NewProgress. A missing option keeps the default
// of the matching zero ProgressOptions field; without WithProgressElements
// the full progress line is rendered.
type ProgressOption func(*progressConfig)

type progressConfig struct {
	opts ProgressOptions
	// elements is the selected set, used only when custom is true.
	elements progressElements
	custom   bool
}

// WithProgressName sets the name printed before the bar in mpb mode.
func WithProgressName(name string) ProgressOption {
	return func(c *progressConfig) { c.opts.Name = name }
}

// WithProgressTotal sets the known full size in bytes; 0 or a negative value
// leaves the size unknown.
func WithProgressTotal(total int64) ProgressOption {
	return func(c *progressConfig) { c.opts.Total = total }
}

// WithProgressStderr sets where the bar is drawn, defaulting to os.Stderr.
func WithProgressStderr(w io.Writer) ProgressOption {
	return func(c *progressConfig) { c.opts.Stderr = w }
}

// WithProgressCIMode forces the line-per-frame CI renderer (true) or mpb
// (false) instead of auto-detection via term.IsTerminal. mpb draws nothing
// into a writer that is not a terminal.
func WithProgressCIMode(on bool) ProgressOption {
	return func(c *progressConfig) { c.opts.CIMode = &on }
}

// WithProgressNoProgressBar disables rendering entirely.
func WithProgressNoProgressBar(on bool) ProgressOption {
	return func(c *progressConfig) { c.opts.NoProgressBar = on }
}

// WithProgressReverse fills the bar visually right-to-left, as for uploads.
func WithProgressReverse(on bool) ProgressOption {
	return func(c *progressConfig) { c.opts.Reverse = on }
}

// WithProgressRefreshRate overrides the mpb redraw period; <= 0 means the
// default. The CI renderer always refreshes at its own fixed period.
func WithProgressRefreshRate(d time.Duration) ProgressOption {
	return func(c *progressConfig) { c.opts.RefreshRate = d }
}

// WithProgressElements selects the elements of the progress line. The order
// of elems and duplicates do not matter, unknown values are ignored, and no
// elements at all render nothing, like WithProgressNoProgressBar(true). When
// given several times, the last one wins.
func WithProgressElements(elems ...ProgressElement) ProgressOption {
	return func(c *progressConfig) {
		c.elements, c.custom = newProgressElements(elems), true
	}
}

func newProgressConfig(opts []ProgressOption) progressConfig {
	var c progressConfig
	for _, opt := range opts {
		opt(&c)
	}
	return c
}

// ProgressBar is a progress bar controller living on top of an arbitrary
// stream. An instance is created by NewProgress or NewProgressBar and is no
// longer used after Finish. Its methods stay safe to call after the context
// given to the constructor is canceled, and Finish then returns without
// waiting for progress that will never come.
//
// Drawing is best effort: write errors of Stderr are ignored. Stderr must not
// block, since Finish, SetTotal, the render loop and log lines printed above
// the bars of all ProgressBar instances wait for its writes. Stderr is
// written, and in CI mode flushed, from several goroutines: a Stderr shared
// with other writers must be safe for concurrent use, which a bare
// bufio.Writer is not.
type ProgressBar interface {
	// WrapReader returns an io.ReadCloser that adds the number of bytes read
	// to the bar's counter on every Read. Close closes the wrapped reader
	// too, if it implements io.Closer.
	WrapReader(io.Reader) io.ReadCloser
	// WrapWriter returns an io.WriteCloser that adds the number of bytes
	// written to the bar's counter on every Write. Unlike WrapReader,
	// Close never closes the wrapped writer, even if it implements
	// io.Closer: callers remain responsible for closing it themselves.
	WrapWriter(io.Writer) io.WriteCloser
	// AddBytes increments the counter directly. Useful when the bytes are
	// already counted by an existing pipeline. Bytes past a known size,
	// counted by any of these methods, are kept: the mpb bar shows them over
	// its size with a zero estimate.
	AddBytes(int64)
	// SetTotal updates the expected size after start (e.g. when
	// Content-Length arrives only after the bar has already been drawn).
	// Non-positive values mean the size is unknown: the CI renderer
	// switches to its unknown-size line, the mpb bar keeps its current total.
	// A different size starts the CI lines over, the 100% line included,
	// unless the final line would repeat the last one. Finish treats the mpb
	// bar by its latest positive size.
	SetTotal(int64)
	// Finish closes the bar, printing the final line (in CI mode) or
	// finishing mpb.Progress. In CI mode a final line follows only a line
	// of the same size kind, known or unknown, and only when the bytes or
	// the known size changed since; err does not change it. In mpb mode a
	// non-nil err marks the bar "[failed]" without the error text, unless mpb
	// cuts the mark off at the terminal width or has already drawn the last
	// frame after the context was canceled. A bar dropped without Finish
	// stops drawing, without a final line, only once the garbage collector
	// finds it and its wrappers unreachable.
	Finish(err error)
}

// noopProgressBar is a ProgressBar implementation that renders nothing.
type noopProgressBar struct{}

type noopWriteCloser struct {
	io.Writer
}

func (noopWriteCloser) Close() error { return nil }

func (noopProgressBar) WrapReader(r io.Reader) io.ReadCloser {
	if rc, ok := r.(io.ReadCloser); ok {
		return rc
	}
	return io.NopCloser(r)
}

func (noopProgressBar) WrapWriter(w io.Writer) io.WriteCloser {
	return noopWriteCloser{Writer: w}
}

func (noopProgressBar) AddBytes(int64) {}
func (noopProgressBar) SetTotal(int64) {}
func (noopProgressBar) Finish(error)   {}

// ciProgressBar is a ProgressBar on top of the line-per-frame ciRenderer,
// used in CI logs without a TTY.
type ciProgressBar struct {
	r *ciRenderer
	// cleanup stops r once the bar is dropped without Finish.
	cleanup runtime.Cleanup
}

type ciCountingReadCloser struct {
	io.Reader
	closer func() error
}

func (c ciCountingReadCloser) Close() error {
	if c.closer != nil {
		return c.closer()
	}
	return nil
}

type ciCountingWriteCloser struct {
	w   io.Writer
	bar *ciRenderer
	// keep holds the ProgressBar reachable while the wrapper is in use.
	keep *ciProgressBar
}

func (c *ciCountingWriteCloser) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.bar.AddBytes(int64(n))
	}
	return n, err
}

func (c *ciCountingWriteCloser) Close() error { return nil }

func (p *ciProgressBar) WrapReader(r io.Reader) io.ReadCloser {
	cr := &countingReader{r: r, onRead: func(n int64) { p.r.AddBytes(n) }}
	closer, _ := r.(io.Closer)
	return ciCountingReadCloser{Reader: cr, closer: func() error {
		if closer != nil {
			return closer.Close()
		}
		return nil
	}}
}

func (p *ciProgressBar) WrapWriter(w io.Writer) io.WriteCloser {
	return &ciCountingWriteCloser{w: w, bar: p.r, keep: p}
}

func (p *ciProgressBar) AddBytes(n int64) { p.r.AddBytes(n) }
func (p *ciProgressBar) SetTotal(n int64) { p.r.SetTotal(n) }

// Finish stops the renderer. err is ignored: unlike the mpb bar, the
// line-per-frame CI renderer has no separate visual "aborted" state to
// render, so a failed transfer looks the same as a successful one here.
func (p *ciProgressBar) Finish(error) {
	p.cleanup.Stop()
	p.r.Stop()
}

// abandonCIRenderer stops the renderer of a ciProgressBar dropped without
// Finish, in its own goroutine, since a frame may hold r.mu while it writes.
func abandonCIRenderer(r *ciRenderer) { go r.abandon() }

// mpbProgressBar is a ProgressBar on top of *mpb.Progress/*mpb.Bar, used for
// TTY output.
type mpbProgressBar struct {
	p   *mpb.Progress
	bar *mpb.Bar
	// mu guards lastIncr, the time of the previous increment (initially the
	// bar creation time) shared by AddBytes and WrapWriter.
	mu       sync.Mutex
	lastIncr time.Time
	// indeterminate records whether the size is still unknown: neither
	// opts.Total nor SetTotal has given the bar a positive size yet. Guarded
	// by mu. Every bar is built without mpb's triggerComplete, so it never
	// completes by itself; Finish completes a bar of unknown size through
	// SetTotal(-1, true) and any other one through EnableTriggerComplete.
	indeterminate bool
	// failed is read by the "[failed]" decorator. It is allocated apart from
	// the bar, since mpb keeps the decorators reachable.
	failed *atomic.Bool
	// cleanup removes the bar once it is dropped without Finish.
	cleanup runtime.Cleanup
}

// mpbReader keeps the ProgressBar reachable while its reader is in use.
type mpbReader struct {
	io.ReadCloser
	keep *mpbProgressBar
}

// Read keeps the ProgressBar reachable until the wrapped Read returns: a
// promoted Read would leave keep dead during a blocking read.
func (r mpbReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	runtime.KeepAlive(r.keep)
	return n, err
}

// mpbWriterToReader is an mpbReader that keeps the WriteTo of the mpb proxy.
type mpbWriterToReader struct {
	mpbReader
}

func (r mpbWriterToReader) WriteTo(w io.Writer) (int64, error) {
	n, err := r.ReadCloser.(io.WriterTo).WriteTo(w)
	runtime.KeepAlive(r.keep)
	return n, err
}

type mpbCountingWriteCloser struct {
	w   io.Writer
	bar *mpbProgressBar
}

func (c *mpbCountingWriteCloser) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.bar.incr(int64(n))
	}
	return n, err
}

func (c *mpbCountingWriteCloser) Close() error { return nil }

func (m *mpbProgressBar) WrapReader(r io.Reader) io.ReadCloser {
	// mpb returns nil once the bar has stopped (its context is canceled or it
	// is complete); the stream then passes through without being counted.
	if rc := m.bar.ProxyReader(r); rc != nil {
		if _, ok := rc.(io.WriterTo); ok {
			return mpbWriterToReader{mpbReader{ReadCloser: rc, keep: m}}
		}
		return mpbReader{ReadCloser: rc, keep: m}
	}
	return noopProgressBar{}.WrapReader(r)
}

func (m *mpbProgressBar) WrapWriter(w io.Writer) io.WriteCloser {
	return &mpbCountingWriteCloser{w: w, bar: m}
}

// AddBytes increments the bar counter by n bytes; n <= 0 is ignored.
func (m *mpbProgressBar) AddBytes(n int64) {
	if n <= 0 {
		return
	}
	m.incr(n)
}

// incr adds n bytes together with the time since the previous increment, so
// the EWMA speed and ETA decorators receive real samples; plain IncrBy would
// leave them at zero. The lock is held until mpb takes the sample, so
// concurrent increments reach the EWMA in the order of their intervals.
func (m *mpbProgressBar) incr(n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	dur := now.Sub(m.lastIncr)
	m.lastIncr = now
	m.bar.EwmaIncrInt64(n, dur)
}

// SetTotal updates the bar's total, ignoring non-positive values. mpb's own
// SetTotal treats a negative n as "freeze total at the current counter"
// rather than "unknown", which would lock an in-progress bar at a stale
// total (often 0, right after headers arrive and before any bytes are
// read) and make it render as falsely complete. Skipping n<=0 here keeps
// the bar's original indeterminate total instead, matching how the CI
// renderer treats a non-positive total as unknown.
func (m *mpbProgressBar) SetTotal(n int64) {
	if n > 0 {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.bar.SetTotal(n, false)
		m.indeterminate = false
	}
}

func (m *mpbProgressBar) Finish(err error) {
	m.cleanup.Stop()
	m.mu.Lock()
	indeterminate := m.indeterminate
	m.mu.Unlock()
	switch {
	case err != nil:
		m.failed.Store(true)
		m.bar.Abort(false)
	case indeterminate:
		// SetTotal(-1, true) freezes the total at whatever was actually
		// written and completes the bar, letting p.Wait() return.
		m.bar.SetTotal(-1, true)
	default:
		// EnableTriggerComplete completes a bar that has reached its size at
		// once, which makes the Abort below a no-op. Aborting (without
		// dropping the bar from output) lets p.Wait() return when current
		// never reached total. mpb ignores Abort on a completed or stopped
		// bar, so the bar state is not read here: once the context is
		// canceled, reading it races with the final render.
		m.bar.EnableTriggerComplete()
		m.bar.Abort(false)
	}
	m.p.Wait()
	removeTTYBar(m.p)
}

// abandonedBar is what the cleanup of an mpbProgressBar dropped without
// Finish needs; it must not reference the mpbProgressBar itself.
type abandonedBar struct {
	p   *mpb.Progress
	bar *mpb.Bar
}

// abandonTTYBar removes the bar of an mpbProgressBar dropped without Finish
// and stops its container, in its own goroutine, since Wait waits for the
// last frame to be written. Wait rather than Shutdown lets that frame erase
// the bar; Shutdown would stop the container with the bar still drawn.
func abandonTTYBar(a abandonedBar) {
	go func() {
		a.bar.Abort(true)
		a.p.Wait()
		removeTTYBar(a.p)
	}()
}

// NewProgressBar assembles a ProgressBar, choosing between mpb and the CI
// renderer by the same rules as FetchURL: if Stderr is a TTY and CIMode is
// unset, mpb is used; otherwise the line-per-frame CI renderer is used. The
// context stops the background render loop in both mpb and CI modes. It
// renders the full progress line; NewProgress also selects its elements.
// A canceled context never makes it panic. In mpb mode, if the context is
// already canceled when NewProgressBar is called, no mpb bar is created and
// the returned bar draws nothing; if it is canceled during the call, the
// returned bar either draws nothing or is a regular bar that may still draw
// its final line. The CI renderer may still print frames after the
// cancellation until its render loop notices it, and Finish may print the
// final line of a transfer that has already printed progress.
func NewProgressBar(ctx context.Context, opts ProgressOptions) ProgressBar {
	return newProgress(ctx, progressConfig{opts: opts})
}

// NewProgress assembles a ProgressBar like NewProgressBar, configured by
// functional options. WithProgressElements selects the elements of the line;
// an empty selection renders nothing. A canceled context is handled as by
// NewProgressBar.
func NewProgress(ctx context.Context, opts ...ProgressOption) ProgressBar {
	return newProgress(ctx, newProgressConfig(opts))
}

// mpbContainerOptions are appended to the mpb container options of every
// bar. Tests set mpb.WithAutoRefresh() here to render into non-terminal
// writers, which mpb otherwise leaves empty.
var mpbContainerOptions []mpb.ContainerOption

// mpbAddBar adds the bar to its mpb container. Tests replace it to cancel the
// context between creating the container and adding the bar.
var mpbAddBar = (*mpb.Progress).Add

// ttyBar is an mpb container drawing on w.
type ttyBar struct {
	w io.Writer
	p *mpb.Progress
}

// ttyBars lists the containers that draw, newest last, so logLine can print
// above a bar instead of through it. Outside tests only terminals get here, so
// comparing their writers with any other writer never panics.
var (
	ttyBarsMu sync.Mutex
	ttyBars   []ttyBar
)

// mpbDraws mirrors mpb, which draws on a terminal and elsewhere only with auto
// refresh, requested solely by tests through mpbContainerOptions. A line given
// to a container that never draws would be lost.
func mpbDraws(w io.Writer) bool {
	if len(mpbContainerOptions) > 0 {
		return true
	}
	f, ok := w.(*os.File)
	return ok && isTerminal(f)
}

func addTTYBar(w io.Writer, p *mpb.Progress) {
	ttyBarsMu.Lock()
	defer ttyBarsMu.Unlock()
	ttyBars = append(ttyBars, ttyBar{w: w, p: p})
}

func removeTTYBar(p *mpb.Progress) {
	ttyBarsMu.Lock()
	defer ttyBarsMu.Unlock()
	ttyBars = slices.DeleteFunc(ttyBars, func(b ttyBar) bool { return b.p == p })
}

// logLine writes a complete log line to w through its Write. While a bar draws
// on w, the newest running container prints the line above it with control
// characters replaced. A container that is done is dropped after its final
// frame, which would erase a line written before it. The registry lock is held
// only for writers a bar can draw on; write errors are ignored.
func logLine(w io.Writer, line string) {
	if !mpbDraws(w) {
		_, _ = w.Write([]byte(line))
		return
	}
	ttyBarsMu.Lock()
	defer ttyBarsMu.Unlock()
	for i := len(ttyBars) - 1; i >= 0; i-- {
		b := ttyBars[i]
		if b.w != w {
			continue
		}
		_, err := b.p.Write([]byte(sanitizeTTYLine(line)))
		if !errors.Is(err, mpb.ErrDone) {
			return
		}
		// The container stops on a canceled context or in Finish; Shutdown
		// returns once its final frame is drawn.
		b.p.Shutdown()
		ttyBars = slices.Delete(ttyBars, i, i+1)
	}
	_, _ = w.Write([]byte(line))
}

// sanitizeTTYLine turns CRLF into LF and every other control character into a
// space, keeping the line breaks of the message.
func sanitizeTTYLine(line string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ReplaceAll(line, "\r\n", "\n"))
}

// sanitizeTTYName turns every control character of a bar name, line breaks
// included, into a space, so the name stays on the line of its bar.
func sanitizeTTYName(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, name)
}

func newProgress(ctx context.Context, cfg progressConfig) ProgressBar {
	if ctx == nil {
		ctx = context.Background()
	}
	opts := cfg.opts
	elements := progressAllElements
	if cfg.custom {
		elements = cfg.elements
	}
	if opts.NoProgressBar || elements == 0 {
		return noopProgressBar{}
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	refreshRate := opts.RefreshRate
	if refreshRate <= 0 {
		refreshRate = defaultProgressRefresh
	}
	if useCIRenderer(opts.Stderr, opts.CIMode) {
		r := newCIRenderer(opts.Stderr, opts.Total, opts.Reverse)
		r.elements = elements
		r.Start(ctx)
		cp := &ciProgressBar{r: r}
		cp.cleanup = runtime.AddCleanup(cp, abandonCIRenderer, r)
		return cp
	}
	// mpb may still add a bar to a container whose context is already
	// canceled and then draw the aborted bar, so a canceled context gets a bar
	// that draws nothing. A cancellation after this check may make adding the
	// bar fail below.
	if ctx.Err() != nil {
		return noopProgressBar{}
	}
	createdAt := time.Now()
	prepend := []decor.Decorator{decor.CountersKibiByte("% .2f / % .2f")}
	appended := []decor.Decorator{
		decor.EwmaSpeed(decor.SizeB1024(0), " % .2f", 60),
		decor.Name(" "),
		clampedETA{decor.EwmaETA(decor.ET_STYLE_GO, 60)},
	}
	if cfg.custom {
		prepend, appended = mpbElementDecorators(elements, createdAt)
	}
	if opts.Name != "" {
		prepend = append(
			[]decor.Decorator{decor.Name(sanitizeTTYName(opts.Name) + " ")},
			prepend...,
		)
	}
	failed := new(atomic.Bool)
	appended = append(appended, decor.Any(func(decor.Statistics) string {
		if failed.Load() {
			return " [failed]"
		}
		return ""
	}))
	p := mpb.NewWithContext(ctx, append([]mpb.ContainerOption{
		mpb.WithOutput(opts.Stderr),
		mpb.WithRefreshRate(refreshRate),
	}, mpbContainerOptions...)...)
	// Adding the bar starts drawing, so the container is registered first and
	// no logLine call can write directly past a bar that already draws.
	if mpbDraws(opts.Stderr) {
		addTTYBar(opts.Stderr, p)
	}
	barOpts := []mpb.BarOption{
		mpb.PrependDecorators(prepend...),
		mpb.AppendDecorators(appended...),
	}
	filler := mpb.NopStyle()
	if elements.has(ProgressElementBar) {
		style := mpb.BarStyle().Rbound("|")
		if opts.Reverse {
			style = style.Reverse()
		}
		filler = style
	} else {
		barOpts = append(barOpts, mpb.BarFillerTrim())
	}
	// mpb completes a bar created with a positive total as soon as it reaches
	// it, and ignores SetTotal and Abort afterwards. The bar is created
	// without a size and given it below, so only Finish completes it: Finish
	// can still mark it "[failed]", and SetTotal can still change its size.
	bar, err := mpbAddBar(p, 0, filler.Build(), barOpts...)
	if err != nil {
		// mpb.ErrDone: the context was canceled while the bar was being added.
		// Shutdown stops the container together with its goroutines.
		p.Shutdown()
		removeTTYBar(p)
		return noopProgressBar{}
	}
	if opts.Total > 0 {
		bar.SetTotal(opts.Total, false)
	}
	m := &mpbProgressBar{
		p: p, bar: bar, indeterminate: opts.Total <= 0, lastIncr: createdAt,
		failed: failed,
	}
	m.cleanup = runtime.AddCleanup(m, abandonTTYBar, abandonedBar{p: p, bar: bar})
	return m
}

// mpbElementDecorators returns the decorators of the selected elements split
// around the bar: bytes, elapsed time and speed before it, percentage and
// ETA after it, separated by single spaces. Without the bar element all of
// them come before the empty filler.
func mpbElementDecorators(
	elements progressElements, createdAt time.Time,
) ([]decor.Decorator, []decor.Decorator) {
	var head, tail []decor.Decorator
	if elements.has(ProgressElementBytes) {
		head = append(head, decor.CountersKibiByte("% .2f / % .2f"))
	}
	if elements.has(ProgressElementElapsed) {
		head = append(head, decor.Any(func(decor.Statistics) string {
			return formatDuration(time.Since(createdAt))
		}))
	}
	if elements.has(ProgressElementSpeed) {
		head = append(head, decor.EwmaSpeed(decor.SizeB1024(0), "% .2f", 60))
	}
	if elements.has(ProgressElementPercent) {
		tail = append(tail, decor.NewPercentage("%d"))
	}
	if elements.has(ProgressElementETA) {
		tail = append(tail, clampedETA{decor.EwmaETA(decor.ET_STYLE_GO, 60)})
	}
	if !elements.has(ProgressElementBar) {
		return spacedDecorators(append(head, tail...)), nil
	}
	return spacedDecorators(head), spacedDecorators(tail)
}

// clampedETA shows a zero estimate once the bar has counted more bytes than
// its size: mpb would subtract past the size and print a negative one.
type clampedETA struct{ decor.Decorator }

func (d clampedETA) Decor(s decor.Statistics) (string, int) {
	if s.Current > s.Total {
		s.Current = s.Total
	}
	return d.Decorator.Decor(s)
}

// Unwrap lets mpb feed the EWMA samples to the wrapped decorator.
func (d clampedETA) Unwrap() decor.Decorator { return d.Decorator }

// spacedDecorators interleaves ds with single-space separators.
func spacedDecorators(ds []decor.Decorator) []decor.Decorator {
	out := make([]decor.Decorator, 0, 2*len(ds))
	for i, d := range ds {
		if i > 0 {
			out = append(out, decor.Name(" "))
		}
		out = append(out, d)
	}
	return out
}
