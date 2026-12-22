package nbdkit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildRejectsPasswordsThePluginCannotRead(t *testing.T) {
	for _, password := range []string{"synthetic\nsecret", "synthetic\x00secret"} {
		server, err := NewNbdkitBuilder().Password(password).Build()
		if server != nil {
			_ = server.Stop()
		}
		if err == nil || !strings.Contains(err.Error(), "newline or NUL byte") {
			t.Fatal("expected an error for a password containing a newline or NUL byte")
		}
		if strings.Contains(err.Error(), "synthetic") {
			t.Fatal("validation error contains the VMware password")
		}
	}
}

func TestBuildScopesVDDKLibrariesToChild(t *testing.T) {
	for _, parentPath := range []string{"", "/system/libraries"} {
		t.Run(parentPath, func(t *testing.T) {
			t.Setenv("LD_LIBRARY_PATH", parentPath)
			t.Setenv("MIGRATEKIT_TEST_INHERITED", "present")
			server, err := NewNbdkitBuilder().Build()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(filepath.Dir(server.socket)) })
			if got := os.Getenv("LD_LIBRARY_PATH"); got != parentPath {
				t.Fatalf("parent library path changed: got %q, want %q", got, parentPath)
			}
			env := make(map[string]string)
			for _, entry := range server.cmd.Environ() {
				key, value, _ := strings.Cut(entry, "=")
				env[key] = value
			}
			if got := env["LD_LIBRARY_PATH"]; got != "/usr/lib64/vmware-vix-disklib/lib64" {
				t.Fatalf("nbdkit library path: %q", got)
			}
			if env["MIGRATEKIT_TEST_INHERITED"] != "present" {
				t.Fatal("child did not inherit the parent environment")
			}
		})
	}
}
