package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestLUKSKeysRequireConversionBeforeAuthentication(t *testing.T) {
	for _, test := range []struct {
		command string
		convert bool
	}{{"migrate", true}, {"cutover", false}} {
		_, err := validateLUKSKeyOptions([]string{"all=/missing-key"}, test.convert, test.command)
		if err == nil || !strings.Contains(err.Error(), "requires cutover") {
			t.Fatalf("expected option validation before opening key or authenticating: %v", err)
		}
	}
}

func TestLUKSKeyFileFlagScopedToCutover(t *testing.T) {
	want := []string{
		"all=/run/secrets/luks-root",
		"/dev/sda2=/run/secrets/luks,data",
	}
	previous := luksKeyFiles
	t.Cleanup(func() { luksKeyFiles = previous })
	luksKeyFiles = nil
	if err := cutoverCmd.ParseFlags([]string{"--luks-key-file", want[0], "--luks-key-file", want[1]}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(luksKeyFiles, want) {
		t.Fatalf("LUKS key files split or changed: %#v", luksKeyFiles)
	}
	if err := migrateCmd.ParseFlags([]string{"--luks-key-file", want[0]}); err == nil {
		t.Fatal("expected migrate command to reject --luks-key-file")
	}
}

func TestLUKSKeyErrorsPrecedeVMwareConnection(t *testing.T) {
	previousKeys, previousV2V := luksKeyFiles, enablev2v
	t.Cleanup(func() { luksKeyFiles, enablev2v = previousKeys, previousV2V })
	for _, tc := range []struct {
		cmd     *cobra.Command
		value   string
		convert bool
		substr  string
	}{
		{cutoverCmd, "invalid", true, "--luks-key-file"},
		{cutoverCmd, "all=/missing-key", false, "requires cutover"},
		{migrateCmd, "all=/missing-key", true, "requires cutover"},
	} {
		luksKeyFiles = []string{tc.value}
		enablev2v = tc.convert
		err := rootCmd.PersistentPreRunE(tc.cmd, nil)
		if err == nil || !strings.Contains(err.Error(), tc.substr) {
			t.Fatalf("expected LUKS key error containing %q before VMware connection: %v", tc.substr, err)
		}
	}
}
