package target

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	"github.com/vexxhost/migratekit/internal/openstack"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/types"
)

func TestReusedVolumeGuestAgentMetadata(t *testing.T) {
	for _, tt := range []struct {
		name     string
		enabled  bool
		current  string
		setError bool
		sets     int
	}{
		{name: "not requested"},
		{name: "opt out preserves existing setting", current: "yes"},
		{name: "enable on reused volume", enabled: true, sets: 1},
		{name: "enable previously disabled volume", enabled: true, current: "no", sets: 1},
		{name: "already enabled", enabled: true, current: "yes"},
		{name: "update error", enabled: true, setError: true, sets: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			sets := 0
			metadata := map[string]string{"hw_disk_bus": "scsi", "os_type": "windows"}
			if tt.current != "" {
				metadata["hw_qemu_guest_agent"] = tt.current
			}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/volumes/disk/action":
					sets++
					var body map[string]struct {
						Metadata map[string]string `json:"metadata"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					update := body["os-set_image_metadata"].Metadata
					if len(update) != 1 || update["hw_qemu_guest_agent"] != "yes" {
						t.Errorf("unexpected image property update: %v", update)
					}
					if tt.setError {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					for key, value := range update {
						metadata[key] = value
					}
					json.NewEncoder(w).Encode(map[string]any{"metadata": metadata})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer api.Close()
			destination := &OpenStack{ClientSet: &openstack.ClientSet{BlockStorage: &gophercloud.ServiceClient{
				ProviderClient: &gophercloud.ProviderClient{HTTPClient: *api.Client()}, Endpoint: api.URL + "/",
			}}}
			vol := &volumes.Volume{ID: "disk", VolumeImageMetadata: map[string]string{}}
			for k, v := range metadata {
				vol.VolumeImageMetadata[k] = v
			}
			ctx := context.WithValue(context.Background(), "enableQemuGuestAgent", tt.enabled)
			err := destination.ensureGuestAgentMetadata(ctx, vol)
			if (err != nil) != tt.setError {
				t.Fatalf("unexpected error: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if sets != tt.sets {
				t.Fatalf("API calls set=%d; want set=%d", sets, tt.sets)
			}
			if metadata["hw_disk_bus"] != "scsi" || metadata["os_type"] != "windows" {
				t.Fatal("unrelated image properties changed")
			}
			if tt.enabled && !tt.setError && metadata["hw_qemu_guest_agent"] != "yes" {
				t.Fatal("guest agent was not enabled on the reused volume")
			}
		})
	}
}

func TestConnectUpdatesReusedGuestAgentBeforeAttachment(t *testing.T) {
	var mu sync.Mutex
	lists, gets, updates := 0, 0, 0
	metadata := map[string]string{"hw_disk_bus": "virtio"}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/volumes/detail":
			lists++
			json.NewEncoder(w).Encode(map[string]any{"volumes": []any{map[string]string{"id": "12345678-1234-1234-1234-123456789abc"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/volumes/12345678-1234-1234-1234-123456789abc":
			gets++
			json.NewEncoder(w).Encode(map[string]any{"volume": map[string]any{"id": "12345678-1234-1234-1234-123456789abc", "volume_image_metadata": metadata}})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/12345678-1234-1234-1234-123456789abc/action":
			var body map[string]struct {
				Metadata map[string]string `json:"metadata"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			for key, value := range body["os-set_image_metadata"].Metadata {
				metadata[key] = value
			}
			if metadata["hw_qemu_guest_agent"] == "yes" {
				updates++
			}
			json.NewEncoder(w).Encode(map[string]any{"metadata": metadata})
		case r.Method == http.MethodPost && r.URL.Path == "/servers/runner-1/os-volume_attachments":
			// Stop before actual attachment: metadata must already be set.
			w.WriteHeader(http.StatusTeapot)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	service := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{HTTPClient: *api.Client()}, Endpoint: api.URL + "/",
	}
	destination := &OpenStack{
		VirtualMachine: object.NewVirtualMachine(nil, types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"}),
		Disk:           &types.VirtualDisk{VirtualDevice: types.VirtualDevice{Key: 2000}},
		ClientSet:      &openstack.ClientSet{BlockStorage: service, Compute: service},
		instanceUUID:   "runner-1",
	}
	ctx := context.WithValue(context.Background(), "enableQemuGuestAgent", true)
	ctx = context.WithValue(ctx, "volumeCreateOpts", &VolumeCreateOpts{BusType: "virtio"})
	ctx = context.WithValue(ctx, "vzUnsafeVolumeByName", false)
	ctx = context.WithValue(ctx, "osType", "")
	if err := destination.Connect(ctx); err == nil {
		t.Fatal("test should stop before actual attachment")
	}
	mu.Lock()
	defer mu.Unlock()
	if updates != 1 || lists != 1 || gets != 1 {
		t.Fatalf("updates=%d lists=%d gets=%d; want 1, 1, 1", updates, lists, gets)
	}
}
