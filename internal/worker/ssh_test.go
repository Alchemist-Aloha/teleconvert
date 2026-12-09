package worker

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"teleconvert/internal/config"
)

func TestSSHWorkerSignalTERM(t *testing.T) {
	var capturedCmd string
	w := NewSSH(config.Node{Name: "test"}, nil)
	w.runner = func(ctx context.Context, command string) (string, error) {
		capturedCmd = command
		return "", nil
	}

	ctx := context.Background()
	err := w.SignalTERM(ctx, 1234)
	if err != nil {
		t.Fatalf("SignalTERM failed: %v", err)
	}

	for _, expected := range []string{"kill -TERM -- -1234", "kill -KILL -- -1234"} {
		if !strings.Contains(capturedCmd, expected) {
			t.Errorf("expected command to contain %q, got %q", expected, capturedCmd)
		}
	}
}

func TestSSHWorkerStartCommandCreatesProcessGroup(t *testing.T) {
	var commands []string
	w := NewSSH(config.Node{Name: "test"}, nil)
	w.runner = func(ctx context.Context, command string) (string, error) {
		commands = append(commands, command)
		if strings.HasPrefix(command, "cat ") {
			return "1234\n", nil
		}
		return "", nil
	}

	pid, err := w.StartCommand(context.Background(), "ffmpeg -i input output", "/tmp/job.pid", "/tmp/job.exit", "/tmp/job.log")
	if err != nil {
		t.Fatalf("StartCommand failed: %v", err)
	}
	if pid != 1234 {
		t.Fatalf("expected pid 1234, got %d", pid)
	}
	if len(commands) == 0 || !strings.Contains(commands[0], "nohup setsid sh -c") {
		t.Fatalf("expected command to start a separate process group, got %q", commands)
	}
}

func TestCommandOutputErrorPreservesCapturedRsyncDetail(t *testing.T) {
	err := commandOutputError(
		"rsync upload",
		errors.New("exit status 23"),
		[]byte("sending incremental file list\npermission denied\n"),
	)
	for _, want := range []string{"rsync upload failed", "exit status 23", "permission denied"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
}

func TestLockedBufferConcurrentWrites(t *testing.T) {
	var buf lockedBuffer
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_, _ = buf.Write([]byte("chunk\n"))
			}
		}()
	}
	wg.Wait()
	if got := strings.Count(buf.String(), "chunk\n"); got != 800 {
		t.Fatalf("got %d chunks, want 800", got)
	}
}

func TestSSHWorkerCheckCommandUsesCommandV(t *testing.T) {
	var captured string
	w := NewSSH(config.Node{Name: "test"}, nil)
	w.runner = func(ctx context.Context, command string) (string, error) {
		captured = command
		return "", nil
	}

	if err := w.CheckCommand(context.Background(), "ffmpeg"); err != nil {
		t.Fatalf("CheckCommand: %v", err)
	}
	want := "command -v 'ffmpeg' >/dev/null 2>&1"
	if captured != want {
		t.Fatalf("CheckCommand executed %q, want %q", captured, want)
	}
}

func TestSplitSSHAddressAndRsyncArgs(t *testing.T) {
	addrCases := []struct {
		addr     string
		wantHost string
		wantPort string
		wantErr  bool
	}{
		{"192.168.1.10:2222", "192.168.1.10", "2222", false},
		{"example.com", "example.com", "22", false},
		{"2001:db8::1", "2001:db8::1", "22", false},
		{"[2001:db8::1]:2222", "2001:db8::1", "2222", false},
		{"[2001:db8::1]", "2001:db8::1", "22", false},
		{"", "", "", true},
	}
	for _, tc := range addrCases {
		host, port, err := splitSSHAddress(tc.addr)
		if tc.wantErr {
			if err == nil {
				t.Errorf("splitSSHAddress(%q): expected error", tc.addr)
			}
			continue
		}
		if err != nil || host != tc.wantHost || port != tc.wantPort {
			t.Errorf("splitSSHAddress(%q) = (%q, %q, %v), want (%q, %q, nil)", tc.addr, host, port, err, tc.wantHost, tc.wantPort)
		}
	}

	w := NewSSH(config.Node{
		Name:    "v6",
		Address: "[2001:db8::1]:2222",
		User:    "u",
		SSHKey:  "/home/u/my keys/id_ed25519",
	}, nil)
	remotePart := filepath.ToSlash("/tmp/worker files/job.part")
	got, err := w.buildRsyncUploadArgs("/local/in.mp4", remotePart)
	if err != nil {
		t.Fatalf("buildRsyncUploadArgs: %v", err)
	}
	want := []string{
		"rsync", "-avz", "-s",
		"-e", "ssh -i '/home/u/my keys/id_ed25519' -p 2222 -o StrictHostKeyChecking=no",
		"/local/in.mp4",
		"u@[2001:db8::1]:/tmp/worker files/job.part",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("upload args = %#v, want %#v", got, want)
	}

	dl, err := w.buildRsyncDownloadArgs(remotePart, "/local/out.mkv")
	if err != nil {
		t.Fatalf("buildRsyncDownloadArgs: %v", err)
	}
	wantDL := []string{
		"rsync", "-avz", "-s",
		"-e", "ssh -i '/home/u/my keys/id_ed25519' -p 2222 -o StrictHostKeyChecking=no",
		"u@[2001:db8::1]:/tmp/worker files/job.part",
		"/local/out.mkv",
	}
	if !reflect.DeepEqual(dl, wantDL) {
		t.Fatalf("download args = %#v, want %#v", dl, wantDL)
	}
}

func TestSSHWorkerWaitForExitPropagatesContextAndExitReadErrors(t *testing.T) {
	w := NewSSH(config.Node{Name: "test"}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := w.WaitForExit(ctx, 123, "/tmp/a.exit", "/tmp/a.log", 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	readErr := errors.New("ssh connection lost")
	w.runner = func(ctx context.Context, command string) (string, error) {
		if strings.HasPrefix(command, "kill -0") {
			return "DEAD\n", nil
		}
		if strings.HasPrefix(command, "cat ") {
			return "", readErr
		}
		return "", nil
	}
	if _, err := w.WaitForExit(context.Background(), 123, "/tmp/a.exit", "/tmp/a.log", 0, nil); !errors.Is(err, readErr) {
		t.Fatalf("expected runner error %v, got %v", readErr, err)
	}
}
