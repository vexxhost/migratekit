package vmware_nbdkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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
	nilConfig bool
}

func (f stubGuestIDRoundTripper) RoundTrip(_ context.Context, req, res soap.HasFault) error {
	body, ok := res.(*methods.RetrievePropertiesExBody)
	if !ok {
		return fmt.Errorf("unexpected SOAP request %T", req)
	}
	var props []types.DynamicProperty
	if !f.nilConfig {
		props = []types.DynamicProperty{{
			Name: "config",
			Val: &types.VirtualMachineConfigInfo{
				Name:     "win-scsi-guest",
				GuestId:  f.guestID,
				Hardware: types.VirtualHardware{MemoryMB: 4096, NumCPU: 2},
			},
		}}
	}
	body.Res = &types.RetrievePropertiesExResponse{
		Returnval: &types.RetrieveResult{
			Objects: []types.ObjectContent{{
				Obj:     f.reference,
				PropSet: props,
			}},
		},
	}
	return nil
}

func TestWindowsOnlineDisksBatchLineEndingsAndMarkerExtraction(t *testing.T) {
	script := renderWindowsOnlineDisksBatch([]string{"disk-one", "disk'two"})
	if strings.Contains(script, "\r") {
		t.Fatal("rendered script must be LF-only so virt-v2v String.unix2dos does not produce \\r\\r\\n")
	}

	// Simulate virt-v2v's mlstdutils String.unix2dos: replace "\n" with "\r\n".
	guestFile := strings.ReplaceAll(script, "\n", "\r\n")
	if strings.Contains(guestFile, "\r\r\n") {
		t.Fatal("unix2dos produced doubled CR line endings")
	}

	const marker = "#__MIGRATEKIT_PS__"
	idx := strings.Index(guestFile, marker)
	if idx < 0 {
		t.Fatal("missing PowerShell extraction marker")
	}
	header := guestFile[:idx]
	psBody := guestFile[idx:]

	headerLines := strings.Split(strings.TrimSuffix(header, "\r\n"), "\r\n")
	wantHeader := []string{
		"@echo off",
		"setlocal DisableDelayedExpansion",
		"call :run",
		"endlocal & exit /b %errorlevel%",
		":run",
		`set "MIGRATEKIT_SCRIPT=%~f0"`,
		`"%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -Command "$s=[IO.File]::ReadAllText($env:MIGRATEKIT_SCRIPT);&([ScriptBlock]::Create($s.Substring($s.IndexOf('#__MIGRATEKIT_'+'PS__'))))"`,
		"exit /b %errorlevel%",
	}
	if len(headerLines) != len(wantHeader) {
		t.Fatalf("header line count=%d, want %d: %q", len(headerLines), len(wantHeader), headerLines)
	}
	for i := range wantHeader {
		if headerLines[i] != wantHeader[i] {
			t.Fatalf("header line %d=%q, want %q", i, headerLines[i], wantHeader[i])
		}
	}
	if strings.Contains(psBody, "@echo off") || strings.Contains(psBody, "exit /b") {
		t.Fatal("batch header leaked into extracted PowerShell script")
	}

	for _, required := range []string{
		"'disk-one'",
		"'disk''two'",
		"SetupDiGetClassDevs",
		"53f56307-b6bf-11d0-94f2-00a0c91efb8b",
		"7fccc86c-228a-40ad-8a58-f590af7bfdce",
		"IOCTL_STORAGE_GET_DEVICE_NUMBER",
		"deviceNumber != uint.MaxValue",
		"String.Equals(Serial(handle), expected, StringComparison.OrdinalIgnoreCase)",
		"BitConverter.GetBytes(OFFLINE_AND_READONLY_MASK)",
		"input[4] = 1;",
		"Ambiguous converted disk serial",
		"InnerException",
		"Get-Command -Name Get-PhysicalDisk",
	} {
		if !strings.Contains(psBody, required) {
			t.Errorf("missing expected script content %q", required)
		}
	}
	for _, forbidden := range []string{"FriendlyName", "Invoke-Expression", "FromBase64String", "__MIGRATEKIT_VOLUME_SERIALS__"} {
		if strings.Contains(psBody, forbidden) {
			t.Errorf("script should not contain %q", forbidden)
		}
	}

	// Ensure embedded C# stays compatible with C# 2.0 (PowerShell 2.0 on Server 2008 R2).
	_, csRest, ok := strings.Cut(psBody, "Add-Type @'\r\n")
	if !ok {
		t.Fatal("missing Add-Type C# block")
	}
	csCode, _, ok := strings.Cut(csRest, "\r\n'@")
	if !ok {
		t.Fatal("unterminated Add-Type C# block")
	}
	if regexp.MustCompile(`\bvar\s+`).MatchString(csCode) {
		t.Fatal("embedded C# uses C# 3.0 'var', which fails on PowerShell 2.0 (.NET 2.0)")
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
		name      string
		guestID   string
		osType    string
		nilConfig bool
		want      bool
	}{
		{"legacy windows default os-type", "winLonghorn64Guest", "", false, true},
		{"legacy windows auto", "winLonghorn64Guest", "auto", false, true},
		{"linux default os-type", "ubuntu64Guest", "", false, false},
		{"linux auto", "ubuntu64Guest", "auto", false, false},
		{"nil vm config", "", "", true, false},
		{"explicit windows override", "otherGuest64", "windows", false, true},
		{"explicit linux override", "windows2022srvNext_64Guest", "linux", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"}
			vimClient := &vim25.Client{
				ServiceContent: types.ServiceContent{
					PropertyCollector: types.ManagedObjectReference{Type: "PropertyCollector", Value: "collector"},
				},
				RoundTripper: stubGuestIDRoundTripper{reference: ref, guestID: tc.guestID, nilConfig: tc.nilConfig},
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

func TestWindowsDiskFirstbootRejectsNonOpenStackTargets(t *testing.T) {
	ctx := context.WithValue(context.Background(), "volumeCreateOpts", &target.VolumeCreateOpts{BusType: "scsi"})
	ctx = context.WithValue(ctx, "osType", "windows")
	_, err := (&NbdkitServers{}).windowsDiskFirstbootScript(ctx, []*migrationTarget{{Target: &copyTarget{}}, {Target: &copyTarget{}}})
	if err == nil || !strings.Contains(err.Error(), "OpenStack volume identities") {
		t.Fatalf("expected OpenStack target error, got %v", err)
	}
}

func TestRunVirtV2VInPlacePassesFirstbootFileAndCleansUp(t *testing.T) {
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
			json.NewEncoder(w).Encode(map[string]any{"volume": map[string]any{"id": id, "metadata": map[string]string{}}})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/volumes/"):
			id := strings.TrimPrefix(r.URL.Path, "/volumes/")
			json.NewEncoder(w).Encode(map[string]any{"volume": map[string]any{"id": id}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	dir := t.TempDir()
	capturedPath := filepath.Join(dir, "firstboot-path")
	capturedBody := filepath.Join(dir, "firstboot-body")
	fakeV2V := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = "--firstboot" ]; then
    printf '%s' "$2" > "$MIGRATEKIT_TEST_FB_PATH"
    cp "$2" "$MIGRATEKIT_TEST_FB_BODY"
    exit 0
  fi
  shift
done
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "virt-v2v-in-place"), []byte(fakeV2V), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("MIGRATEKIT_TEST_FB_PATH", capturedPath)
	t.Setenv("MIGRATEKIT_TEST_FB_BODY", capturedBody)

	ref := types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"}
	vimClient := &vim25.Client{
		ServiceContent: types.ServiceContent{
			PropertyCollector: types.ManagedObjectReference{Type: "PropertyCollector", Value: "collector"},
		},
		RoundTripper: stubGuestIDRoundTripper{reference: ref, guestID: "windows2022srvNext_64Guest"},
	}
	vm := object.NewVirtualMachine(vimClient, ref)
	vm.InventoryPath = "/dc/vm/test"
	svc := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *api.Client()},
		Endpoint:       api.URL + "/",
	}
	clients := &openstack.ClientSet{BlockStorage: svc}
	targets := []*migrationTarget{
		{Path: "/dev/vdb", Target: target.NewOpenStackWithClientSet(clients, vm, &types.VirtualDisk{VirtualDevice: types.VirtualDevice{Key: 2000}})},
		{Path: "/dev/vdc", Target: target.NewOpenStackWithClientSet(clients, vm, &types.VirtualDisk{VirtualDevice: types.VirtualDevice{Key: 2001}})},
	}
	ctx := context.WithValue(context.Background(), "volumeCreateOpts", &target.VolumeCreateOpts{BusType: "scsi"})
	ctx = context.WithValue(ctx, "osType", "")
	ctx = context.WithValue(ctx, "vzUnsafeVolumeByName", false)

	servers := &NbdkitServers{VddkConfig: &VddkConfig{}, VirtualMachine: vm}
	if err := servers.RunVirtV2VInPlace(ctx, targets); err != nil {
		t.Fatal(err)
	}

	scriptPathBytes, err := os.ReadFile(capturedPath)
	if err != nil {
		t.Fatalf("fake virt-v2v did not receive --firstboot: %v", err)
	}
	scriptPath := string(scriptPathBytes)
	if _, err := os.Stat(scriptPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary firstboot script %s was not removed after conversion: %v", scriptPath, err)
	}
	bodyBytes, err := os.ReadFile(capturedBody)
	if err != nil {
		t.Fatal(err)
	}
	body := string(bodyBytes)
	if !strings.Contains(body, "'vol-boot'") || !strings.Contains(body, "'vol-data'") || !strings.Contains(body, "call :run") {
		t.Fatalf("unexpected firstboot file content: %s", body)
	}
}
