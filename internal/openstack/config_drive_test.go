package openstack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

type fakeVMRoundTripper struct {
	reference types.ManagedObjectReference
}

func (f fakeVMRoundTripper) RoundTrip(_ context.Context, req, res soap.HasFault) error {
	body, ok := res.(*methods.RetrievePropertiesExBody)
	if !ok {
		return fmt.Errorf("unexpected SOAP request %T", req)
	}
	config := &types.VirtualMachineConfigInfo{
		Name:        "test-guest",
		BootOptions: &types.VirtualMachineBootOptions{},
		Hardware: types.VirtualHardware{
			Device: []types.BaseVirtualDevice{
				&types.VirtualDisk{
					VirtualDevice: types.VirtualDevice{
						Key: 2000,
					},
				},
			},
		},
	}
	body.Res = &types.RetrievePropertiesExResponse{
		Returnval: &types.RetrieveResult{
			Objects: []types.ObjectContent{
				{
					Obj: f.reference,
					PropSet: []types.DynamicProperty{
						{Name: "config", Val: config},
					},
				},
			},
		},
	}
	return nil
}

func TestCreateResourcesForVirtualMachineConfigDrive(t *testing.T) {
	const (
		volumeID = "12345678-1234-1234-1234-123456789abc"
		serverID = "abcdefab-1234-1234-1234-123456789abc"
	)

	for _, tc := range []struct {
		name        string
		configDrive bool
	}{
		{name: "omitted when disabled", configDrive: false},
		{name: "set to true when enabled", configDrive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var receivedServerPayload map[string]any
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/volumes/detail":
					json.NewEncoder(w).Encode(map[string]any{
						"volumes": []any{map[string]string{"id": volumeID}},
					})
				case r.Method == http.MethodGet && r.URL.Path == "/volumes/"+volumeID:
					json.NewEncoder(w).Encode(map[string]any{
						"volume": map[string]any{"id": volumeID},
					})
				case r.Method == http.MethodPost && r.URL.Path == "/servers":
					var body map[string]map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode server create payload: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					receivedServerPayload = body["server"]
					w.WriteHeader(http.StatusAccepted)
					json.NewEncoder(w).Encode(map[string]any{
						"server": map[string]any{"id": serverID},
					})
				case r.Method == http.MethodGet && r.URL.Path == "/servers/"+serverID:
					json.NewEncoder(w).Encode(map[string]any{
						"server": map[string]any{"id": serverID, "status": "ACTIVE"},
					})
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer api.Close()

			ref := types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"}
			vimClient := &vim25.Client{
				ServiceContent: types.ServiceContent{
					PropertyCollector: types.ManagedObjectReference{Type: "PropertyCollector", Value: "collector"},
				},
				RoundTripper: fakeVMRoundTripper{reference: ref},
			}
			vm := object.NewVirtualMachine(vimClient, ref)
			vm.InventoryPath = "/dc/vm/test-guest"

			service := &gophercloud.ServiceClient{
				ProviderClient: &gophercloud.ProviderClient{HTTPClient: *api.Client()},
				Endpoint:       api.URL + "/",
			}
			clients := &ClientSet{
				BlockStorage: service,
				Compute:      service,
			}

			ctx := context.WithValue(context.Background(), "vzUnsafeVolumeByName", false)
			err := clients.CreateResourcesForVirtualMachine(
				ctx,
				vm,
				"flavor-1",
				[]servers.Network{{Port: "port-1"}},
				"nova",
				tc.configDrive,
			)
			if err != nil {
				t.Fatalf("CreateResourcesForVirtualMachine returned error: %v", err)
			}

			if receivedServerPayload == nil {
				t.Fatal("expected POST /servers request")
			}

			raw, present := receivedServerPayload["config_drive"]
			if tc.configDrive {
				if !present || raw != true {
					t.Fatalf("config_drive = (%v, present=%v), want (true, true)", raw, present)
				}
			} else if present {
				t.Fatalf("config_drive should be omitted when disabled, got %v", raw)
			}
		})
	}
}
