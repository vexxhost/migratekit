package vmware_nbdkit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/vexxhost/migratekit/internal/openstack"
	"github.com/vexxhost/migratekit/internal/target"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

type stubGuestIDRoundTripper struct {
	reference types.ManagedObjectReference
	guestID   string
}

func (f stubGuestIDRoundTripper) RoundTrip(_ context.Context, req, res soap.HasFault) error {
	body, ok := res.(*methods.RetrievePropertiesExBody)
	if !ok {
		return fmt.Errorf("unexpected SOAP request %T", req)
	}
	body.Res = &types.RetrievePropertiesExResponse{
		Returnval: &types.RetrieveResult{
			Objects: []types.ObjectContent{{
				Obj: f.reference,
				PropSet: []types.DynamicProperty{{
					Name: "config",
					Val:  &types.VirtualMachineConfigInfo{GuestId: f.guestID},
				}},
			}},
		},
	}
	return nil
}

func TestWindowsOnlineDisksBatchUsesSetupAPIAndSerialScoping(t *testing.T) {
	script := renderWindowsOnlineDisksBatch([]string{"disk-one", "disk'two"})
	lines := strings.Split(strings.ReplaceAll(script, "\r\n", "\n"), "\n")
	if len(lines) < 5 || lines[0] != "@echo off" || !strings.HasPrefix(lines[1], "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass") || lines[2] != "exit /b %errorlevel%" {
		t.Fatalf("unexpected batch header: %q", lines[:min(4, len(lines))])
	}
	for _, required := range []string{
		"'disk-one'",
		"'disk''two'",
		"SetupDiGetClassDevs",
		"53f56307-b6bf-11d0-94f2-00a0c91efb8b",
		"String.Equals(Serial(handle), expected, StringComparison.OrdinalIgnoreCase)",
		"BitConverter.GetBytes(OFFLINE_AND_READONLY_MASK)",
		"input[4] = 1;",
		"Ambiguous converted disk serial",
		"catch [InvalidOperationException]",
	} {
		if !strings.Contains(script, required) {
			t.Errorf("missing expected script content %q", required)
		}
	}
	for _, forbidden := range []string{"Get-PhysicalDisk", "FriendlyName", "Invoke-Expression", "FromBase64String", "__MIGRATEKIT_VOLUME_SERIALS__"} {
		if strings.Contains(script, forbidden) {
			t.Errorf("script should not contain %q", forbidden)
		}
	}
}

func TestWindowsDiskFirstbootSkippedForDefaultBusOrSingleDisk(t *testing.T) {
	twoTargets := []*migrationTarget{{}, {}}
	for _, bus := range []string{"", "virtio"} {
		ctx := context.WithValue(context.Background(), "volumeCreateOpts", &target.VolumeCreateOpts{BusType: bus})
		script, err := (&NbdkitServers{}).windowsDiskFirstbootScript(ctx, twoTargets)
		if err != nil || script != "" {
			t.Fatalf("unexpected firstboot for %q: %s %v", bus, script, err)
		}
	}
	ctx := context.WithValue(context.Background(), "volumeCreateOpts", &target.VolumeCreateOpts{BusType: "scsi"})
	script, err := (&NbdkitServers{}).windowsDiskFirstbootScript(ctx, []*migrationTarget{{}})
	if err != nil || script != "" {
		t.Fatalf("single-disk VM should skip firstboot script: %s %v", script, err)
	}
}

func TestWindowsDiskFirstbootHonorsGuestIDAndOSTypeOverride(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/volumes/detail":
			id := "vol-boot"
			if strings.Contains(r.URL.RawQuery, "2001") {
				id = "vol-data"
			}
			json.NewEncoder(w).Encode(map[string]any{"volumes": []any{map[string]string{"id": id}}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/volumes/"):
			id := strings.TrimPrefix(r.URL.Path, "/volumes/")
			json.NewEncoder(w).Encode(map[string]any{"volume": map[string]any{"id": id}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	for _, tc := range []struct {
		name    string
		guestID string
		osType  string
		want    bool
	}{
		{"legacy windows auto", "winLonghorn64Guest", "auto", true},
		{"linux auto", "ubuntu64Guest", "auto", false},
		{"explicit windows override", "otherGuest64", "windows", true},
		{"explicit linux override", "windows2022srvNext_64Guest", "linux", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"}
			vimClient := &vim25.Client{
				ServiceContent: types.ServiceContent{
					PropertyCollector: types.ManagedObjectReference{Type: "PropertyCollector", Value: "collector"},
				},
				RoundTripper: stubGuestIDRoundTripper{reference: ref, guestID: tc.guestID},
			}
			vm := object.NewVirtualMachine(vimClient, ref)
			vm.InventoryPath = "/dc/vm/test"
			svc := &gophercloud.ServiceClient{
				ProviderClient: &gophercloud.ProviderClient{HTTPClient: *api.Client()},
				Endpoint:       api.URL + "/",
			}
			clients := &openstack.ClientSet{BlockStorage: svc}
			targets := []*migrationTarget{
				{Target: target.NewOpenStackWithClientSet(clients, vm, &types.VirtualDisk{VirtualDevice: types.VirtualDevice{Key: 2000}})},
				{Target: target.NewOpenStackWithClientSet(clients, vm, &types.VirtualDisk{VirtualDevice: types.VirtualDevice{Key: 2001}})},
			}
			ctx := context.WithValue(context.Background(), "volumeCreateOpts", &target.VolumeCreateOpts{BusType: "scsi"})
			ctx = context.WithValue(ctx, "osType", tc.osType)
			ctx = context.WithValue(ctx, "vzUnsafeVolumeByName", false)

			script, err := (&NbdkitServers{VirtualMachine: vm}).windowsDiskFirstbootScript(ctx, targets)
			if err != nil {
				t.Fatal(err)
			}
			if (script != "") != tc.want {
				t.Fatalf("got script=%v, want %v", script != "", tc.want)
			}
			if tc.want && (!strings.Contains(script, "'vol-boot'") || !strings.Contains(script, "'vol-data'")) {
				t.Fatalf("script missing expected volume serials: %s", script)
			}
		})
	}
}
