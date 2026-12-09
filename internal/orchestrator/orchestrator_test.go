package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"text/template"
	"time"

	"teleconvert/internal/config"
	"teleconvert/internal/discovery"
	"teleconvert/internal/ledger"
	"teleconvert/internal/worker"
)

func TestRenderCommand(t *testing.T) {
	tests := []struct {
		tpl    string
		input  string
		output string
		want   string
	}{
		{
			"ffmpeg -i {{.Input}} -o {{.Output}}",
			"/input/video.mp4",
			"/output/video.mp4",
			"ffmpeg -i '/input/video.mp4' -o '/output/video.mp4'",
		},
		{
			"HandBrakeCLI -i {{.Input}} -o {{.Output}} --preset 'High Profile'",
			"/input/video.mp4",
			"/output/video.mp4",
			"HandBrakeCLI -i '/input/video.mp4' -o '/output/video.mp4' --preset 'High Profile'",
		},
	}

	for _, tt := range tests {
		got, err := renderCommand(tt.tpl, tt.input, tt.output)
		if err != nil {
			t.Fatalf("render command: %v", err)
		}
		if got != tt.want {
			t.Errorf("renderCommand got %q, want %q", got, tt.want)
		}
	}
}

func TestRenderCommandInvalidTemplate(t *testing.T) {
	_, err := renderCommand("{{.Invalid}}", "/input", "/output")
	if err == nil {
		t.Error("expected error for invalid template syntax")
	}
}

func TestOrchestratorSlotStress(t *testing.T) {
	tmpdir := t.TempDir()

	// Create some input files
	inputDir := filepath.Join(tmpdir, "input")
	os.MkdirAll(inputDir, 0755)
	for i := 0; i < 100; i++ {
		os.WriteFile(filepath.Join(inputDir, fmt.Sprintf("file%d.mp4", i)), []byte("data"), 0644)
	}

	configPath := filepath.Join(tmpdir, "config.yaml")
	content := `nodes:
  - name: "worker1"
    address: "localhost"
    command: "ffmpeg -i {{.Input}} {{.Output}}"
    max_concurrent: 2
    tmp_dir: "/tmp"
`
	os.WriteFile(configPath, []byte(content), 0644)

	mw := &mockWorker{
		node: config.Node{Name: "worker1", MaxConcurrent: 2, TmpDir: "/tmp"},
		md5Func: func(ctx context.Context, path string) (string, error) {
			return fileMD5(path)
		},
	}

	o := New(Options{
		ConfigPath:    configPath,
		InputPath:     inputDir,
		PollInterval:  10 * time.Millisecond,
		ContinueOnErr: true,
		Verbose:       true,
	})
	o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
		return mw
	}

	// We need to mock signal notify to avoid hanging
	o.sigNotify = func(c chan<- os.Signal, sig ...os.Signal) {}

	err := o.Run(context.Background())
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	// Wait a bit for filesystem to catch up
	time.Sleep(200 * time.Millisecond)

	// Verify all jobs are done in ledger
	ld, _ := ledger.New(inputDir)
	snap := ld.Snapshot()
	t.Logf("Discovered %d jobs in ledger", len(snap.Jobs))
	if len(snap.Jobs) != 100 {
		t.Errorf("expected 100 jobs in ledger, got %d", len(snap.Jobs))
	}
	statusPath := filepath.Join(inputDir, ".teleconvert_status.json")
	if _, err := os.Stat(statusPath); err != nil {
		t.Errorf("expected ledger in source folder at %s: %v", statusPath, err)
	}
	convertedStatusPath := filepath.Join(inputDir, "converted", ".teleconvert_status.json")
	if _, err := os.Stat(convertedStatusPath); !os.IsNotExist(err) {
		t.Errorf("ledger must not be stored in converted folder: %s", convertedStatusPath)
	}
	for path, entry := range snap.Jobs {
		if entry.Status != ledger.StatusDone {
			t.Errorf("job %s expected done, got %s (Error: %q)", path, entry.Status, entry.LastError)
		}
	}

	if t.Failed() {
		b, _ := os.ReadFile(statusPath)
		t.Logf("Raw Ledger file: %s", string(b))
	}
}

func TestJobIDFromPath(t *testing.T) {
	first := jobIDFromPath("/path/to/video.mp4")
	second := jobIDFromPath("/other/path/to/video.mp4")
	if first == second {
		t.Fatal("different paths must produce different job IDs")
	}
	for _, id := range []string{first, second} {
		if len(id) != len("teleconvert-")+32 || !strings.HasPrefix(id, "teleconvert-") {
			t.Errorf("expected short stable hashed job ID, got %q", id)
		}
	}
}

func TestRenderCommandShellQuotesSpecialCharacters(t *testing.T) {
	got, err := renderCommand(
		"ffmpeg -i {{.Input}} {{.Output}}",
		"/tmp/a file's $(touch BAD).mp4",
		"/tmp/out file.mkv",
	)
	if err != nil {
		t.Fatal(err)
	}
	want := "ffmpeg -i '/tmp/a file'\"'\"'s $(touch BAD).mp4' '/tmp/out file.mkv'"
	if got != want {
		t.Errorf("renderCommand got %q, want %q", got, want)
	}
}

func TestRemoteJobPathsPreserveSafeExtensions(t *testing.T) {
	job := discovery.Job{
		InputPath:  "/media/a very long 'name' [1080p].MP4",
		OutputPath: "/media/converted/a very long 'name' [1080p].mkv",
	}
	input, output := remoteJobPaths("/tmp/worker files", job)
	if !strings.HasSuffix(input, ".input.mp4") {
		t.Errorf("input extension not preserved: %s", input)
	}
	if !strings.HasSuffix(output, ".output.mkv") {
		t.Errorf("output extension not preserved: %s", output)
	}
	if len(filepath.Base(input)) > 80 || len(filepath.Base(output)) > 80 {
		t.Errorf("remote names should remain short: %s, %s", input, output)
	}
}

func TestPrefixWriter(t *testing.T) {
	tmpdir := t.TempDir()
	logFile := filepath.Join(tmpdir, "test.log")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	pw := &prefixWriter{prefix: "[worker1] ", out: f}
	n, err := pw.Write([]byte("line 1\nline 2\n"))
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if n != 14 {
		t.Errorf("expected write count 14, got %d", n)
	}

	f.Close()
	b, _ := os.ReadFile(logFile)
	content := string(b)
	if !strings.Contains(content, "[worker1]") {
		t.Errorf("prefix not found in output: %q", content)
	}
	if !strings.Contains(content, "line 1") {
		t.Errorf("line 1 not found in output: %q", content)
	}
}

func TestPrefixWriterEmptyLines(t *testing.T) {
	tmpdir := t.TempDir()
	logFile := filepath.Join(tmpdir, "test.log")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	pw := &prefixWriter{prefix: "[w] ", out: f}
	pw.Write([]byte("line 1\n\n"))
	f.Close()

	b, _ := os.ReadFile(logFile)
	content := string(b)
	lines := strings.Split(strings.TrimSpace(content), "\n")
	if len(lines) != 2 {
		t.Errorf("expected 2 lines with content, got %d: %q", len(lines), content)
	}
}

func TestTemplateExecutionEdgeCases(t *testing.T) {
	tests := []struct {
		tpl    string
		input  string
		output string
		valid  bool
	}{
		{"{{.Input}} {{.Output}}", "/in", "/out", true},
		{"{{.Input}}", "/in", "/out", true},
		{"{{.Output}}", "/in", "/out", true},
		{"{{.Invalid}}", "/in", "/out", false},
		{"{{.Input | upper}}", "/in", "/out", false},
	}

	for _, tt := range tests {
		_, err := renderCommand(tt.tpl, tt.input, tt.output)
		if tt.valid && err != nil {
			t.Errorf("expected valid template %q, got error: %v", tt.tpl, err)
		}
		if !tt.valid && err == nil {
			t.Errorf("expected invalid template %q to error", tt.tpl)
		}
	}
}

func TestConfigNodeValidation(t *testing.T) {
	tests := []struct {
		name string
		node config.Node
		want error
	}{
		{
			"valid command",
			config.Node{
				Name:    "test",
				Address: "localhost",
				Command: "ffmpeg -i {{.Input}} {{.Output}}",
			},
			nil,
		},
	}

	for _, tt := range tests {
		cfg := &config.Config{Nodes: []config.Node{tt.node}}
		err := cfg.Validate()
		if tt.want == nil && err != nil {
			t.Errorf("test %s: expected no error, got %v", tt.name, err)
		}
	}
}

func TestWorkerNodeConstruction(t *testing.T) {
	node := config.Node{
		Name:          "worker1",
		Address:       "192.168.1.1:22",
		User:          "testuser",
		SSHKey:        "~/.ssh/id_rsa",
		MaxConcurrent: 2,
		Command:       "ffmpeg -i {{.Input}} {{.Output}}",
		TmpDir:        "/tmp/teleconvert",
	}

	if node.Name != "worker1" {
		t.Errorf("node name mismatch")
	}
	if node.MaxConcurrent != 2 {
		t.Errorf("max concurrent mismatch")
	}
}

func TestTemplateDataStructure(t *testing.T) {
	data := struct {
		Input  string
		Output string
	}{
		Input:  "/input/file.mp4",
		Output: "/output/file.mp4",
	}

	tpl := template.Must(template.New("test").Parse("{{.Input}} -> {{.Output}}"))
	var buf strings.Builder
	tpl.Execute(&buf, data)

	expected := "/input/file.mp4 -> /output/file.mp4"
	if buf.String() != expected {
		t.Errorf("template execution failed: got %q, want %q", buf.String(), expected)
	}
}

func TestJobIDFromPathSpecialChars(t *testing.T) {
	tests := []struct {
		input string
	}{
		{"/path/with spaces/video.mp4"},
		{"/path/with-dashes/video.mp4"},
		{"/path/with_underscores/video.mp4"},
		{"/path/with.dots/video.mp4"},
	}

	for _, tt := range tests {
		id := jobIDFromPath(tt.input)
		if id == "" {
			t.Errorf("jobIDFromPath(%q) returned empty string", tt.input)
		}
		if strings.Contains(id, "/") {
			t.Errorf("jobIDFromPath should remove forward slashes, got %q", id)
		}
	}
}

func TestOptionsDefaults(t *testing.T) {
	opts := Options{
		InputPath: "/path/to/input",
	}

	if opts.OutputExt != "" && opts.OutputExt != ".mp4" {
		t.Errorf("output ext should default or be empty")
	}
	if opts.PollInterval != 0 && opts.PollInterval.Seconds() != 2 {
		t.Errorf("poll interval should default to 2s")
	}
}

func TestOrchestratorNew(t *testing.T) {
	opts := Options{
		InputPath:    "/path/to/input",
		PollInterval: 0,
	}

	orch := New(opts)
	if orch.opts.PollInterval.Seconds() != 2 {
		t.Errorf("expected poll interval default to 2s, got %v", orch.opts.PollInterval)
	}
}

type mockWorker struct {
	worker.Worker
	node         config.Node
	signalCalled chan int
	md5Func      func(ctx context.Context, path string) (string, error)
	uploadFunc   func(ctx context.Context, local, remote string) (string, error)
	removeFunc   func(ctx context.Context, paths ...string) error
	startFunc    func(ctx context.Context, command, pidFile, exitFile, stderrLog string) (int, error)
}

func (m *mockWorker) Node() config.Node                                           { return m.node }
func (m *mockWorker) Heartbeat(ctx context.Context) error                         { return nil }
func (m *mockWorker) CheckCommand(ctx context.Context, cmd string) error          { return nil }
func (m *mockWorker) EnsureDir(ctx context.Context, dir string) error             { return nil }
func (m *mockWorker) ReadPID(ctx context.Context, pidFile string) (int, error)    { return 1, nil }
func (m *mockWorker) IsProcessRunning(ctx context.Context, pid int) (bool, error) { return false, nil }
func (m *mockWorker) StartCommand(ctx context.Context, command, pidFile, exitFile, stderrLog string) (int, error) {
	if m.startFunc != nil {
		return m.startFunc(ctx, command, pidFile, exitFile, stderrLog)
	}
	return 1, nil
}
func (m *mockWorker) WaitForExit(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error) {
	return 0, nil
}
func (m *mockWorker) FileExistsNonZero(ctx context.Context, path string) (bool, error) {
	return true, nil
}
func (m *mockWorker) Download(ctx context.Context, remote, local string) error {
	return os.WriteFile(local, []byte("output"), 0644)
}
func (m *mockWorker) Remove(ctx context.Context, paths ...string) error {
	if m.removeFunc != nil {
		return m.removeFunc(ctx, paths...)
	}
	return nil
}
func (m *mockWorker) SignalTERM(ctx context.Context, pid int) error {
	if m.signalCalled != nil {
		m.signalCalled <- pid
	}
	return nil
}
func (m *mockWorker) UploadAtomic(ctx context.Context, local, remote string) (string, error) {
	if m.uploadFunc != nil {
		return m.uploadFunc(ctx, local, remote)
	}
	data, err := os.ReadFile(local)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(remote, data, 0644); err != nil {
		return "", err
	}
	return remote + ".part", nil
}
func (m *mockWorker) MD5(ctx context.Context, path string) (string, error) {
	if m.md5Func != nil {
		return m.md5Func(ctx, path)
	}
	return "", nil
}

func TestBuildSlotsLocalOnlySkipsRemoteNodes(t *testing.T) {
	cfg := &config.Config{
		Nodes: []config.Node{
			{Name: "local-node", Address: "localhost", Command: "ffmpeg -i {{.Input}} {{.Output}}", MaxConcurrent: 1, TmpDir: "/tmp"},
			{Name: "remote-node", Address: "192.168.1.100:22", User: "user", SSHKey: "/key", Command: "ffmpeg -i {{.Input}} {{.Output}}", MaxConcurrent: 1, TmpDir: "/tmp"},
		},
	}

	o := New(Options{LocalOnly: true})
	o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
		return &mockWorker{node: node}
	}

	slots, err := o.buildSlots(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildSlots: %v", err)
	}
	if len(slots) != 1 {
		t.Fatalf("expected 1 slot with --local, got %d", len(slots))
	}
	if slots[0].name != "local-node#0" {
		t.Errorf("expected local-node#0 slot, got %q", slots[0].name)
	}
}

func TestOrchestratorMD5Mismatch(t *testing.T) {
	tmpdir := t.TempDir()
	inputPath := filepath.Join(tmpdir, "test.mp4")
	os.WriteFile(inputPath, []byte("video data"), 0644)

	mw := &mockWorker{
		node: config.Node{Name: "worker1", TmpDir: "/tmp"},
		md5Func: func(ctx context.Context, path string) (string, error) {
			return "wrong-md5", nil
		},
	}

	o := New(Options{})
	o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
		return mw
	}

	ld, _ := ledger.New(tmpdir)
	job := discovery.Job{InputPath: inputPath, OutputPath: inputPath + ".out"}

	active := make(map[string]activeProc)
	var activeMu sync.Mutex

	err := o.executeJob(context.Background(), job, slot{w: mw, node: mw.node}, ld, &activeMu, active)
	if err == nil {
		t.Fatal("expected error for MD5 mismatch")
	}
	if !strings.Contains(err.Error(), "md5 mismatch") {
		t.Errorf("expected error to contain 'md5 mismatch', got %v", err)
	}

	entry, _ := ld.Get(inputPath)
	if !strings.Contains(entry.LastError, "md5 mismatch") {
		t.Errorf("expected ledger to record md5 mismatch, got %q", entry.LastError)
	}
}

func TestOrchestratorSuccessfulJobCleansTemporaryFiles(t *testing.T) {
	tmpdir := t.TempDir()
	inputPath := filepath.Join(tmpdir, "test.mp4")
	outputPath := filepath.Join(tmpdir, "converted", "test.mkv")
	remoteDir := filepath.Join(tmpdir, "remote")
	for _, dir := range []string{filepath.Dir(outputPath), remoteDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(inputPath, []byte("video data"), 0o644); err != nil {
		t.Fatal(err)
	}

	var removed []string
	mw := &mockWorker{
		node: config.Node{Name: "worker1", TmpDir: remoteDir, Command: "ffmpeg {{.Input}} {{.Output}}"},
		md5Func: func(ctx context.Context, path string) (string, error) {
			return fileMD5(path)
		},
		removeFunc: func(ctx context.Context, paths ...string) error {
			removed = append(removed, paths...)
			return nil
		},
	}
	o := New(Options{})
	ld, _ := ledger.New(tmpdir)
	job := discovery.Job{InputPath: inputPath, OutputPath: outputPath}
	sl := slot{
		w:         mw,
		node:      mw.node,
		pidFile:   filepath.Join(remoteDir, "job.pid"),
		exitFile:  filepath.Join(remoteDir, "job.exit"),
		stderrLog: filepath.Join(remoteDir, "job.log"),
	}
	active := make(map[string]activeProc)
	var activeMu sync.Mutex

	if err := o.executeJob(context.Background(), job, sl, ld, &activeMu, active); err != nil {
		t.Fatalf("execute job: %v", err)
	}

	remoteInput, remoteOutput := remoteJobPaths(remoteDir, job)
	expectedRemoved := []string{
		remoteInput + ".part",
		remoteInput,
		remoteOutput,
		sl.pidFile,
		sl.exitFile,
		sl.stderrLog,
	}
	for _, expected := range expectedRemoved {
		if !containsString(removed, expected) {
			t.Errorf("expected temporary file %s to be removed; got %v", expected, removed)
		}
	}
	if _, err := os.Stat(outputPath + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("local temporary output was not removed: %s.tmp", outputPath)
	}
}

func TestLocalEncoderUsesSourceFileWithoutStagingCopy(t *testing.T) {
	tmpdir := t.TempDir()
	inputPath := filepath.Join(tmpdir, "source media's file.mp4")
	outputPath := filepath.Join(tmpdir, "converted", "source media's file.mkv")
	workerTmp := filepath.Join(tmpdir, "worker-tmp")
	for _, dir := range []string{filepath.Dir(outputPath), workerTmp} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(inputPath, []byte("video data"), 0o644); err != nil {
		t.Fatal(err)
	}

	uploadCalls := 0
	md5Calls := 0
	var command string
	var removed []string
	mw := &mockWorker{
		node: config.Node{
			Name:    "local-encoder",
			Address: "localhost",
			TmpDir:  workerTmp,
			Command: "ffmpeg -i {{.Input}} {{.Output}}",
		},
		uploadFunc: func(ctx context.Context, local, remote string) (string, error) {
			uploadCalls++
			return "", errors.New("local input must not be uploaded")
		},
		md5Func: func(ctx context.Context, path string) (string, error) {
			md5Calls++
			return "", errors.New("local input must not be checksummed as a transfer")
		},
		startFunc: func(ctx context.Context, cmd, pidFile, exitFile, stderrLog string) (int, error) {
			command = cmd
			return 1, nil
		},
		removeFunc: func(ctx context.Context, paths ...string) error {
			removed = append(removed, paths...)
			return nil
		},
	}
	o := New(Options{})
	ld, _ := ledger.New(tmpdir)
	job := discovery.Job{InputPath: inputPath, OutputPath: outputPath}
	sl := slot{
		w:         mw,
		node:      mw.node,
		pidFile:   filepath.Join(workerTmp, "job.pid"),
		exitFile:  filepath.Join(workerTmp, "job.exit"),
		stderrLog: filepath.Join(workerTmp, "job.log"),
	}
	active := make(map[string]activeProc)
	var activeMu sync.Mutex

	if err := o.executeJob(context.Background(), job, sl, ld, &activeMu, active); err != nil {
		t.Fatalf("execute local job: %v", err)
	}
	if uploadCalls != 0 {
		t.Errorf("local worker staged the source %d times", uploadCalls)
	}
	if md5Calls != 0 {
		t.Errorf("local worker performed %d transfer checksums", md5Calls)
	}
	if !strings.Contains(command, shellQuote(inputPath)) {
		t.Errorf("local command does not use source path directly: %s", command)
	}
	_, expectedTmpOutput := remoteJobPaths(workerTmp, job)
	if !strings.Contains(command, shellQuote(expectedTmpOutput)) {
		t.Errorf("local command does not write to worker tmp directory: %s", command)
	}
	if containsString(removed, inputPath) {
		t.Errorf("source path must never be included in temporary cleanup: %v", removed)
	}
	if !containsString(removed, expectedTmpOutput) {
		t.Errorf("temporary encoder output was not cleaned: %v", removed)
	}
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func TestOrchestratorInterrupt(t *testing.T) {
	active := make(map[string]activeProc)
	var activeMu sync.Mutex
	sigCalled := make(chan int, 1)
	mw := &mockWorker{
		node:         config.Node{Name: "mockNode"},
		signalCalled: sigCalled,
	}

	active["test.mp4"] = activeProc{
		job: discovery.Job{InputPath: "test.mp4"},
		sl:  slot{w: mw},
		pid: 1234,
	}

	o := New(Options{})
	tmp := t.TempDir()
	ld, _ := ledger.New(tmp)

	o.cleanKill(context.Background(), ld, &activeMu, active)

	select {
	case pid := <-sigCalled:
		if pid != 1234 {
			t.Errorf("expected signal to pid 1234, got %d", pid)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for SignalTERM")
	}

	entry, ok := ld.Get("test.mp4")
	if !ok {
		t.Fatal("ledger entry not found")
	}
	if entry.Status != ledger.StatusPending || !strings.Contains(entry.LastError, "interrupted") {
		t.Errorf("expected status pending with interrupted message, got %s: %s", entry.Status, entry.LastError)
	}
}

func TestOrchestratorInterruptRecoversPIDFromFile(t *testing.T) {
	active := make(map[string]activeProc)
	var activeMu sync.Mutex
	sigCalled := make(chan int, 1)
	mw := &mockWorker{
		node:         config.Node{Name: "mockNode"},
		signalCalled: sigCalled,
	}

	active["test.mp4"] = activeProc{
		job: discovery.Job{InputPath: "test.mp4"},
		sl:  slot{w: mw, pidFile: "/tmp/teleconvert.pid"},
	}

	o := New(Options{})
	ld, _ := ledger.New(t.TempDir())
	o.cleanKill(context.Background(), ld, &activeMu, active)

	select {
	case pid := <-sigCalled:
		if pid != 1 {
			t.Errorf("expected recovered pid 1, got %d", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SignalTERM")
	}
}

type flexWorker struct {
	node          config.Node
	heartbeatFunc func(ctx context.Context) error
	checkCmdFunc  func(ctx context.Context, cmd string) error
	uploadFunc    func(ctx context.Context, local, remote string) (string, error)
	md5Func       func(ctx context.Context, path string) (string, error)
	startFunc     func(ctx context.Context, command, pidFile, exitFile, stderrLog string) (int, error)
	waitFunc      func(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error)
	readPIDFunc   func(ctx context.Context, pidFile string) (int, error)
	removeFunc    func(ctx context.Context, paths ...string) error
	signalFunc    func(ctx context.Context, pid int) error
}

func (f *flexWorker) Node() config.Node { return f.node }
func (f *flexWorker) Heartbeat(ctx context.Context) error {
	if f.heartbeatFunc != nil {
		return f.heartbeatFunc(ctx)
	}
	return nil
}
func (f *flexWorker) CheckCommand(ctx context.Context, cmd string) error {
	if f.checkCmdFunc != nil {
		return f.checkCmdFunc(ctx, cmd)
	}
	return nil
}
func (f *flexWorker) EnsureDir(ctx context.Context, dir string) error {
	return os.MkdirAll(dir, 0o755)
}
func (f *flexWorker) IsProcessRunning(ctx context.Context, pid int) (bool, error) { return false, nil }
func (f *flexWorker) FileExistsNonZero(ctx context.Context, path string) (bool, error) {
	return true, nil
}
func (f *flexWorker) Download(ctx context.Context, remote, local string) error {
	return os.WriteFile(local, []byte("out"), 0o644)
}
func (f *flexWorker) ReadPID(ctx context.Context, pidFile string) (int, error) {
	if f.readPIDFunc != nil {
		return f.readPIDFunc(ctx, pidFile)
	}
	return 0, nil
}
func (f *flexWorker) UploadAtomic(ctx context.Context, local, remote string) (string, error) {
	if f.uploadFunc != nil {
		return f.uploadFunc(ctx, local, remote)
	}
	data, err := os.ReadFile(local)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(remote), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(remote, data, 0o644); err != nil {
		return "", err
	}
	return remote + ".part", nil
}
func (f *flexWorker) MD5(ctx context.Context, path string) (string, error) {
	if f.md5Func != nil {
		return f.md5Func(ctx, path)
	}
	return fileMD5(path)
}
func (f *flexWorker) StartCommand(ctx context.Context, command, pidFile, exitFile, stderrLog string) (int, error) {
	if f.startFunc != nil {
		return f.startFunc(ctx, command, pidFile, exitFile, stderrLog)
	}
	return 42, nil
}
func (f *flexWorker) WaitForExit(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error) {
	if f.waitFunc != nil {
		return f.waitFunc(ctx, pid, exitFile, stderrLog, pollInterval, stderrSink)
	}
	return 0, nil
}
func (f *flexWorker) Remove(ctx context.Context, paths ...string) error {
	if f.removeFunc != nil {
		return f.removeFunc(ctx, paths...)
	}
	return nil
}
func (f *flexWorker) SignalTERM(ctx context.Context, pid int) error {
	if f.signalFunc != nil {
		return f.signalFunc(ctx, pid)
	}
	return nil
}

func TestExtractExecutableAndBuildSlots(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{"ffmpeg -i {{.Input}} {{.Output}}", "ffmpeg"},
		{"CUDA_VISIBLE_DEVICES=0 ffmpeg -i {{.Input}} {{.Output}}", "ffmpeg"},
		{"FOO='bar baz' '/opt/my tools/ffmpeg' -i {{.Input}} {{.Output}}", "/opt/my tools/ffmpeg"},
		{"   ", ""},
		{"ONLY=1", ""},
	}
	for _, tc := range cases {
		if got := extractExecutable(tc.cmd); got != tc.want {
			t.Errorf("extractExecutable(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}

	var checked []string
	cfg := &config.Config{
		Nodes: []config.Node{
			{
				Name:          "env-node",
				Address:       "localhost",
				Command:       "CUDA_VISIBLE_DEVICES=0 ffmpeg -i {{.Input}} {{.Output}}",
				MaxConcurrent: 1,
				TmpDir:        "/tmp",
			},
			{
				Name:          "quoted-node",
				Address:       "localhost",
				Command:       "'/opt/my tools/ffmpeg' -i {{.Input}} {{.Output}}",
				MaxConcurrent: 1,
				TmpDir:        "/tmp",
			},
			{
				Name:          "blank-node",
				Address:       "localhost",
				Command:       "   ",
				MaxConcurrent: 1,
				TmpDir:        "/tmp",
			},
		},
	}
	o := New(Options{})
	o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
		return &flexWorker{
			node: node,
			checkCmdFunc: func(ctx context.Context, cmd string) error {
				checked = append(checked, cmd)
				return nil
			},
		}
	}
	slots, err := o.buildSlots(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildSlots: %v", err)
	}
	if len(slots) != 2 {
		t.Fatalf("expected 2 healthy slots, got %d", len(slots))
	}
	if len(checked) != 2 || checked[0] != "ffmpeg" || checked[1] != "/opt/my tools/ffmpeg" {
		t.Fatalf("checked commands = %#v", checked)
	}
}

func TestOrchestratorRunReturnsErrorWhenJobsFail(t *testing.T) {
	for _, continueOnErr := range []bool{true, false} {
		name := fmt.Sprintf("continueOnErr=%v", continueOnErr)
		t.Run(name, func(t *testing.T) {
			tmpdir := t.TempDir()
			inputDir := filepath.Join(tmpdir, "input")
			if err := os.MkdirAll(inputDir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{"a.mp4", "b.mp4"} {
				if err := os.WriteFile(filepath.Join(inputDir, f), []byte("data"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfgPath := filepath.Join(tmpdir, "config.yaml")
			cfgYAML := fmt.Sprintf(`nodes:
  - name: "w1"
    address: "localhost"
    command: "ffmpeg -i {{.Input}} {{.Output}}"
    max_concurrent: 1
    tmp_dir: %q
`, filepath.Join(tmpdir, "tmp"))
			if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
				t.Fatal(err)
			}

			var attempts atomic.Int32
			o := New(Options{
				ConfigPath:    cfgPath,
				InputPath:     inputDir,
				PollInterval:  10 * time.Millisecond,
				ContinueOnErr: continueOnErr,
			})
			o.sigNotify = func(c chan<- os.Signal, sig ...os.Signal) {}
			o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
				return &flexWorker{
					node: node,
					waitFunc: func(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error) {
						attempts.Add(1)
						return 1, nil
					},
				}
			}

			err := o.Run(context.Background())
			if err == nil {
				t.Fatal("expected Run to return an error when jobs fail")
			}
			if continueOnErr && attempts.Load() != 2 {
				t.Fatalf("expected both jobs attempted with continueOnErr=true, got %d", attempts.Load())
			}
			if !continueOnErr && attempts.Load() != 1 {
				t.Fatalf("expected 1 job attempted with continueOnErr=false, got %d", attempts.Load())
			}
		})
	}
}

func TestOrchestratorRunInterruptWaitsForInFlightAndPreservesSource(t *testing.T) {
	runInterruptCase := func(t *testing.T, triggerViaSignal bool) {
		t.Helper()
		tmpdir := t.TempDir()
		inputDir := filepath.Join(tmpdir, "input")
		if err := os.MkdirAll(inputDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fileA := filepath.Join(inputDir, "a.mp4")
		fileB := filepath.Join(inputDir, "b.mp4")
		for _, p := range []string{fileA, fileB} {
			if err := os.WriteFile(p, []byte("source"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cfgPath := filepath.Join(tmpdir, "config.yaml")
		cfgYAML := fmt.Sprintf(`nodes:
  - name: "remote-w"
    address: "192.0.2.10:22"
    user: "u"
    ssh_key: "/k"
    command: "ffmpeg -i {{.Input}} {{.Output}}"
    max_concurrent: 2
    tmp_dir: %q
`, filepath.Join(tmpdir, "rtmp"))
		if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
			t.Fatal(err)
		}

		encodingStarted := make(chan struct{})
		uploadingStarted := make(chan struct{})
		var signalCalled atomic.Bool
		var removeCalls atomic.Int32
		var activeWorkers atomic.Int32

		sigReady := make(chan chan<- os.Signal, 1)
		o := New(Options{
			ConfigPath:    cfgPath,
			InputPath:     inputDir,
			DeleteSource:  true,
			PollInterval:  10 * time.Millisecond,
			ContinueOnErr: true,
		})
		o.sigNotify = func(c chan<- os.Signal, sig ...os.Signal) {
			sigReady <- c
		}

		var uploadCount atomic.Int32
		o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
			return &flexWorker{
				node: node,
				uploadFunc: func(ctx context.Context, local, remote string) (string, error) {
					n := uploadCount.Add(1)
					if n == 2 {
						activeWorkers.Add(1)
						defer activeWorkers.Add(-1)
						close(uploadingStarted)
						<-ctx.Done()
						return remote + ".part", ctx.Err()
					}
					data, err := os.ReadFile(local)
					if err != nil {
						return "", err
					}
					if err := os.WriteFile(remote, data, 0o644); err != nil {
						return "", err
					}
					return remote + ".part", nil
				},
				waitFunc: func(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error) {
					activeWorkers.Add(1)
					defer activeWorkers.Add(-1)
					close(encodingStarted)
					<-ctx.Done()
					return 0, ctx.Err()
				},
				signalFunc: func(ctx context.Context, pid int) error {
					signalCalled.Store(true)
					return nil
				},
				removeFunc: func(ctx context.Context, paths ...string) error {
					removeCalls.Add(1)
					return nil
				},
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			errCh <- o.Run(ctx)
		}()

		capturedSigCh := <-sigReady
		<-encodingStarted
		<-uploadingStarted
		if triggerViaSignal {
			capturedSigCh <- syscall.SIGINT
		} else {
			cancel()
		}

		var runErr error
		select {
		case runErr = <-errCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Run to exit after interrupt")
		}
		if runErr == nil || !strings.Contains(runErr.Error(), "interrupted") {
			t.Fatalf("expected interrupt error, got %v", runErr)
		}
		if activeWorkers.Load() != 0 {
			t.Fatalf("worker goroutines still active after Run returned: %d", activeWorkers.Load())
		}
		if !signalCalled.Load() {
			t.Fatal("expected SignalTERM to be called on encoding job")
		}
		if removeCalls.Load() == 0 {
			t.Fatal("expected temporary files to be removed on interrupt")
		}
		for _, p := range []string{fileA, fileB} {
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("source file %s must be preserved on interrupt: %v", p, err)
			}
		}
		ld, err := ledger.New(inputDir)
		if err != nil {
			t.Fatalf("load ledger: %v", err)
		}
		for _, p := range []string{fileA, fileB} {
			entry, ok := ld.Get(p)
			if !ok || entry.Status != ledger.StatusPending {
				t.Fatalf("expected %s pending in ledger, got %+v (ok=%v)", p, entry, ok)
			}
		}
	}

	t.Run("signal", func(t *testing.T) { runInterruptCase(t, true) })
	t.Run("context cancel", func(t *testing.T) { runInterruptCase(t, false) })
}

func TestOrchestratorRunInterruptDuringBuildSlots(t *testing.T) {
	tmpdir := t.TempDir()
	inputFile := filepath.Join(tmpdir, "video.mp4")
	if err := os.WriteFile(inputFile, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmpdir, "config.yaml")
	cfgYAML := `nodes:
  - name: "w1"
    address: "localhost"
    command: "ffmpeg -i {{.Input}} {{.Output}}"
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	inHeartbeat := make(chan struct{})
	sigReady := make(chan chan<- os.Signal, 1)
	o := New(Options{ConfigPath: cfgPath, InputPath: inputFile})
	o.sigNotify = func(c chan<- os.Signal, sig ...os.Signal) {
		sigReady <- c
	}
	o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
		return &flexWorker{
			node: node,
			heartbeatFunc: func(ctx context.Context) error {
				close(inHeartbeat)
				<-ctx.Done()
				return ctx.Err()
			},
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- o.Run(context.Background())
	}()

	capturedSigCh := <-sigReady
	<-inHeartbeat
	capturedSigCh <- os.Interrupt

	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Fatalf("expected interrupt error, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Run to abort during buildSlots")
	}
}

func TestCleanKillWithoutPIDStillCleansTempFiles(t *testing.T) {
	tmpdir := t.TempDir()
	outPath := filepath.Join(tmpdir, "converted", "movie.mkv")
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatal(err)
	}
	localTmp := outPath + ".tmp"
	if err := os.WriteFile(localTmp, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	var removed []string
	mw := &mockWorker{
		node: config.Node{Name: "remote", Address: "192.0.2.1:22", TmpDir: "/rtmp"},
		removeFunc: func(ctx context.Context, paths ...string) error {
			removed = append(removed, paths...)
			return nil
		},
	}
	// mockWorker.ReadPID returns 1, so use flexWorker whose ReadPID returns 0.
	fw := &flexWorker{
		node:       mw.node,
		removeFunc: mw.removeFunc,
	}

	job := discovery.Job{InputPath: filepath.Join(tmpdir, "movie.mp4"), OutputPath: outPath}
	active := map[string]activeProc{
		job.InputPath: {
			job:  job,
			part: "/rtmp/job.part",
			sl: slot{
				w:         fw,
				node:      fw.node,
				pidFile:   "/rtmp/job.pid",
				exitFile:  "/rtmp/job.exit",
				stderrLog: "/rtmp/job.log",
			},
		},
	}
	var activeMu sync.Mutex
	o := New(Options{})
	ld, _ := ledger.New(tmpdir)

	o.cleanKill(context.Background(), ld, &activeMu, active)

	remoteInput, remoteOutput := remoteJobPaths("/rtmp", job)
	for _, want := range []string{"/rtmp/job.part", remoteInput, remoteOutput, "/rtmp/job.pid", "/rtmp/job.exit", "/rtmp/job.log"} {
		if !containsString(removed, want) {
			t.Errorf("expected %s to be removed even without PID; removed=%v", want, removed)
		}
	}
	if _, err := os.Stat(localTmp); !os.IsNotExist(err) {
		t.Errorf("expected local temp %s to be deleted", localTmp)
	}
	entry, ok := ld.Get(job.InputPath)
	if !ok || entry.Status != ledger.StatusPending || entry.LastError != "interrupted" {
		t.Fatalf("unexpected ledger entry: %+v (ok=%v)", entry, ok)
	}
}

func TestOrchestratorRetryFailedJobsMidRunAppendsToEndOfQueue(t *testing.T) {
	tmpdir := t.TempDir()
	inputDir := filepath.Join(tmpdir, "input")
	if err := os.MkdirAll(inputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.mp4", "b.mp4", "c.mp4"} {
		if err := os.WriteFile(filepath.Join(inputDir, name), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(tmpdir, "config.yaml")
	cfgYAML := fmt.Sprintf(`nodes:
  - name: "w1"
    address: "localhost"
    command: "ffmpeg -i {{.Input}} {{.Output}}"
    max_concurrent: 1
    tmp_dir: %q
`, filepath.Join(tmpdir, "tmp"))
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var order []string
	var aAttempts int
	bStarted := make(chan struct{})
	allowBFinish := make(chan struct{})

	o := New(Options{
		ConfigPath:    cfgPath,
		InputPath:     inputDir,
		PollInterval:  10 * time.Millisecond,
		ContinueOnErr: true,
	})
	o.sigNotify = func(c chan<- os.Signal, sig ...os.Signal) {}
	o.canPrompt = func() bool { return false }
	o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
		return &flexWorker{
			node: node,
			startFunc: func(ctx context.Context, command, pidFile, exitFile, stderrLog string) (int, error) {
				mu.Lock()
				for _, name := range []string{"a.mp4", "b.mp4", "c.mp4"} {
					if strings.Contains(command, name) {
						order = append(order, name)
						break
					}
				}
				mu.Unlock()
				return 1, nil
			},
			waitFunc: func(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error) {
				mu.Lock()
				cur := order[len(order)-1]
				if cur == "a.mp4" {
					aAttempts++
					attempt := aAttempts
					mu.Unlock()
					if attempt == 1 {
						return 1, nil
					}
					return 0, nil
				}
				mu.Unlock()
				if cur == "b.mp4" {
					close(bStarted)
					<-allowBFinish
				}
				return 0, nil
			},
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- o.Run(context.Background())
	}()

	<-bStarted
	if !o.ui.TriggerRetry() {
		close(allowBFinish)
		t.Fatal("expected TriggerRetry to succeed after a.mp4 failed")
	}
	close(allowBFinish)

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run failed after mid-run retry: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run to finish")
	}

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	wantOrder := []string{"a.mp4", "b.mp4", "c.mp4", "a.mp4"}
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("execution order = %v, want %v", gotOrder, wantOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("execution order[%d] = %q, want %q (full=%v)", i, gotOrder[i], wantOrder[i], gotOrder)
		}
	}

	ld, err := ledger.New(inputDir)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, name := range []string{"a.mp4", "b.mp4", "c.mp4"} {
		entry, ok := ld.Get(filepath.Join(inputDir, name))
		if !ok || entry.Status != ledger.StatusDone {
			t.Fatalf("expected %s done in ledger, got %+v (ok=%v)", name, entry, ok)
		}
	}
}

func TestOrchestratorRetryFailedJobsPostCompletion(t *testing.T) {
	tmpdir := t.TempDir()
	inputDir := filepath.Join(tmpdir, "input")
	if err := os.MkdirAll(inputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.mp4", "b.mp4"} {
		if err := os.WriteFile(filepath.Join(inputDir, name), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(tmpdir, "config.yaml")
	cfgYAML := fmt.Sprintf(`nodes:
  - name: "w1"
    address: "localhost"
    command: "ffmpeg -i {{.Input}} {{.Output}}"
    max_concurrent: 1
    tmp_dir: %q
`, filepath.Join(tmpdir, "tmp"))
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var aAttempts int
	var curJob string
	var promptCalls atomic.Int32
	failedPromptReady := make(chan struct{})
	dismissPromptReady := make(chan struct{})
	sigReady := make(chan chan<- os.Signal, 1)

	o := New(Options{
		ConfigPath:    cfgPath,
		InputPath:     inputDir,
		PollInterval:  10 * time.Millisecond,
		ContinueOnErr: true,
	})
	o.sigNotify = func(c chan<- os.Signal, sig ...os.Signal) {
		sigReady <- c
	}
	o.canPrompt = func() bool {
		switch promptCalls.Add(1) {
		case 1:
			close(failedPromptReady)
		case 2:
			close(dismissPromptReady)
		}
		return true
	}
	o.workerFactory = func(node config.Node, vlog func(string, ...any)) worker.Worker {
		return &flexWorker{
			node: node,
			startFunc: func(ctx context.Context, command, pidFile, exitFile, stderrLog string) (int, error) {
				mu.Lock()
				if strings.Contains(command, "a.mp4") {
					curJob = "a.mp4"
				} else {
					curJob = "b.mp4"
				}
				mu.Unlock()
				return 1, nil
			},
			waitFunc: func(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error) {
				mu.Lock()
				job := curJob
				if job == "a.mp4" {
					aAttempts++
					attempt := aAttempts
					mu.Unlock()
					if attempt == 1 {
						return 1, nil
					}
					return 0, nil
				}
				mu.Unlock()
				return 0, nil
			},
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- o.Run(context.Background())
	}()

	sigCh := <-sigReady
	select {
	case <-failedPromptReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-completion failed prompt")
	}
	if !o.ui.TriggerRetry() {
		t.Fatal("expected TriggerRetry to succeed when a.mp4 failed post-completion")
	}

	select {
	case <-dismissPromptReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-retry completion prompt")
	}

	// Dismiss the post-completion prompt once all jobs are done.
	sigCh <- os.Interrupt

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("expected Run to succeed after post-completion retry, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run to exit after dismissal")
	}

	mu.Lock()
	gotAttempts := aAttempts
	mu.Unlock()
	if gotAttempts != 2 {
		t.Fatalf("expected a.mp4 to run twice, ran %d times", gotAttempts)
	}
	ld, err := ledger.New(inputDir)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, name := range []string{"a.mp4", "b.mp4"} {
		entry, ok := ld.Get(filepath.Join(inputDir, name))
		if !ok || entry.Status != ledger.StatusDone {
			t.Fatalf("expected %s done in ledger, got %+v (ok=%v)", name, entry, ok)
		}
	}
}
