package nbdkit

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	if err := server.cmd.Wait(); err != nil {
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
