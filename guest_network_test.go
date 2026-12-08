package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/vexxhost/migratekit/cmd"
	"github.com/vmware/govmomi/vim25/types"
)

func TestGuestNetworkValidation(t *testing.T) {
	for _, value := range []string{
		"00:11:22:33:44:55:ip:192.0.2.10",
		"AA:BB:CC:DD:EE:FF:ip:192.0.2.10",
		"00:11:22:33:44:55:ip:192.0.2.10,,24",
		"00:11:22:33:44:55:ip:192.0.2.10,192.0.2.1,24,192.0.2.53,2001:db8::53",
		"00:11:22:33:44:55:ip:2001:db8::10,2001:db8::1,64,2001:db8::53",
	} {
		if err := validateGuestNetworkOptions([]string{value}, true, "cutover", nil); err != nil {
			t.Errorf("valid input rejected: %s: %v", value, err)
		}
	}
	for _, value := range []string{
		"invalid", "00:11:22:33:44:55:bridge:public",
		"00-11-22-33-44-55:ip:192.0.2.10",
		"0011.2233.4455:ip:192.0.2.10",
		"00:11:22:33:44:55:66:77:ip:192.0.2.10",
		"00:11:22:33:44:55:ip:",
		"00:11:22:33:44:55:ip:192.0.2.999",
		"00:11:22:33:44:55:ip:192.0.2.10,invalid,24",
		"00:11:22:33:44:55:ip:192.0.2.10,2001:db8::1,24",
		"00:11:22:33:44:55:ip:192.0.2.10,,0",
		"00:11:22:33:44:55:ip:192.0.2.10,,33",
		"00:11:22:33:44:55:ip:2001:db8::10,,129",
		"00:11:22:33:44:55:ip:192.0.2.10,,-1",
		"00:11:22:33:44:55:ip:192.0.2.10,,wrong",
		"00:11:22:33:44:55:ip:192.0.2.10,,24,invalid",
	} {
		if err := validateGuestNetworkOptions([]string{value}, true, "cutover", nil); err == nil {
			t.Errorf("invalid input accepted: %s", value)
		}
	}
	if err := validateGuestNetworkOptions([]string{
		"00:11:22:33:44:55:ip:192.0.2.10,,24",
		"00:11:22:33:44:55:ip:192.0.2.11,,24",
	}, true, "cutover", nil); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate MAC rejection, got %v", err)
	}
	if err := validateGuestNetworkOptions([]string{
		"aa:bb:cc:dd:ee:ff:ip:192.0.2.10,,24",
		"AA:BB:CC:DD:EE:FF:ip:192.0.2.11,,24",
	}, true, "cutover", nil); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected case-insensitive duplicate MAC rejection, got %v", err)
	}
	mappings := map[string]cmd.NetworkMapping{"00:11:22:33:44:55": {}}
	if err := validateGuestNetworkOptions([]string{"00:11:22:33:44:55:ip:192.0.2.10,,24"}, true, "cutover", mappings); err != nil {
		t.Fatalf("mapped MAC rejected: %v", err)
	}
	if err := validateGuestNetworkOptions([]string{"00:11:22:33:44:66:ip:192.0.2.10,,24"}, true, "cutover", mappings); err == nil || !strings.Contains(err.Error(), "--network-mapping") {
		t.Fatalf("unmapped MAC accepted: %v", err)
	}
}

func TestValidateGuestNetworkMACsOnVM(t *testing.T) {
	devices := []types.BaseVirtualDevice{
		&types.VirtualVmxnet3{VirtualVmxnet: types.VirtualVmxnet{VirtualEthernetCard: types.VirtualEthernetCard{MacAddress: "00:11:22:33:44:55"}}},
	}
	if err := validateGuestNetworkMACsOnVM([]string{"00:11:22:33:44:55:ip:192.0.2.10,,24"}, devices); err != nil {
		t.Fatalf("matching VM NIC rejected: %v", err)
	}
	if err := validateGuestNetworkMACsOnVM([]string{"AA:BB:CC:DD:EE:FF:ip:192.0.2.10,,24"}, devices); err == nil || !strings.Contains(err.Error(), "source VM") {
		t.Fatalf("unknown VM NIC accepted: %v", err)
	}
}

func TestGuestNetworkErrorsPrecedeVMwareConnection(t *testing.T) {
	previousConfigs, previousV2V := guestNetworkConfigs, enablev2v
	t.Cleanup(func() { guestNetworkConfigs, enablev2v = previousConfigs, previousV2V })
	for _, tc := range []struct {
		cmd     *cobra.Command
		value   string
		convert bool
	}{
		{cutoverCmd, "invalid", true},
		{cutoverCmd, "00:11:22:33:44:55:ip:192.0.2.10,,24", false},
		{migrateCmd, "00:11:22:33:44:55:ip:192.0.2.10,,24", true},
	} {
		guestNetworkConfigs = []string{tc.value}
		enablev2v = tc.convert
		err := rootCmd.PersistentPreRunE(tc.cmd, nil)
		if err == nil || !strings.Contains(err.Error(), "--guest-network-config") {
			t.Fatalf("expected network option error before VMware connection: %v", err)
		}
	}
}
