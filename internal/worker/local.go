package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"teleconvert/internal/config"
)

type LocalWorker struct {
	node config.Node
	vlog func(string, ...any)
}

func NewLocal(node config.Node, vlog func(string, ...any)) *LocalWorker {
	return &LocalWorker{node: node, vlog: vlog}
}

func (l *LocalWorker) Node() config.Node {
	return l.node
}

func (l *LocalWorker) Heartbeat(ctx context.Context) error {
	// Simple test: check if /tmp is accessible
	_, err := os.Stat("/tmp")
	return err
}

func (l *LocalWorker) CheckCommand(ctx context.Context, cmd string) error {
	_, err := exec.LookPath(cmd)
	return err
}

func (l *LocalWorker) EnsureDir(ctx context.Context, dir string) error {
	return os.MkdirAll(dir, 0o755)
}

func (l *LocalWorker) ReadPID(ctx context.Context, pidFile string) (int, error) {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	return parsePID(string(b))
}

func (l *LocalWorker) IsProcessRunning(ctx context.Context, pid int) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false, err
	}
	err = p.Signal(syscall.Signal(0))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) || strings.Contains(err.Error(), "no such process") {
		return false, nil
	}
	return false, err
}

func (l *LocalWorker) UploadAtomic(ctx context.Context, localPath, remoteFinalPath string) (string, error) {
	remotePart := remoteFinalPath + ".part"
	if err := copyFile(localPath, remotePart); err != nil {
		_ = os.Remove(remotePart)
		return remotePart, err
	}
	if err := os.Rename(remotePart, remoteFinalPath); err != nil {
		_ = os.Remove(remotePart)
		return remotePart, err
	}
	return remotePart, nil
}

func (l *LocalWorker) MD5(ctx context.Context, path string) (string, error) {
	return localMD5(path)
}

func (l *LocalWorker) StartCommand(ctx context.Context, command, pidFile, exitFile, stderrLog string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	for _, p := range []string{stderrLog, pidFile, exitFile} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return 0, err
		}
	}
	for _, p := range []string{pidFile, exitFile} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return 0, err
		}
	}
	if l.vlog != nil {
		l.vlog("executing local command: %s", command)
	}
	logFile, err := os.OpenFile(stderrLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	// Capture both output streams. HandBrakeCLI builds and user-provided
	// wrapper scripts do not consistently emit progress on stderr.
	wrapped := command + "\nec=$?; echo $ec > " + shellQuote(exitFile) + "; exit $ec"
	cmd := exec.Command("sh", "-c", wrapped)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return 0, fmt.Errorf("start local command: %w", err)
	}
	_ = logFile.Close()

	pid := cmd.Process.Pid
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d\n", pid)), 0o644); err != nil {
		_ = signalTarget(-pid, syscall.SIGKILL)
		_ = signalTarget(pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return 0, err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return pid, nil
}

func (l *LocalWorker) WaitForExit(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error) {
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	var offset int64
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := streamNewLog(stderrLog, stderrSink, &offset); err != nil {
			return 0, err
		}
		running, err := l.IsProcessRunning(ctx, pid)
		if err != nil {
			return 0, err
		}
		if !running {
			break
		}

		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}

	_ = streamNewLog(stderrLog, stderrSink, &offset)
	b, err := os.ReadFile(exitFile)
	if err != nil {
		return 1, nil
	}
	exitCode, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 1, nil
	}
	return exitCode, nil
}

func (l *LocalWorker) FileExistsNonZero(ctx context.Context, path string) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return fi.Size() > 0, nil
}

func (l *LocalWorker) Download(ctx context.Context, remotePath, localPath string) error {
	return copyFile(remotePath, localPath)
}

func (l *LocalWorker) Remove(ctx context.Context, paths ...string) error {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func signalTarget(target int, sig syscall.Signal) error {
	err := syscall.Kill(target, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func targetAlive(target int) bool {
	err := syscall.Kill(target, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (l *LocalWorker) SignalTERM(ctx context.Context, pid int) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		if err2 := signalTarget(pid, syscall.SIGTERM); err2 != nil {
			return err2
		}
	} else if err != nil {
		return err
	}

	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for targetAlive(-pid) || targetAlive(pid) {
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			goto escalate
		case <-ticker.C:
		}
	}

escalate:
	if targetAlive(-pid) || targetAlive(pid) {
		_ = signalTarget(-pid, syscall.SIGKILL)
		_ = signalTarget(pid, syscall.SIGKILL)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

func streamNewLog(logPath string, sink io.Writer, offset *int64) error {
	if sink == nil {
		return nil
	}
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	if _, err := f.Seek(*offset, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReader(f)
	written := int64(0)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			n, wErr := io.WriteString(sink, line)
			if wErr != nil {
				return wErr
			}
			written += int64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	*offset += written
	return nil
}
