package tui

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWorkerWriterParsesHandBrakeProgress(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	w := d.WorkerWriter("node#0")
	_, _ = w.Write([]byte("Encoding: task 1 of 1, 42.37 % (12.00 fps)\r"))

	got := d.workerByID["node#0"].progress
	if math.Abs(got-42.37) > 0.001 {
		t.Fatalf("progress = %v, want 42.37", got)
	}
	if !d.workerByID["node#0"].progressKnown {
		t.Fatal("HandBrake progress should be measurable")
	}
}

func TestWorkerWriterParsesFFmpegProgress(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	w := d.WorkerWriter("node#0")
	_, _ = w.Write([]byte("Duration: 00:02:00.00, start: 0.000\n"))
	_, _ = w.Write([]byte("frame=123 time=00:00:30.00 speed=2x\r"))

	got := d.workerByID["node#0"].progress
	if math.Abs(got-25) > 0.001 {
		t.Fatalf("progress = %v, want 25", got)
	}
}

func TestHandBrakeMultiPassProgressDoesNotReset(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	w := d.WorkerWriter("node#0")
	_, _ = w.Write([]byte("Encoding: task 2 of 2, 10.00 %\r"))

	got := d.workerByID["node#0"].progress
	if math.Abs(got-55) > 0.001 {
		t.Fatalf("progress = %v, want 55", got)
	}
}

func TestFFmpegProgressAllowsWhitespaceAfterTime(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	w := d.WorkerWriter("node#0")
	_, _ = w.Write([]byte("Duration: 00:10:00.00\n"))
	_, _ = w.Write([]byte("frame=2 time= 00:02:30.00 speed=1x\r"))

	if got := d.workerByID["node#0"].progress; math.Abs(got-25) > 0.001 {
		t.Fatalf("progress = %v, want 25", got)
	}
}

func TestActivityBarMovesWhenProgressIsUnknown(t *testing.T) {
	first := activityBar(12, time.UnixMilli(0))
	second := activityBar(12, time.UnixMilli(300))
	if first == second {
		t.Fatalf("activity bar did not move: %q", first)
	}
}

func TestWorkerOutputIsSeparatedBySlot(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	_, _ = d.WorkerWriter("node#0").Write([]byte("first\n"))
	_, _ = d.WorkerWriter("node#1").Write([]byte("second\n"))

	if got := d.workerByID["node#0"].lines; len(got) != 1 || got[0] != "first" {
		t.Fatalf("node#0 lines = %#v", got)
	}
	if got := d.workerByID["node#1"].lines; len(got) != 1 || got[0] != "second" {
		t.Fatalf("node#1 lines = %#v", got)
	}
}

func TestProgressLinesDoNotFloodWorkerOutput(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	w := d.WorkerWriter("node#0")
	_, _ = w.Write([]byte("Duration: 00:02:00.00\n"))
	for i := 1; i <= 20; i++ {
		_, _ = w.Write([]byte(fmt.Sprintf("frame=%d time=00:00:%02d.00 speed=1x\r", i, i)))
	}
	_, _ = w.Write([]byte("warning: encoder diagnostic\n"))

	lines := d.workerByID["node#0"].lines
	if len(lines) != 2 {
		t.Fatalf("persistent output has %d lines, want duration and diagnostic: %#v", len(lines), lines)
	}
	if lines[1] != "warning: encoder diagnostic" {
		t.Fatalf("diagnostic line was not preserved: %#v", lines)
	}
	if !d.workerByID["node#0"].progressKnown {
		t.Fatal("filtered progress lines must still update the progress bar")
	}
}

func TestHandBrakeProgressLinesAreFiltered(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	w := d.WorkerWriter("node#0")
	_, _ = w.Write([]byte("Encoding: task 1 of 1, 12.00 %\r"))
	_, _ = w.Write([]byte("Encoding: task 1 of 1, 13.00 %\r"))
	_, _ = w.Write([]byte("libhb: useful diagnostic\n"))

	lines := d.workerByID["node#0"].lines
	if len(lines) != 1 || lines[0] != "libhb: useful diagnostic" {
		t.Fatalf("progress lines leaked into persistent output: %#v", lines)
	}
}

func TestNonInteractiveWorkerOutputIsPreserved(t *testing.T) {
	var out bytes.Buffer
	d := New(nil, &out)
	_, err := d.WorkerWriter("node#0").Write([]byte("encoder detail\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "[node#0] encoder detail\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestPanelHasClearBorderAndFixedWidth(t *testing.T) {
	var out strings.Builder
	writePanelTop(&out, "Workers", 24)
	writePanelRow(&out, "node#0", 24)
	writePanelBottom(&out, 24)

	lines := strings.Split(strings.TrimSuffix(out.String(), "\r\n"), "\r\n")
	if len(lines) != 3 {
		t.Fatalf("panel has %d lines, want 3", len(lines))
	}
	if !strings.HasPrefix(lines[0], "┌ Workers ") || !strings.HasSuffix(lines[0], "┐\x1b[K") {
		t.Fatalf("unexpected top border: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "│node#0") || !strings.Contains(lines[2], "└") {
		t.Fatalf("panel border missing: %#v", lines)
	}
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\x1b[K")
		if got := visibleWidth(line); got != 24 {
			t.Fatalf("line width = %d, want 24: %q", got, line)
		}
	}
}

func TestDifferentialRendererSkipsUnchangedRows(t *testing.T) {
	var out bytes.Buffer
	d := New(nil, &out)
	frame := "first\x1b[K\r\nsecond\x1b[K\r\n"

	d.writeChangedRows(frame, 80, 24)
	if out.Len() == 0 {
		t.Fatal("initial frame was not written")
	}
	out.Reset()
	d.writeChangedRows(frame, 80, 24)
	if out.Len() != 0 {
		t.Fatalf("unchanged frame produced %d bytes: %q", out.Len(), out.String())
	}
}

func TestDifferentialRendererWritesOnlyChangedRow(t *testing.T) {
	var out bytes.Buffer
	d := New(nil, &out)
	d.writeChangedRows("first\x1b[K\r\nsecond\x1b[K\r\n", 80, 24)
	out.Reset()

	d.writeChangedRows("first\x1b[K\r\nchanged\x1b[K\r\n", 80, 24)
	got := out.String()
	if strings.Contains(got, "first") {
		t.Fatalf("unchanged row was repainted: %q", got)
	}
	if !strings.Contains(got, "\x1b[2;1Hchanged") {
		t.Fatalf("changed second row was not addressed directly: %q", got)
	}
}

func TestEncoderOutputScrollback(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	d.outputRows = 3
	w := &workerState{lines: []string{"one", "two", "three", "four", "five"}}
	d.workers = []*workerState{w}

	d.scrollSelected(2)
	got := scrolledWindow(w.lines, d.outputRows, w.scroll)
	want := []string{"one", "two", "three"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scrolled window = %#v, want %#v", got, want)
	}
	d.scrollSelectedToEnd()
	got = scrolledWindow(w.lines, d.outputRows, w.scroll)
	want = []string{"three", "four", "five"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("live window = %#v, want %#v", got, want)
	}
}

func TestScrollbackStaysAnchoredWhenOutputArrives(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	d.outputRows = 2
	d.RegisterWorker("node#0", "node")
	w := d.workerByID["node#0"]
	w.lines = []string{"one", "two", "three", "four"}
	w.scroll = 2

	_, _ = d.WorkerWriter("node#0").Write([]byte("five\n"))
	got := scrolledWindow(w.lines, d.outputRows, w.scroll)
	if want := []string{"one", "two"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("scrollback moved after new output: got %#v, want %#v", got, want)
	}
}

func TestTeleconvertOutputWrapsLongMessages(t *testing.T) {
	lines := []string{
		"12:34:56  Done /a/very/long/source/directory/video.mp4 -> /another/long/output/video.mp4",
	}
	wrapped := wrapLogLines(lines, 36)
	if len(wrapped) < 3 {
		t.Fatalf("long event was not wrapped: %#v", wrapped)
	}
	for _, line := range wrapped {
		if visibleWidth(line) > 36 {
			t.Fatalf("wrapped event exceeds pane width: %q", line)
		}
	}
	joined := strings.ReplaceAll(strings.Join(wrapped, ""), "          ", "")
	for _, fragment := range []string{"12:34:56", "source/directory", "output/video.mp4"} {
		if !strings.Contains(joined, fragment) {
			t.Fatalf("wrapped event lost %q: %#v", fragment, wrapped)
		}
	}
}

func TestTeleconvertOutputWrapsUnbrokenPath(t *testing.T) {
	path := "/this/is/an/extremely/long/path/without/any/spaces/video-file.mp4"
	wrapped := wrapLine(path, 20)
	if len(wrapped) < 2 {
		t.Fatalf("path was not wrapped: %#v", wrapped)
	}
	for _, line := range wrapped {
		if visibleWidth(line) > 20 {
			t.Fatalf("wrapped path exceeds width: %q", line)
		}
	}
}

func TestTeleconvertMultilineEventCannotEscapePanel(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	d.Event("remote error:\rfirst line\nsecond line\x1b[31m")

	if len(d.events) != 3 {
		t.Fatalf("multiline event produced %d rows, want 3: %#v", len(d.events), d.events)
	}
	for _, event := range d.events {
		if strings.ContainsAny(event, "\r\n") {
			t.Fatalf("event retained cursor-moving character: %q", event)
		}
		if strings.Contains(event, "\x1b") {
			t.Fatalf("event retained terminal escape sequence: %q", event)
		}
	}
	if !strings.HasPrefix(d.events[1], "          ") {
		t.Fatalf("continuation row is not aligned under timestamp: %q", d.events[1])
	}
}

func TestPanelRowRemovesEmbeddedNewlines(t *testing.T) {
	var out strings.Builder
	writePanelRow(&out, "before\r\nafter", 24)
	got := strings.TrimSuffix(out.String(), "\r\n")
	if strings.Count(got, "\n") != 0 || strings.Count(got, "\r") != 0 {
		t.Fatalf("panel content moved the terminal cursor: %q", got)
	}
	if !strings.Contains(got, "beforeafter") {
		t.Fatalf("panel content was not preserved: %q", got)
	}
}

func TestWorkersPanelScrollsToKeepSelectedVisible(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	for i := 0; i < 8; i++ {
		d.RegisterWorker(fmt.Sprintf("node#%d", i), "node")
	}
	d.selected = 6

	d.mu.Lock()
	frame := d.renderFrameLocked(80, 24, time.UnixMilli(0))
	d.mu.Unlock()

	if !strings.Contains(frame, "Workers [") || !strings.Contains(frame, "/8]") {
		t.Fatalf("expected worker viewport range header, got frame:\n%s", frame)
	}
	if !strings.Contains(frame, "node#6") || !strings.Contains(frame, "\x1b[7m>\x1b[0m node#6") {
		t.Fatalf("expected selected node#6 with marker in frame:\n%s", frame)
	}
}

func TestIdleAndFailedWorkersDoNotPulseOrTickETA(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	d.RegisterWorker("idle#0", "node")
	d.RegisterWorker("fail#1", "node")
	d.RegisterWorker("fail#2", "node")
	d.RegisterWorker("dl#3", "node")

	d.workerByID["fail#1"].status = "failed"
	d.workerByID["fail#1"].finished = time.Unix(100, 0)

	d.workerByID["fail#2"].status = "failed"
	d.workerByID["fail#2"].progressKnown = true
	d.workerByID["fail#2"].progress = 40
	d.workerByID["fail#2"].encodingStarted = time.Unix(90, 0)
	d.workerByID["fail#2"].finished = time.Unix(100, 0)

	d.workerByID["dl#3"].status = "downloading"
	d.workerByID["dl#3"].progressKnown = true
	d.workerByID["dl#3"].progress = 50
	d.workerByID["dl#3"].encodingStarted = time.Unix(90, 0)

	d.mu.Lock()
	frame1 := d.renderFrameLocked(100, 24, time.UnixMilli(0))
	frame2 := d.renderFrameLocked(100, 24, time.UnixMilli(300))
	d.mu.Unlock()

	if frame1 != frame2 {
		t.Fatalf("idle/failed/downloading workers changed between ticks:\n---1---\n%s\n---2---\n%s", frame1, frame2)
	}
	for _, row := range strings.Split(strings.TrimSuffix(frame1, "\r\n"), "\r\n") {
		if strings.Contains(row, "idle#0") {
			if strings.Contains(row, "--.-%") || strings.Contains(row, "ETA") || strings.Contains(row, "=") {
				t.Fatalf("idle row should not show pulse, --.-%%, or ETA: %q", row)
			}
		}
		if strings.Contains(row, "fail#2") && strings.Contains(row, "ETA") {
			t.Fatalf("failed row should not show ETA: %q", row)
		}
		if strings.Contains(row, "dl#3") && strings.Contains(row, "ETA") {
			t.Fatalf("downloading row should not show ETA: %q", row)
		}
	}
	if eta := etaLabel(d.workerByID["fail#2"], time.Unix(200, 0)); eta != "" {
		t.Fatalf("expected empty ETA for finished/failed worker, got %q", eta)
	}
	if eta := etaLabel(d.workerByID["dl#3"], time.Unix(200, 0)); eta != "" {
		t.Fatalf("expected empty ETA for downloading worker, got %q", eta)
	}
}

func TestUntrustedEscapesAndCJKPreservePanelBorders(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	d.RegisterWorker("node#0", "node")
	d.JobStarted("node#0", "/media/测试视频文件名称很长_\x1b]0;pwn\x07\x1b[31m\x1bc\x1bM\u009b31m.mkv")
	d.Event("event \x1b]0;title\x07 \x1bc \x1bM \u009b31m 测试视频文件名称很长")
	_, _ = d.WorkerWriter("node#0").Write([]byte("log \x1b]0;x\x1b\\ \x1b[31m \u009b32m 测试日志内容很长\n"))

	const width = 60
	d.mu.Lock()
	frame := d.renderFrameLocked(width, 24, time.Unix(100, 0))
	d.mu.Unlock()

	for _, forbidden := range []string{"\x1b]", "\x1bc", "\x1bM", "\u009b", "\x1b[31m", "\x1b[32m", "\x07"} {
		if strings.Contains(frame, forbidden) {
			t.Fatalf("frame leaked escape %q:\n%s", forbidden, frame)
		}
	}
	rows := strings.Split(strings.TrimSuffix(frame, "\r\n"), "\r\n")
	for i, row := range rows {
		trimmed := strings.TrimSuffix(row, "\x1b[K")
		if strings.HasPrefix(trimmed, "│") || strings.HasPrefix(trimmed, "┌") || strings.HasPrefix(trimmed, "└") {
			if got := visibleWidth(trimmed); got != width {
				t.Fatalf("row %d cell width = %d, want %d: %q", i, got, width, trimmed)
			}
		}
	}

	var pbuf strings.Builder
	writePanelRow(&pbuf, "prefix \x1b]0;t\x07\x1bc\u009b31m 测试视频文件名称很长.mkv", 24)
	prow := strings.TrimSuffix(strings.TrimSuffix(pbuf.String(), "\r\n"), "\x1b[K")
	if visibleWidth(prow) != 24 {
		t.Fatalf("writePanelRow cell width = %d, want 24: %q", visibleWidth(prow), prow)
	}
	if strings.Contains(prow, "\x1b") || strings.Contains(prow, "\u009b") {
		t.Fatalf("writePanelRow leaked escape: %q", prow)
	}

	wrapped := wrapLine("测试视频文件名称很长无空格", 10)
	if len(wrapped) < 2 {
		t.Fatalf("expected CJK line to wrap: %#v", wrapped)
	}
	for _, wline := range wrapped {
		if visibleWidth(wline) > 10 {
			t.Fatalf("wrapped CJK line exceeds width 10 (%d): %q", visibleWidth(wline), wline)
		}
	}
}

func TestTruncateStyledPreservesSelectionHighlightAndClosesStyle(t *testing.T) {
	var out strings.Builder
	writePanelRow(&out, "\x1b[7m>\x1b[0m very long filename that must truncate", 24)
	row := strings.TrimSuffix(strings.TrimSuffix(out.String(), "\r\n"), "\x1b[K")
	if !strings.Contains(row, "\x1b[7m>\x1b[0m") {
		t.Fatalf("expected selection highlight preserved, got %q", row)
	}
	if visibleWidth(row) != 24 {
		t.Fatalf("row width = %d, want 24: %q", visibleWidth(row), row)
	}

	unclosed := truncateStyled("\x1b[36mvery long styled text", 8)
	if !strings.HasSuffix(unclosed, "\x1b[0m") {
		t.Fatalf("expected truncated styled string to reset style, got %q", unclosed)
	}
	if visibleWidth(unclosed) != 8 {
		t.Fatalf("unclosed truncated width = %d, want 8", visibleWidth(unclosed))
	}

	// Tiny widths must not panic.
	if got := truncateStyled("abc", 0); got != "" {
		t.Fatalf("expected empty for width 0, got %q", got)
	}
	var tiny strings.Builder
	writePanelRow(&tiny, "abc", 2)
	writePanelTop(&tiny, "title", 2)
	writePanelBottom(&tiny, 2)
}

func TestResizeClampsScrollbackAndFillsPane(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	d.RegisterWorker("node#0", "node")
	w := d.workerByID["node#0"]
	for i := 1; i <= 10; i++ {
		w.lines = append(w.lines, fmt.Sprintf("line-%02d", i))
	}
	d.outputRows = 2
	d.scrollSelectedToStart()
	if w.scroll != 8 {
		t.Fatalf("initial scroll = %d, want 8", w.scroll)
	}

	d.mu.Lock()
	// Height 22 -> contentRows 14 -> workerRows 2 -> remaining 12 -> eventRows 6, outputRows 6.
	frame := d.renderFrameLocked(80, 22, time.Unix(100, 0))
	d.mu.Unlock()

	if w.scroll != 4 {
		t.Fatalf("clamped scroll = %d, want 4", w.scroll)
	}
	if !strings.Contains(frame, "[scrollback: 4 lines from live]") {
		t.Fatalf("expected clamped scrollback header, got:\n%s", frame)
	}
	for i := 1; i <= 6; i++ {
		want := fmt.Sprintf("line-%02d", i)
		if !strings.Contains(frame, want) {
			t.Fatalf("expected %s to fill taller pane, got:\n%s", want, frame)
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestNonInteractiveConcurrentWritesRaceAndLinePrefixing(t *testing.T) {
	out := &syncBuffer{}
	d := New(nil, out)
	w := d.WorkerWriter("node#0")

	_, _ = w.Write([]byte("line1\nline2\n"))
	_, _ = w.Write([]byte("hel"))
	_, _ = w.Write([]byte("lo\n"))
	_, _ = w.Write([]byte("fatal err"))
	d.JobFinished("node#0", errors.New("boom"))

	got := out.String()
	for _, want := range []string{
		"[node#0] line1\n",
		"[node#0] line2\n",
		"[node#0] hello\n",
		"[node#0] fatal err\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in non-interactive output:\n%s", want, got)
		}
	}
	lines := d.workerByID["node#0"].lines
	if len(lines) == 0 || lines[len(lines)-1] != "fatal err" {
		t.Fatalf("expected partial line flushed to worker lines on finish, got %#v", lines)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ww := d.WorkerWriter(fmt.Sprintf("w#%d", id))
			for j := 0; j < 20; j++ {
				d.Event("event %d-%d", id, j)
				_, _ = ww.Write([]byte(fmt.Sprintf("out %d\n", j)))
			}
		}(i)
	}
	wg.Wait()
}

func TestHandleKeyInputBatchedAndEscapeSequences(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	d.outputRows = 3
	for i := 0; i < 5; i++ {
		d.RegisterWorker(fmt.Sprintf("node#%d", i), "node")
	}
	d.workerByID["node#2"].lines = []string{"1", "2", "3", "4", "5"}

	d.handleKeyInput([]byte("jj"))
	if d.selected != 2 {
		t.Fatalf("after jj selected = %d, want 2", d.selected)
	}

	d.handleKeyInput([]byte("\x1b[B\x1b[B"))
	if d.selected != 4 {
		t.Fatalf("after batched down arrows selected = %d, want 4", d.selected)
	}

	d.handleKeyInput([]byte("\x1bOA\x1b[Z"))
	if d.selected != 2 {
		t.Fatalf("after SS3 up + shift-tab selected = %d, want 2", d.selected)
	}

	d.handleKeyInput([]byte("\x1bOH"))
	if d.workerByID["node#2"].scroll != 2 {
		t.Fatalf("after SS3 Home scroll = %d, want 2", d.workerByID["node#2"].scroll)
	}
	d.handleKeyInput([]byte("\x1bOF"))
	if d.workerByID["node#2"].scroll != 0 {
		t.Fatalf("after SS3 End scroll = %d, want 0", d.workerByID["node#2"].scroll)
	}

	// Unknown CSI sequence before 'q' should not be treated as separate commands; 'q' should quit.
	d.handleKeyInput([]byte("\x1b[15~"))
	select {
	case <-d.Quit():
		t.Fatal("unknown CSI sequence must not trigger quit")
	default:
	}

	d.handleKeyInput([]byte("j\x03"))
	if d.selected != 3 {
		t.Fatalf("after j\\x03 selected = %d, want 3", d.selected)
	}
	select {
	case <-d.Quit():
	default:
		t.Fatal("expected Ctrl-C inside batch to close Quit channel")
	}

	d.Close()
	d.Close()
}

func TestMouseClickSelectsWorkerAndPaneFocus(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	for i := 0; i < 8; i++ {
		d.RegisterWorker(fmt.Sprintf("node#%d", i), "node")
	}

	d.mu.Lock()
	_ = d.renderFrameLocked(80, 24, time.Unix(100, 0))
	workerThirdRow := d.layout.workers.contentTop + 2
	eventsContentRow := d.layout.events.contentTop
	outputContentRow := d.layout.output.contentTop
	d.mu.Unlock()

	// Click 3rd visible worker row (index 2).
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<0;12;%dM\x1b[<0;12;%dm", workerThirdRow, workerThirdRow)))
	if d.selected != 2 {
		t.Fatalf("after worker click selected = %d, want 2", d.selected)
	}
	if d.focusedPane != paneWorkers {
		t.Fatalf("after worker click focusedPane = %v, want paneWorkers", d.focusedPane)
	}

	// Click inside Teleconvert output (Events) pane.
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<0;12;%dM\x1b[<0;12;%dm", eventsContentRow, eventsContentRow)))
	if d.focusedPane != paneEvents {
		t.Fatalf("after events click focusedPane = %v, want paneEvents", d.focusedPane)
	}

	// Click inside Encoder output pane.
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<0;12;%dM\x1b[<0;12;%dm", outputContentRow, outputContentRow)))
	if d.focusedPane != paneOutput {
		t.Fatalf("after output click focusedPane = %v, want paneOutput", d.focusedPane)
	}
}

func TestMouseWheelScrollsSectionByLocation(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	for i := 0; i < 8; i++ {
		d.RegisterWorker(fmt.Sprintf("node#%d", i), "node")
	}
	for i := 1; i <= 20; i++ {
		d.Event("event-%02d", i)
		_, _ = d.WorkerWriter("node#0").Write([]byte(fmt.Sprintf("enc-%02d\n", i)))
	}

	d.mu.Lock()
	_ = d.renderFrameLocked(80, 24, time.Unix(100, 0))
	workerRow := d.layout.workers.contentTop
	eventsRow := d.layout.events.contentTop
	outputRow := d.layout.output.contentTop
	d.mu.Unlock()

	// Wheel down over Workers scrolls viewport without moving selected, and stays pinned across renders.
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<65;15;%dM", workerRow)))
	if d.workerOffset != 1 {
		t.Fatalf("after worker wheel down offset = %d, want 1", d.workerOffset)
	}
	d.mu.Lock()
	frameAfterWorkerScroll := d.renderFrameLocked(80, 24, time.Unix(100, 0))
	workerThirdRow := d.layout.workers.contentTop + 2
	d.mu.Unlock()
	if d.workerOffset != 1 {
		t.Fatalf("workerOffset snapped back after render: got %d, want 1", d.workerOffset)
	}
	if !strings.Contains(frameAfterWorkerScroll, "node#1") {
		t.Fatalf("expected scrolled worker list to include node#1:\n%s", frameAfterWorkerScroll)
	}

	// Clicking 3rd visible worker row with offset=1 selects node#3.
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<0;15;%dM", workerThirdRow)))
	if d.selected != 3 {
		t.Fatalf("clicked worker at offset=1 row 3: selected = %d, want 3", d.selected)
	}
	// Reset selection to node#0 for encoder output test.
	d.handleKeyInput([]byte("1"))

	// Wheel up over Teleconvert output (Events) pane scrolls Events independently.
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<64;15;%dM", eventsRow)))
	if d.eventScroll != mouseScrollStep {
		t.Fatalf("after events wheel up eventScroll = %d, want %d", d.eventScroll, mouseScrollStep)
	}
	if d.workerByID["node#0"].scroll != 0 {
		t.Fatalf("events wheel modified encoder scroll: %d", d.workerByID["node#0"].scroll)
	}

	// Anchored events scrollback stays anchored when a new event arrives.
	prevTopEvent := ""
	d.mu.Lock()
	wrapped := d.wrappedEventsLocked()
	prevWindow := scrolledWindow(wrapped, d.eventRows, d.eventScroll)
	if len(prevWindow) > 0 {
		prevTopEvent = prevWindow[0]
	}
	d.mu.Unlock()

	d.Event("event-new")
	d.mu.Lock()
	afterWindow := scrolledWindow(d.wrappedEventsLocked(), d.eventRows, d.eventScroll)
	eventsFrame := d.renderFrameLocked(80, 24, time.Unix(100, 0))
	d.mu.Unlock()
	if len(afterWindow) == 0 || afterWindow[0] != prevTopEvent {
		t.Fatalf("events scrollback shifted after new event: got %#v, want top %q", afterWindow, prevTopEvent)
	}
	if !strings.Contains(eventsFrame, "Teleconvert output  [scrollback:") {
		t.Fatalf("expected scrollback header for Events pane:\n%s", eventsFrame)
	}

	// Click Events pane to focus, then keyboard g/G navigates Events scrollback.
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<0;15;%dM", eventsRow)))
	d.handleKeyInput([]byte("G"))
	if d.eventScroll != 0 {
		t.Fatalf("after G on focused Events pane eventScroll = %d, want 0", d.eventScroll)
	}
	d.handleKeyInput([]byte("g"))
	if d.eventScroll == 0 {
		t.Fatal("expected g on focused Events pane to jump to oldest event")
	}

	// Wheel up over Encoder output pane scrolls encoder output independently.
	prevEventScroll := d.eventScroll
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<64;15;%dM", outputRow)))
	if d.workerByID["node#0"].scroll != mouseScrollStep {
		t.Fatalf("after output wheel up encoder scroll = %d, want %d", d.workerByID["node#0"].scroll, mouseScrollStep)
	}
	if d.eventScroll != prevEventScroll {
		t.Fatalf("output wheel altered eventScroll: got %d, want %d", d.eventScroll, prevEventScroll)
	}
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<65;15;%dM", outputRow)))
	if d.workerByID["node#0"].scroll != 0 {
		t.Fatalf("after output wheel down encoder scroll = %d, want 0", d.workerByID["node#0"].scroll)
	}
}

func TestLegacyX10MouseSequenceConsumesPayloadWithoutLeakingKeys(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	for i := 0; i < 4; i++ {
		d.RegisterWorker(fmt.Sprintf("node#%d", i), "node")
	}
	d.mu.Lock()
	_ = d.renderFrameLocked(100, 24, time.Unix(100, 0))
	workerSecondRow := d.layout.workers.contentTop + 1
	d.mu.Unlock()

	// Column 81 encodes as 32+81 = 113 ('q'); must NOT quit when part of X10 mouse sequence.
	seq := []byte{0x1b, '[', 'M', 32, 32 + 81, byte(32 + workerSecondRow)}
	d.handleKeyInput(seq)

	select {
	case <-d.Quit():
		t.Fatal("X10 mouse payload byte 'q' must not trigger quit")
	default:
	}
	if d.selected != 1 {
		t.Fatalf("X10 click on 2nd worker selected = %d, want 1", d.selected)
	}
}

func TestRetryActionButtonClickAndKeyShortcut(t *testing.T) {
	d := New(nil, &bytes.Buffer{})
	d.RegisterWorker("node#0", "node")

	d.mu.Lock()
	_ = d.renderFrameLocked(80, 24, time.Unix(100, 0))
	inactiveBtn := d.layout.retryButton
	d.mu.Unlock()

	if inactiveBtn.active {
		t.Fatal("retry button should be inactive when failed == 0")
	}
	d.handleKeyInput([]byte("r"))
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<0;%d;%dM", inactiveBtn.colStart, inactiveBtn.row)))
	select {
	case <-d.Retry():
		t.Fatal("retry must not fire when failed == 0")
	default:
	}

	d.JobStarted("node#0", "/media/fail.mp4")
	d.JobFinished("node#0", errors.New("boom"))

	d.mu.Lock()
	narrowFrame := d.renderFrameLocked(40, 14, time.Unix(100, 0))
	if !d.layout.retryButton.active {
		d.mu.Unlock()
		t.Fatalf("expected active retry button at 40x14:\n%s", narrowFrame)
	}
	wideFrame := d.renderFrameLocked(80, 24, time.Unix(100, 0))
	btn := d.layout.retryButton
	d.mu.Unlock()

	if !strings.Contains(wideFrame, "[r] Retry failed (1)") {
		t.Fatalf("expected active retry button label in header:\n%s", wideFrame)
	}
	if !btn.active || btn.row != 1 {
		t.Fatalf("unexpected retry button region: %+v", btn)
	}

	// Clicking the header button triggers Retry().
	d.handleKeyInput([]byte(fmt.Sprintf("\x1b[<0;%d;%dM", btn.colStart, btn.row)))
	select {
	case <-d.Retry():
	default:
		t.Fatal("expected click on retry button to emit retry signal")
	}

	// Pressing 'r' also triggers Retry().
	d.handleKeyInput([]byte("r"))
	select {
	case <-d.Retry():
	default:
		t.Fatal("expected 'r' shortcut to emit retry signal")
	}

	// Marking retried job as queued clears the active failed count.
	d.RetryQueued(1)
	d.mu.Lock()
	_ = d.renderFrameLocked(80, 24, time.Unix(100, 0))
	afterBtn := d.layout.retryButton
	d.mu.Unlock()
	if afterBtn.active || d.failed != 0 {
		t.Fatalf("expected failed count cleared and button inactive after RetryQueued; failed=%d btn=%+v", d.failed, afterBtn)
	}
}
