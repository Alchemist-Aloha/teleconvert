package tui

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

const maxLogLines = 500

var (
	handBrakeTask   = regexp.MustCompile(`(?i)Encoding:\s*task\s+(\d+)\s+of\s+(\d+).*?(\d+(?:\.\d+)?)\s*%`)
	handBrakeStatus = regexp.MustCompile(`(?i)^(?:Encoding|Scanning|Muxing):.*\d+(?:\.\d+)?\s*%`)
	plainPercent    = regexp.MustCompile(`(?i)\b(\d+(?:\.\d+)?)\s*%`)
	ffmpegDuration  = regexp.MustCompile(`Duration:\s*(\d+):(\d+):(\d+(?:\.\d+)?)`)
	ffmpegTime      = regexp.MustCompile(`(?:time|out_time)=\s*(\d+):(\d+):(\d+(?:\.\d+)?)`)
	ffmpegOutTime   = regexp.MustCompile(`out_time_(?:us|ms)=(\d+)`)
	ffmpegProgress  = regexp.MustCompile(`^(?:frame|fps|stream_\d+_\d+_q|bitrate|total_size|out_time_(?:us|ms)|out_time|dup_frames|drop_frames|speed|progress)=`)
)

// Dashboard owns all terminal output while an interactive conversion is running.
// It falls back to ordinary line output when stdout is redirected or not a terminal.
type Dashboard struct {
	mu          sync.Mutex
	interactive bool
	started     bool
	out         io.Writer
	in          *os.File
	oldState    *term.State
	stop        chan struct{}
	quit        chan struct{}
	redraw      chan struct{}
	stopOnce    sync.Once
	quitOnce    sync.Once
	closeOnce   sync.Once
	renderWG    sync.WaitGroup

	total, done, failed int
	events              []string
	workers             []*workerState
	workerByID          map[string]*workerState
	selected            int
	workerOffset        int
	lastFrame           []string
	lastWidth           int
	lastHeight          int
	outputRows          int
}

type workerState struct {
	id, node, job, status string
	progress              float64
	progressKnown         bool
	lines                 []string
	partial               string
	rawPartial            string
	duration              float64
	started               time.Time
	encodingStarted       time.Time
	finished              time.Time
	scroll                int
}

func New(in *os.File, out io.Writer) *Dashboard {
	d := &Dashboard{
		in:         in,
		out:        out,
		stop:       make(chan struct{}),
		quit:       make(chan struct{}),
		redraw:     make(chan struct{}, 1),
		workerByID: make(map[string]*workerState),
	}
	if f, ok := out.(*os.File); ok {
		d.interactive = term.IsTerminal(int(f.Fd())) && in != nil && term.IsTerminal(int(in.Fd()))
	}
	return d
}

func (d *Dashboard) requestRedraw() {
	if d.redraw == nil {
		return
	}
	select {
	case d.redraw <- struct{}{}:
	default:
	}
}

func (d *Dashboard) Start() {
	d.mu.Lock()
	if !d.interactive {
		d.mu.Unlock()
		return
	}
	if state, err := term.MakeRaw(int(d.in.Fd())); err == nil {
		d.oldState = state
		d.started = true
	} else {
		d.interactive = false
		d.mu.Unlock()
		return
	}
	fmt.Fprint(d.out, "\x1b[?1049h\x1b[?25l")
	d.mu.Unlock()
	go d.readKeys()
	d.renderWG.Add(1)
	go d.renderLoop()
}

func (d *Dashboard) Close() {
	d.closeOnce.Do(func() {
		d.stopOnce.Do(func() { close(d.stop) })
		d.renderWG.Wait()
		d.mu.Lock()
		started := d.started
		interactive := d.interactive
		oldState := d.oldState
		d.mu.Unlock()
		if !started || !interactive {
			return
		}
		d.render()
		d.mu.Lock()
		fmt.Fprint(d.out, "\x1b[?25h\x1b[?1049l")
		d.mu.Unlock()
		if oldState != nil {
			_ = term.Restore(int(d.in.Fd()), oldState)
		}
	})
}

func (d *Dashboard) Quit() <-chan struct{} { return d.quit }

func (d *Dashboard) Interactive() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.interactive
}

func (d *Dashboard) SetTotal(total int) {
	d.mu.Lock()
	d.total = total
	d.mu.Unlock()
	d.requestRedraw()
}

func (d *Dashboard) Event(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	parts := splitDisplayLines(message)
	timestamp := time.Now().Format("15:04:05") + "  "
	d.mu.Lock()
	for i, part := range parts {
		prefix := strings.Repeat(" ", len(timestamp))
		if i == 0 {
			prefix = timestamp
		}
		d.events = appendLimited(d.events, prefix+part)
	}
	if !d.interactive {
		fmt.Fprintln(d.out, message)
	}
	d.mu.Unlock()
	d.requestRedraw()
}

func (d *Dashboard) RegisterWorker(id, node string) {
	id = sanitizeUntrusted(id)
	node = sanitizeUntrusted(node)
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.workerByID[id]; ok {
		return
	}
	w := &workerState{id: id, node: node, status: "idle"}
	d.workerByID[id] = w
	d.workers = append(d.workers, w)
}

func (d *Dashboard) JobStarted(id, path string) {
	id = sanitizeUntrusted(id)
	jobName := sanitizeUntrusted(filepath.Base(path))
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.ensureWorker(id)
	w.job, w.status, w.progress = jobName, "working", 0
	w.progressKnown = false
	w.lines, w.partial, w.rawPartial, w.duration = nil, "", "", 0
	w.started, w.encodingStarted, w.finished = time.Now(), time.Time{}, time.Time{}
	w.scroll = 0
}

func (d *Dashboard) JobStage(id, stage string) {
	id = sanitizeUntrusted(id)
	stage = sanitizeUntrusted(stage)
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.ensureWorker(id)
	w.status = stage
	if stage == "encoding" && w.encodingStarted.IsZero() {
		w.encodingStarted = time.Now()
	}
}

func (d *Dashboard) JobFinished(id string, err error) {
	id = sanitizeUntrusted(id)
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.ensureWorker(id)
	if w.partial != "" {
		line := sanitizeUntrusted(strings.TrimSpace(w.partial))
		w.partial = ""
		if line != "" && !updateProgress(w, line) {
			w.lines = appendLimited(w.lines, line)
			if w.scroll > 0 {
				w.scroll = min(w.scroll+1, d.maxScroll(w))
			}
		}
	}
	if !d.interactive && w.rawPartial != "" {
		_, _ = fmt.Fprintf(d.out, "[%s] %s\n", w.id, w.rawPartial)
		w.rawPartial = ""
	}
	w.finished = time.Now()
	if err != nil {
		d.failed++
		w.status = "failed"
	} else {
		d.done++
		w.status, w.progress = "done", 100
		w.progressKnown = true
	}
}

func (d *Dashboard) WorkerWriter(id string) io.Writer {
	return &workerWriter{dashboard: d, id: sanitizeUntrusted(id)}
}

func (d *Dashboard) ensureWorker(id string) *workerState {
	if w := d.workerByID[id]; w != nil {
		return w
	}
	w := &workerState{id: id, node: id, status: "idle"}
	d.workerByID[id] = w
	d.workers = append(d.workers, w)
	return w
}

func (d *Dashboard) renderLoop() {
	defer d.renderWG.Done()
	d.render()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-d.redraw:
			d.render()
		case <-ticker.C:
			d.render()
		}
	}
}

func (d *Dashboard) readKeys() {
	buf := make([]byte, 64)
	for {
		select {
		case <-d.stop:
			return
		default:
		}
		n, err := d.in.Read(buf)
		if err != nil {
			return
		}
		d.handleKeyInput(buf[:n])
	}
}

func (d *Dashboard) handleKeyInput(data []byte) {
	if len(data) == 0 {
		return
	}
	d.mu.Lock()
	changed := false
	for i := 0; i < len(data); {
		if data[i] == '\x1b' {
			consumed, ok := d.handleEscapeSequence(data[i:])
			if ok {
				changed = true
			}
			i += consumed
			continue
		}
		switch data[i] {
		case 'q', '\x03':
			d.quitOnce.Do(func() { close(d.quit) })
		case 'j', '\t':
			d.selectDelta(1)
			changed = true
		case 'k':
			d.selectDelta(-1)
			changed = true
		case 'u':
			d.scrollSelected(max(1, d.outputRows-1))
			changed = true
		case 'd':
			d.scrollSelected(-max(1, d.outputRows-1))
			changed = true
		case 'g':
			d.scrollSelectedToStart()
			changed = true
		case 'G':
			d.scrollSelectedToEnd()
			changed = true
		default:
			if data[i] >= '1' && data[i] <= '9' {
				idx := int(data[i] - '1')
				if idx < len(d.workers) {
					d.selected = idx
					changed = true
				}
			}
		}
		i++
	}
	d.mu.Unlock()
	if changed {
		d.requestRedraw()
	}
}

func (d *Dashboard) handleEscapeSequence(seq []byte) (int, bool) {
	if len(seq) <= 1 {
		return len(seq), false
	}
	switch seq[1] {
	case '[':
		j := 2
		for j < len(seq) && seq[j] >= 0x20 && seq[j] <= 0x3f {
			j++
		}
		if j >= len(seq) {
			return len(seq), false
		}
		consumed := j + 1
		switch string(seq[:consumed]) {
		case "\x1b[B":
			d.selectDelta(1)
			return consumed, true
		case "\x1b[A", "\x1b[Z":
			d.selectDelta(-1)
			return consumed, true
		case "\x1b[5~":
			d.scrollSelected(max(1, d.outputRows-1))
			return consumed, true
		case "\x1b[6~":
			d.scrollSelected(-max(1, d.outputRows-1))
			return consumed, true
		case "\x1b[H", "\x1b[1~":
			d.scrollSelectedToStart()
			return consumed, true
		case "\x1b[F", "\x1b[4~":
			d.scrollSelectedToEnd()
			return consumed, true
		default:
			return consumed, false
		}
	case 'O':
		if len(seq) < 3 {
			return len(seq), false
		}
		switch seq[2] {
		case 'A':
			d.selectDelta(-1)
			return 3, true
		case 'B':
			d.selectDelta(1)
			return 3, true
		case 'H':
			d.scrollSelectedToStart()
			return 3, true
		case 'F':
			d.scrollSelectedToEnd()
			return 3, true
		default:
			return 3, false
		}
	default:
		if seq[1] < 0x20 {
			return 1, false
		}
		return 2, false
	}
}

func (d *Dashboard) selectedWorkerLocked() *workerState {
	if len(d.workers) == 0 {
		return nil
	}
	if d.selected < 0 {
		d.selected = 0
	} else if d.selected >= len(d.workers) {
		d.selected = len(d.workers) - 1
	}
	return d.workers[d.selected]
}

func (d *Dashboard) scrollSelected(delta int) {
	w := d.selectedWorkerLocked()
	if w == nil {
		return
	}
	w.scroll = min(max(0, w.scroll+delta), d.maxScroll(w))
}

func (d *Dashboard) scrollSelectedToStart() {
	if w := d.selectedWorkerLocked(); w != nil {
		w.scroll = d.maxScroll(w)
	}
}

func (d *Dashboard) maxScroll(w *workerState) int {
	return max(0, len(w.lines)-max(1, d.outputRows))
}

func (d *Dashboard) scrollSelectedToEnd() {
	if w := d.selectedWorkerLocked(); w != nil {
		w.scroll = 0
	}
}

func (d *Dashboard) selectDelta(delta int) {
	if len(d.workers) == 0 {
		return
	}
	d.selected = (d.selected + delta + len(d.workers)) % len(d.workers)
}

func (d *Dashboard) render() {
	if !d.Interactive() {
		return
	}
	var fd int
	if f, ok := d.out.(*os.File); ok {
		fd = int(f.Fd())
	} else if d.in != nil {
		fd = int(d.in.Fd())
	} else {
		return
	}
	width, height, err := term.GetSize(fd)
	if (err != nil || width <= 0 || height <= 0) && d.in != nil {
		width, height, err = term.GetSize(int(d.in.Fd()))
	}
	if err != nil || width < 40 || height < 14 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	frame := d.renderFrameLocked(width, height, time.Now())
	d.writeChangedRows(frame, width, height)
}

func (d *Dashboard) renderFrameLocked(width, height int, now time.Time) string {
	var b strings.Builder
	title := fmt.Sprintf("\x1b[1;36m TELECONVERT \x1b[0m  %s  %d/%d done  %d failed",
		bar(d.done+d.failed, d.total, min(24, width/4)), d.done, d.total, d.failed)
	writeRow(&b, title, width)

	// Three bordered sections consume six rows; reserve one row each for the
	// header and footer, then divide the remaining content area.
	contentRows := height - 8
	workerRows := min(max(2, len(d.workers)), max(2, contentRows/3))
	remaining := contentRows - workerRows
	eventRows := max(2, remaining/2)
	outputRows := max(2, remaining-eventRows)
	d.outputRows = outputRows

	if len(d.workers) == 0 {
		d.selected = 0
		d.workerOffset = 0
	} else {
		if d.selected < 0 {
			d.selected = 0
		} else if d.selected >= len(d.workers) {
			d.selected = len(d.workers) - 1
		}
		if d.selected < d.workerOffset {
			d.workerOffset = d.selected
		} else if d.selected >= d.workerOffset+workerRows {
			d.workerOffset = d.selected - workerRows + 1
		}
		maxOffset := max(0, len(d.workers)-workerRows)
		if d.workerOffset > maxOffset {
			d.workerOffset = maxOffset
		}
		if d.workerOffset < 0 {
			d.workerOffset = 0
		}
	}

	workerTitle := "Workers (↑/↓, j/k, tab or 1-9 to select)"
	if len(d.workers) > workerRows {
		visibleEnd := min(len(d.workers), d.workerOffset+workerRows)
		workerTitle = fmt.Sprintf("Workers [%d-%d/%d] (↑/↓, j/k, tab or 1-9 to select)", d.workerOffset+1, visibleEnd, len(d.workers))
	}
	writePanelTop(&b, workerTitle, width)
	for i := 0; i < workerRows; i++ {
		idx := d.workerOffset + i
		if idx >= len(d.workers) {
			writePanelRow(&b, "", width)
			continue
		}
		w := d.workers[idx]
		marker := " "
		if idx == d.selected {
			marker = "\x1b[7m>\x1b[0m"
		}
		barWidth := min(18, width/5)
		isActive := w.finished.IsZero() && w.status != "idle" && w.status != "failed" && w.status != "done"
		var progressBar string
		var progressText string
		timing := elapsedLabel(w, now)
		switch {
		case w.status == "idle":
			if barWidth >= 3 {
				progressBar = strings.Repeat(" ", barWidth+2)
			}
			progressText = "      "
		case w.progressKnown:
			progressBar = bar(int(w.progress), 100, barWidth)
			progressText = fmt.Sprintf("%5.1f%%", w.progress)
			if eta := etaLabel(w, now); eta != "" {
				if timing != "" {
					timing += " "
				}
				timing += "ETA " + eta
			}
		case isActive:
			progressBar = activityBar(barWidth, now)
			progressText = " --.-%"
		default:
			progressBar = bar(0, 100, barWidth)
			progressText = " --.-%"
		}
		row := fmt.Sprintf("%s %-14s %-11s %s %s  %-18s %s",
			marker, sanitizeUntrusted(w.id), sanitizeUntrusted(w.status), progressBar, progressText, timing, sanitizeUntrusted(w.job))
		writePanelRow(&b, row, width)
	}
	writePanelBottom(&b, width)

	writePanelTop(&b, "Teleconvert output", width)
	writePanelTail(&b, wrapLogLines(d.events, width-2), eventRows, width)
	writePanelBottom(&b, width)

	selectedName := "none"
	var output []string
	if len(d.workers) > 0 {
		selectedWorker := d.workers[d.selected]
		selectedWorker.scroll = min(max(0, selectedWorker.scroll), d.maxScroll(selectedWorker))
		selectedName = sanitizeUntrusted(selectedWorker.id)
		output = scrolledWindow(selectedWorker.lines, outputRows, selectedWorker.scroll)
		if selectedWorker.scroll > 0 {
			selectedName += fmt.Sprintf("  [scrollback: %d lines from live]", selectedWorker.scroll)
		} else {
			selectedName += "  [live]"
		}
	}
	writePanelTop(&b, "Encoder output — "+selectedName, width)
	writePanelTail(&b, output, outputRows, width)
	writePanelBottom(&b, width)
	writeRow(&b, "\x1b[2m PgUp/PgDn or u/d: scroll • g/G: oldest/live • q/Ctrl-C: clean shutdown\x1b[0m", width)
	return b.String()
}

// writeChangedRows avoids repainting the whole terminal for every progress
// tick. Synchronized output lets supporting terminals present a multi-row
// update atomically; terminals that do not support it safely ignore the mode.
func (d *Dashboard) writeChangedRows(frame string, width, height int) {
	frame = strings.TrimSuffix(frame, "\r\n")
	rows := strings.Split(frame, "\r\n")
	resized := width != d.lastWidth || height != d.lastHeight

	var update strings.Builder
	update.WriteString("\x1b[?2026h")
	if resized {
		update.WriteString("\x1b[2J")
		d.lastFrame = nil
	}
	for i, row := range rows {
		if i < len(d.lastFrame) && row == d.lastFrame[i] {
			continue
		}
		fmt.Fprintf(&update, "\x1b[%d;1H%s", i+1, row)
	}
	// Clear rows left behind if a resize or layout change shortened the frame.
	for i := len(rows); i < len(d.lastFrame); i++ {
		fmt.Fprintf(&update, "\x1b[%d;1H\x1b[2K", i+1)
	}
	update.WriteString("\x1b[?2026l")

	// The begin/end markers alone need not be written when nothing changed.
	if resized || len(update.String()) > len("\x1b[?2026h\x1b[?2026l") {
		fmt.Fprint(d.out, update.String())
	}
	d.lastFrame = append(d.lastFrame[:0], rows...)
	d.lastWidth, d.lastHeight = width, height
}

type workerWriter struct {
	dashboard *Dashboard
	id        string
}

func (w *workerWriter) Write(p []byte) (int, error) {
	d := w.dashboard
	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.ensureWorker(w.id)
	if !d.interactive {
		raw := state.rawPartial + strings.ReplaceAll(string(p), "\r\n", "\n")
		raw = strings.ReplaceAll(raw, "\r", "\n")
		rawParts := strings.Split(raw, "\n")
		state.rawPartial = rawParts[len(rawParts)-1]
		for _, line := range rawParts[:len(rawParts)-1] {
			if _, err := fmt.Fprintf(d.out, "[%s] %s\n", state.id, line); err != nil {
				return 0, err
			}
		}
	}
	text := state.partial + strings.ReplaceAll(string(p), "\r", "\n")
	parts := strings.Split(text, "\n")
	state.partial = parts[len(parts)-1]
	for _, line := range parts[:len(parts)-1] {
		line = sanitizeUntrusted(strings.TrimSpace(line))
		if line == "" {
			continue
		}
		if !updateProgress(state, line) {
			state.lines = appendLimited(state.lines, line)
			if state.scroll > 0 {
				state.scroll = min(state.scroll+1, d.maxScroll(state))
			}
		}
	}
	return len(p), nil
}

func scrolledWindow(lines []string, rows, scroll int) []string {
	if rows <= 0 || len(lines) == 0 {
		return nil
	}
	maxOff := max(0, len(lines)-rows)
	scroll = min(max(0, scroll), maxOff)
	end := len(lines) - scroll
	start := max(0, end-rows)
	return lines[start:end]
}

func wrapLogLines(lines []string, width int) []string {
	if width <= 0 {
		return nil
	}
	wrapped := make([]string, 0, len(lines))
	for _, line := range lines {
		parts := wrapLine(line, width)
		wrapped = append(wrapped, parts...)
	}
	return wrapped
}

func runesWidth(runes []rune) int {
	w := 0
	for _, r := range runes {
		w += runeWidth(r)
	}
	return w
}

func wrapLine(line string, width int) []string {
	if width <= 0 {
		return nil
	}
	runes := []rune(line)
	if len(runes) == 0 {
		return []string{""}
	}
	const continuationIndent = "          "
	var result []string
	first := true
	for len(runes) > 0 {
		indent := ""
		available := width
		if !first && width > len(continuationIndent)+8 {
			indent = continuationIndent
			available -= len(continuationIndent)
		}
		if runesWidth(runes) <= available {
			result = append(result, indent+string(runes))
			break
		}
		cut := 0
		w := 0
		lastSpace := -1
		for i, r := range runes {
			rw := runeWidth(r)
			if w+rw > available {
				break
			}
			w += rw
			cut = i + 1
			if r == ' ' {
				lastSpace = i
			}
		}
		if cut == 0 {
			cut = 1
		} else if lastSpace >= 0 && runesWidth(runes[:lastSpace]) >= available/2 {
			cut = lastSpace
		}
		result = append(result, indent+string(runes[:cut]))
		runes = []rune(strings.TrimLeft(string(runes[cut:]), " "))
		first = false
	}
	return result
}

// updateProgress returns true for transient encoder status lines. Callers use
// this to update the progress bar without flooding the persistent output pane.
func updateProgress(w *workerState, line string) bool {
	transient := false
	if m := handBrakeTask.FindStringSubmatch(line); len(m) == 4 {
		transient = true
		task, taskErr := strconv.Atoi(m[1])
		total, totalErr := strconv.Atoi(m[2])
		p, percentErr := strconv.ParseFloat(m[3], 64)
		if taskErr == nil && totalErr == nil && percentErr == nil && total > 0 {
			w.progress = clamp((float64(task-1) + p/100) / float64(total) * 100)
			w.progressKnown = true
		}
	} else if m := plainPercent.FindStringSubmatch(line); len(m) == 2 &&
		strings.Contains(strings.ToLower(line), "encoding") {
		transient = true
		if p, err := strconv.ParseFloat(m[1], 64); err == nil {
			w.progress = clamp(p)
			w.progressKnown = true
		}
	}
	if m := ffmpegDuration.FindStringSubmatch(line); len(m) == 4 {
		w.duration = clockSeconds(m[1], m[2], m[3])
	}
	if w.duration > 0 {
		if m := ffmpegTime.FindStringSubmatch(line); len(m) == 4 {
			transient = true
			w.progress = clamp(clockSeconds(m[1], m[2], m[3]) / w.duration * 100)
			w.progressKnown = true
		} else if m := ffmpegOutTime.FindStringSubmatch(line); len(m) == 2 {
			transient = true
			if micros, err := strconv.ParseFloat(m[1], 64); err == nil {
				w.progress = clamp((micros / 1_000_000) / w.duration * 100)
				w.progressKnown = true
			}
		}
	}
	trimmed := strings.TrimSpace(line)
	return transient || handBrakeStatus.MatchString(trimmed) || ffmpegProgress.MatchString(trimmed)
}

func elapsedLabel(w *workerState, now time.Time) string {
	start := w.started
	if !w.encodingStarted.IsZero() {
		start = w.encodingStarted
	}
	if start.IsZero() {
		return ""
	}
	end := w.finished
	if end.IsZero() {
		end = now
	}
	return "elapsed " + formatDuration(end.Sub(start))
}

func etaLabel(w *workerState, now time.Time) string {
	if !w.finished.IsZero() || w.status != "encoding" || !w.progressKnown || w.progress <= 0 || w.encodingStarted.IsZero() || w.progress >= 100 {
		return ""
	}
	elapsed := now.Sub(w.encodingStarted)
	if elapsed <= 0 {
		return ""
	}
	remaining := time.Duration(float64(elapsed) * (100 - w.progress) / w.progress)
	return formatDuration(remaining)
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	h := int(d / time.Hour)
	m := int(d%time.Hour) / int(time.Minute)
	s := int(d%time.Minute) / int(time.Second)
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

func clockSeconds(h, m, s string) float64 {
	hh, _ := strconv.ParseFloat(h, 64)
	mm, _ := strconv.ParseFloat(m, 64)
	ss, _ := strconv.ParseFloat(s, 64)
	return hh*3600 + mm*60 + ss
}

func clamp(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func appendLimited(lines []string, line string) []string {
	lines = append(lines, line)
	if len(lines) > maxLogLines {
		copy(lines, lines[len(lines)-maxLogLines:])
		lines = lines[:maxLogLines]
	}
	return lines
}

func writePanelTail(b *strings.Builder, lines []string, rows, width int) {
	start := max(0, len(lines)-rows)
	for _, line := range lines[start:] {
		writePanelRow(b, line, width)
	}
	for i := len(lines) - start; i < rows; i++ {
		writePanelRow(b, "", width)
	}
}

func writePanelTop(b *strings.Builder, title string, width int) {
	if width <= 2 {
		writeRow(b, strings.Repeat("─", max(0, width)), width)
		return
	}
	title = sanitizeUntrusted(title)
	available := max(1, width-4)
	if visibleWidth(title) > available {
		if available > 1 {
			title = truncateStyled(title, available-1) + "…"
		} else {
			title = truncateStyled(title, available)
		}
	}
	label := " " + title + " "
	writeRow(b, "┌"+label+strings.Repeat("─", max(0, width-2-visibleWidth(label)))+"┐", width)
}

func writePanelRow(b *strings.Builder, s string, width int) {
	if width <= 2 {
		writeRow(b, strings.Repeat("│", max(0, width)), width)
		return
	}
	s = sanitizeDisplayLine(s)
	innerWidth := width - 2
	if visibleWidth(s) > innerWidth {
		if innerWidth > 1 {
			s = truncateStyled(s, innerWidth-1) + "…"
		} else {
			s = truncateStyled(s, innerWidth)
		}
	}
	padding := max(0, innerWidth-visibleWidth(s))
	writeRow(b, "│"+s+strings.Repeat(" ", padding)+"│", width)
}

func writePanelBottom(b *strings.Builder, width int) {
	if width <= 2 {
		writeRow(b, strings.Repeat("─", max(0, width)), width)
		return
	}
	writeRow(b, "└"+strings.Repeat("─", width-2)+"┘", width)
}

func writeRow(b *strings.Builder, s string, width int) {
	if width <= 0 {
		b.WriteString("\x1b[K\r\n")
		return
	}
	if visibleWidth(s) > width {
		if width > 1 {
			s = truncateStyled(s, width-1) + "…"
		} else {
			s = truncateStyled(s, width)
		}
	}
	b.WriteString(s)
	b.WriteString("\x1b[K\r\n")
}

func visibleWidth(s string) int {
	w := 0
	for _, r := range stripANSI(s) {
		w += runeWidth(r)
	}
	return w
}

func runeWidth(r rune) int {
	if r == 0 || r < 0x20 || (r >= 0x7f && r <= 0x9f) {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	return (r >= 0x1100 && r <= 0x115F) ||
		r == 0x2329 || r == 0x232A ||
		(r >= 0x2E80 && r <= 0xA4CF && r != 0x303F) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE19) ||
		(r >= 0xFE30 && r <= 0xFE6F) ||
		(r >= 0xFF00 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x1F300 && r <= 0x1FAFF) ||
		(r >= 0x20000 && r <= 0x3FFFD)
}

func splitDisplayLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	parts := strings.Split(s, "\n")
	if len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 {
		return []string{""}
	}
	for i := range parts {
		parts[i] = sanitizeUntrusted(parts[i])
	}
	return parts
}

func sanitizeControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case r == '\x1b':
			return r
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return -1
		default:
			return r
		}
	}, s)
}

func sanitizeUntrusted(s string) string {
	return sanitizeControlChars(stripANSI(s))
}

func sanitizeDisplayLine(s string) string {
	if !strings.ContainsRune(s, '\x1b') && !strings.ContainsRune(s, '\u009b') {
		return sanitizeControlChars(s)
	}
	// Strip OSC/DCS wrappers first so SGR sequences embedded inside them cannot survive.
	s = ansiOSC.ReplaceAllString(s, "")
	s = ansiDCS.ReplaceAllString(s, "")
	var b strings.Builder
	last := 0
	for _, loc := range sgrSeqAnywhere.FindAllStringIndex(s, -1) {
		if loc[0] > last {
			b.WriteString(sanitizeUntrusted(s[last:loc[0]]))
		}
		b.WriteString(s[loc[0]:loc[1]])
		last = loc[1]
	}
	if last < len(s) {
		b.WriteString(sanitizeUntrusted(s[last:]))
	}
	return b.String()
}

func bar(value, total, width int) string {
	if width < 3 {
		return ""
	}
	n := 0
	if total > 0 {
		n = value * width / total
	}
	n = min(max(n, 0), width)
	return "[" + strings.Repeat("=", n) + strings.Repeat(" ", width-n) + "]"
}

func activityBar(width int, now time.Time) string {
	if width < 3 {
		return ""
	}
	const pulseWidth = 3
	inner := make([]rune, width)
	for i := range inner {
		inner[i] = ' '
	}
	span := max(1, width-pulseWidth+1)
	cycle := max(1, span*2-1)
	pos := int(now.UnixMilli()/150) % cycle
	if pos >= span {
		pos = span*2 - 2 - pos
	}
	for i := pos; i < min(width, pos+pulseWidth); i++ {
		inner[i] = '='
	}
	return "[" + string(inner) + "]"
}

var (
	ansiOSC        = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\|$)`)
	ansiDCS        = regexp.MustCompile(`\x1b[PX^_][^\x1b]*(?:\x1b\\|$)`)
	ansiCSI        = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiC1CSI      = regexp.MustCompile(`\x{009b}[0-9;?]*[ -/]*[@-~]`)
	ansiTwo        = regexp.MustCompile(`\x1b[()#%*+][ -~]`)
	ansiSingle     = regexp.MustCompile(`\x1b[0-?@-~]`)
	sgrSeq         = regexp.MustCompile(`^\x1b\[[0-9;]*m`)
	sgrSeqAnywhere = regexp.MustCompile(`\x1b\[[0-9;]*m`)
)

func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') && !strings.ContainsRune(s, '\u009b') {
		return s
	}
	s = ansiOSC.ReplaceAllString(s, "")
	s = ansiDCS.ReplaceAllString(s, "")
	s = ansiCSI.ReplaceAllString(s, "")
	s = ansiC1CSI.ReplaceAllString(s, "")
	s = ansiTwo.ReplaceAllString(s, "")
	s = ansiSingle.ReplaceAllString(s, "")
	return strings.ReplaceAll(s, "\x1b", "")
}

func truncateStyled(s string, maxCells int) string {
	if maxCells <= 0 {
		return ""
	}
	var out strings.Builder
	cells := 0
	inStyle := false
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			if loc := sgrSeq.FindStringIndex(s[i:]); loc != nil {
				seq := s[i : i+loc[1]]
				out.WriteString(seq)
				inStyle = seq != "\x1b[0m" && seq != "\x1b[m"
				i += loc[1]
				continue
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := runeWidth(r)
		if cells+rw > maxCells {
			break
		}
		out.WriteString(s[i : i+size])
		cells += rw
		i += size
	}
	if inStyle {
		out.WriteString("\x1b[0m")
	}
	return out.String()
}
