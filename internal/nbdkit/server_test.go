package nbdkit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

func installTestNbdkit(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nbdkit"), []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestStartPassesPasswordThroughFD(t *testing.T) {
	installTestNbdkit(t, `
for arg do
  case "$arg" in
    --pidfile=*) pidfile=${arg#--pidfile=} ;;
    password=-3) password_from_fd=yes ;;
  esac
done
test "${password_from_fd:-}" = yes
test -z "${VMWARE_PASSWORD+x}"
test "$VDDK_TEST_OPTION" = preserve-me
cat <&3 > "$pidfile.received"
printf '%s\n' "$$" > "$pidfile"
exec sleep 60
`)
	const secret = "  -synthetic $password \\with spaces  "
	t.Setenv("VMWARE_PASSWORD", secret)
	t.Setenv("VDDK_TEST_OPTION", "preserve-me")
	server, err := NewNbdkitBuilder().Server("vcenter.example").Password(secret).Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	if strings.Contains(strings.Join(server.cmd.Args, " "), secret) {
		t.Fatal("nbdkit arguments contain the VMware password")
	}
	if !slices.Contains(server.cmd.Args, "password=-3") {
		t.Fatal("nbdkit arguments do not select FD 3")
	}
	if strings.Contains(strings.Join(server.cmd.Environ(), "\n"), secret) {
		t.Fatal("nbdkit environment contains the VMware password")
	}
	if os.Getenv("VMWARE_PASSWORD") != secret {
		t.Fatal("the parent environment changed")
	}

	var output bytes.Buffer
	logger := log.StandardLogger()
	oldOutput, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&output)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() { logger.SetOutput(oldOutput); logger.SetLevel(oldLevel) })
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	received, err := os.ReadFile(server.pidFile + ".received")
	if err != nil {
		t.Fatal(err)
	}
	if string(received) != secret {
		t.Fatal("nbdkit child received different password bytes on FD 3")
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
}

func TestStartCancelsBlockedPasswordWrite(t *testing.T) {
	installTestNbdkit(t, "exec sleep 60\n")
	// Exceed the capacity of a Linux pipe while the child holds FD 3 open.
	server, err := NewNbdkitBuilder().Password(strings.Repeat("x", 2<<20)).Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.Start(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected startup deadline, got %v", err)
	}
	select {
	case <-server.waitDone:
	default:
		t.Fatal("nbdkit child was not reaped")
	}
	if _, err := os.Stat(server.tmpDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp directory to be removed, stat error: %v", err)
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
