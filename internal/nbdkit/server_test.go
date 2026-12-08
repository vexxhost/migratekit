package nbdkit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

func TestStartDoesNotLogPassword(t *testing.T) {
	var output bytes.Buffer
	logger := log.StandardLogger()
	oldOutput, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&output)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() { logger.SetOutput(oldOutput); logger.SetLevel(oldLevel) })
	secret := "test-password-not-for-logs"
	dir := t.TempDir()
	socket := filepath.Join(dir, "nbdkit.sock")
	server := &NbdkitServer{
		cmd:     exec.Command("true", "--unix="+socket, "server=vcenter.example", "password="+secret),
		socket:  socket,
		pidFile: filepath.Join(dir, "nbdkit.pid"),
	}
	if err := os.WriteFile(server.pidFile, []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := server.Stop(); err != nil {
		t.Fatal(err)
	}
	logged := output.String()
	if strings.Contains(logged, secret) {
		t.Fatal("debug logs contain VMware password")
	}
	for _, want := range []string{server.socket, "server=vcenter.example", "password=REDACTED"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("debug log missing %q: %s", want, logged)
		}
	}
	if !strings.Contains(strings.Join(server.cmd.Args, " "), "password="+secret) {
		t.Fatal("command arguments should keep the real password for nbdkit")
	}
}

func TestStartFailsFastWhenProcessExits(t *testing.T) {
	dir := t.TempDir()
	server := &NbdkitServer{
		cmd:     exec.Command("sh", "-c", "exit 2"),
		socket:  filepath.Join(dir, "nbdkit.sock"),
		pidFile: filepath.Join(dir, "nbdkit.pid"),
	}
	start := time.Now()
	err := server.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exited before creating pidfile") {
		t.Fatalf("expected early exit error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Start waited %v instead of failing fast", elapsed)
	}
}

func TestStartRespectsCanceledContext(t *testing.T) {
	dir := t.TempDir()
	server := &NbdkitServer{
		cmd:     exec.Command("sleep", "60"),
		socket:  filepath.Join(dir, "nbdkit.sock"),
		pidFile: filepath.Join(dir, "nbdkit.pid"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := server.Start(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Start took %v after cancel", elapsed)
	}
}

func TestStopSendsSIGTERMAndRemovesTempDir(t *testing.T) {
	tmp, err := os.MkdirTemp("", "migratekit-test-")
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "sigterm-received")
	pidFile := filepath.Join(tmp, "nbdkit.pid")
	server := &NbdkitServer{
		cmd:     exec.Command("sh", "-c", `trap 'printf term > "$1"; exit 0' TERM; echo $$ > "$2"; while :; do sleep 0.05; done`, "sh", marker, pidFile),
		socket:  filepath.Join(tmp, "nbdkit.sock"),
		pidFile: pidFile,
		tmpDir:  tmp,
	}
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := server.Stop(); err != nil {
		t.Fatal(err)
	}
	// Stop must be idempotent.
	if err := server.Stop(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "term" {
		t.Fatalf("expected graceful SIGTERM exit, marker=%q err=%v", data, err)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp dir %s to be removed, stat err=%v", tmp, err)
	}
}
