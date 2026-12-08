package target

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/volumeattach"
	log "github.com/sirupsen/logrus"
	"github.com/vexxhost/migratekit/internal/openstack"
	"github.com/vexxhost/migratekit/internal/vmware"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

type OpenStack struct {
	VirtualMachine      *object.VirtualMachine
	Disk                *types.VirtualDisk
	ClientSet           *openstack.ClientSet
	attachmentRequested bool
	instanceUUID        string
	volumeID            string
}

type VolumeCreateOpts struct {
	AvailabilityZone string
	VolumeType       string
	BusType          string
}

func NewOpenStack(ctx context.Context, vm *object.VirtualMachine, disk *types.VirtualDisk) (*OpenStack, error) {
	clientSet, err := openstack.NewClientSet(ctx)
	if err != nil {
		return nil, err
	}

	return NewOpenStackWithClientSet(clientSet, vm, disk), nil
}

func NewOpenStackWithClientSet(clientSet *openstack.ClientSet, vm *object.VirtualMachine, disk *types.VirtualDisk) *OpenStack {
	return &OpenStack{
		VirtualMachine: vm,
		Disk:           disk,
		ClientSet:      clientSet,
	}
}

func (t *OpenStack) VolumeID(ctx context.Context) (string, error) {
	if t.volumeID != "" {
		return t.volumeID, nil
	}
	volume, err := t.ClientSet.GetVolumeForDisk(ctx, t.VirtualMachine, t.Disk)
	if err != nil {
		return "", err
	}
	t.volumeID = volume.ID
	return t.volumeID, nil
}

func (t *OpenStack) GetDisk() *types.VirtualDisk {
	return t.Disk
}

func findDevice(volumeID string) (string, error) {
	return findDeviceInDir("/dev/disk/by-id", volumeID)
}

func findDeviceInDir(deviceDir, volumeID string) (string, error) {
	files, err := os.ReadDir(deviceDir)
	if errors.Is(err, os.ErrNotExist) {
		// udev may not create this directory until the first volume appears.
		return "", nil
	}
	if err != nil {
		return "", err
	}

	for _, file := range files {
		if strings.Contains(file.Name(), volumeID[:18]) {
			devicePath, err := filepath.EvalSymlinks(filepath.Join(deviceDir, file.Name()))
			if err != nil {
				return "", err
			}

			return devicePath, nil
		}
	}

	return "", nil
}

func (t *OpenStack) Connect(ctx context.Context) error {
	volume, err := t.ClientSet.GetVolumeForDisk(ctx, t.VirtualMachine, t.Disk)
	if err == nil && int64(volume.Size)*1024*1024*1024 < t.Disk.CapacityInBytes {
		required := (t.Disk.CapacityInBytes + 1024*1024*1024 - 1) / (1024 * 1024 * 1024)
		return fmt.Errorf("destination volume %s is %d GiB but source disk requires %d GiB: enlarge the destination and remove its change_id metadata before retrying a full copy", volume.ID, volume.Size, required)
	}
	volumeMetadata := map[string]string{
		"migrate_kit": "true",
		"vm":          t.VirtualMachine.Reference().Value,
		"disk":        strconv.Itoa(int(t.Disk.Key)),
	}

	opts := ctx.Value("volumeCreateOpts").(*VolumeCreateOpts)

	if errors.Is(err, openstack.ErrorVolumeNotFound) {
		log.Info("Creating new volume")
		volume, err = t.createVolume(ctx, opts, volumeMetadata)
		if err != nil {
			return err
		}

		// TODO: check if volume is bootable?
		if true {
			log.WithFields(log.Fields{
				"volume_id": volume.ID,
			}).Info("Volume created, setting to bootable")
			err := volumes.SetBootable(ctx, t.ClientSet.BlockStorage, volume.ID, volumes.BootableOpts{
				Bootable: true,
			}).ExtractErr()
			if err != nil {
				return err
			}

			var o mo.VirtualMachine
			err = t.VirtualMachine.Properties(ctx, t.VirtualMachine.Reference(), []string{
				"config.bootOptions",
				"config.firmware",
				"config.guestFullName",
				"config.guestId",
			}, &o)
			if err != nil {
				return err
			}
			log.WithFields(log.Fields{
				"Config.GuestId":       o.Config.GuestId,
				"Config.GuestFullName": o.Config.GuestFullName,
			}).Info("VMware GustId")

			volumeImageMetadata := map[string]string{}
			if osType := requestedOSType(ctx.Value("osType").(string), o.Config.GuestId); osType != "" {
				volumeImageMetadata["os_type"] = osType
			}

			if osType, ok := volumeImageMetadata["os_type"]; ok {
				log.WithFields(log.Fields{
					"volume_id": volume.ID,
					"os_type":   osType,
				}).Info("Volume set os type")
			}

			if ctx.Value("enableQemuGuestAgent").(bool) {
				log.WithFields(log.Fields{
					"volume_id":           volume.ID,
					"hw_qemu_guest_agent": "yes",
				}).Info("Volume enable qemu quest agent metadata parameter")
				volumeImageMetadata["hw_qemu_guest_agent"] = "yes"
			}

			if types.GuestOsDescriptorFirmwareType(o.Config.Firmware) == types.GuestOsDescriptorFirmwareTypeEfi {
				log.WithFields(log.Fields{
					"volume_id": volume.ID,
				}).Info("Setting volume to be UEFI")
				volumeImageMetadata["hw_machine_type"] = "q35"
				volumeImageMetadata["hw_firmware_type"] = "uefi"
			}

			if o.Config.BootOptions.EfiSecureBootEnabled != nil {
				if *o.Config.BootOptions.EfiSecureBootEnabled {
					log.WithFields(log.Fields{
						"volume_id": volume.ID,
					}).Info("Setting volume to be UEFI Secure Boot")
					volumeImageMetadata["os_secure_boot"] = "required"
				}
			}

			if len(volumeImageMetadata) > 0 {
				err = volumes.SetImageMetadata(ctx, t.ClientSet.BlockStorage, volume.ID, volumes.ImageMetadataOpts{
					Metadata: volumeImageMetadata,
				}).ExtractErr()
				if err != nil {
					return err
				}
				if volume.VolumeImageMetadata == nil {
					volume.VolumeImageMetadata = make(map[string]string, len(volumeImageMetadata))
				}
				for k, v := range volumeImageMetadata {
					volume.VolumeImageMetadata[k] = v
				}
			}
		}
	} else if err != nil {
		return err
	} else if err := t.reconcileOSType(ctx, volume); err != nil {
		return err
	}

	t.volumeID = volume.ID

	if err := t.ensureGuestAgentMetadata(ctx, volume); err != nil {
		return err
	}

	// Replication may have created this volume with a different bus, or with
	// an older Migratekit that put these properties in ordinary metadata.
	if err := t.ensureVolumeBusMetadata(ctx, volume, opts); err != nil {
		return err
	}

	log.WithFields(log.Fields{
		"volume_id": volume.ID,
	}).Info("Attaching volume")

	path, err := findDevice(volume.ID)
	if err != nil {
		return err
	}

	instanceUUID, err := t.currentInstanceUUID(ctx)
	if err != nil {
		return err
	}

	if path == "" {

		log.WithFields(log.Fields{
			"instance_uuid": instanceUUID,
		}).Info("Detected instance UUID, attaching volume...")

		t.attachmentRequested = true
		_, err = volumeattach.Create(ctx, t.ClientSet.Compute, instanceUUID, volumeattach.CreateOpts{
			VolumeID: volume.ID,
		}).Extract()
		if err != nil {
			return err
		}

		timeoutTimer := time.After(2 * time.Minute)
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timeoutTimer:
				return errors.New("timed out waiting for volume to attach")
			case <-ticker.C:
				devicePath, err := findDevice(volume.ID)
				if err != nil {
					return err
				}

				if devicePath != "" {
					log.WithFields(log.Fields{
						"volume_id": volume.ID,
						"device":    devicePath,
					}).Info("Device found")

					return nil
				}

				log.WithFields(log.Fields{
					"volume_id": volume.ID,
				}).Info("Device for volume not found, checking again...")
			}
		}
	}

	return nil
}

func requestedOSType(option, guestID string) string {
	if option != "auto" {
		return option
	}
	if vmware.IsWindowsGuest(guestID) {
		return "windows"
	}
	return "linux"
}

func (t *OpenStack) reconcileOSType(ctx context.Context, volume *volumes.Volume) error {
	option, _ := ctx.Value("osType").(string)
	if option == "" {
		return nil
	}
	var guestID string
	if option == "auto" {
		var vm mo.VirtualMachine
		if err := t.VirtualMachine.Properties(ctx, t.VirtualMachine.Reference(), []string{"config.guestId"}, &vm); err != nil {
			return err
		}
		guestID = vm.Config.GuestId
	}
	osType := requestedOSType(option, guestID)
	if volume.VolumeImageMetadata["os_type"] == osType {
		return nil
	}
	return volumes.SetImageMetadata(ctx, t.ClientSet.BlockStorage, volume.ID, volumes.ImageMetadataOpts{
		Metadata: map[string]string{"os_type": osType},
	}).ExtractErr()
}

func (t *OpenStack) ensureVolumeBusMetadata(ctx context.Context, volume *volumes.Volume, opts *VolumeCreateOpts) error {
	metadata := map[string]string{"hw_disk_bus": "virtio"}
	if opts.BusType == "scsi" {
		metadata["hw_disk_bus"] = "scsi"
		metadata["hw_scsi_model"] = "virtio-scsi"
	}
	needsUpdate := false
	for key, value := range metadata {
		if volume.VolumeImageMetadata[key] != value {
			needsUpdate = true
			break
		}
	}
	if needsUpdate {
		if err := volumes.SetImageMetadata(ctx, t.ClientSet.BlockStorage, volume.ID, volumes.ImageMetadataOpts{
			Metadata: metadata,
		}).ExtractErr(); err != nil {
			return err
		}
		if volume.VolumeImageMetadata == nil {
			volume.VolumeImageMetadata = make(map[string]string, len(metadata))
		}
		for key, value := range metadata {
			volume.VolumeImageMetadata[key] = value
		}
	}
	if opts.BusType != "scsi" {
		if _, ok := volume.VolumeImageMetadata["hw_scsi_model"]; ok {
			if err := t.unsetVolumeImageMetadata(ctx, volume.ID, "hw_scsi_model"); err != nil {
				return err
			}
			delete(volume.VolumeImageMetadata, "hw_scsi_model")
		}
	}
	return nil
}

func (t *OpenStack) unsetVolumeImageMetadata(ctx context.Context, volumeID, key string) error {
	body := map[string]any{
		"os-unset_image_metadata": map[string]string{
			"key": key,
		},
	}
	resp, err := t.ClientSet.BlockStorage.Post(
		ctx,
		t.ClientSet.BlockStorage.ServiceURL("volumes", volumeID, "action"),
		body,
		nil,
		&gophercloud.RequestOpts{OkCodes: []int{200}},
	)
	_, _, err = gophercloud.ParseResponse(resp, err)
	return err
}

func (t *OpenStack) createVolume(ctx context.Context, opts *VolumeCreateOpts, metadata map[string]string) (*volumes.Volume, error) {
	log.Info("Creating new volume")
	volume, err := volumes.Create(ctx, t.ClientSet.BlockStorage, volumes.CreateOpts{
		Name:             DiskLabel(t.VirtualMachine, t.Disk),
		Size:             int(math.Ceil(float64(t.Disk.CapacityInBytes) / 1024 / 1024 / 1024)),
		AvailabilityZone: opts.AvailabilityZone,
		VolumeType:       opts.VolumeType,
		Metadata:         metadata,
	}, nil).Extract()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	err = volumes.WaitForStatus(ctx, t.ClientSet.BlockStorage, volume.ID, "available")
	if err != nil {
		return nil, errors.Join(errors.New("timed out waiting for volume to be available"), err)
	}

	return volume, nil
}

func (t *OpenStack) GetPath(ctx context.Context) (string, error) {
	volumeID, err := t.VolumeID(ctx)
	if err != nil {
		return "", err
	}

	devicePath, err := findDevice(volumeID)
	if err != nil {
		return "", err
	}

	return devicePath, nil
}

// Retain the identity used to attach a volume so cleanup does not depend on a
// fresh metadata response after a long copy or an interrupted attachment.
func (t *OpenStack) currentInstanceUUID(ctx context.Context) (string, error) {
	if t.instanceUUID == "" {
		id, err := openstack.GetCurrentInstanceUUID(ctx)
		if err != nil {
			return "", err
		}
		t.instanceUUID = id
	}
	return t.instanceUUID, nil
}

func (t *OpenStack) Disconnect(ctx context.Context) error {
	volume, err := t.ClientSet.GetVolumeForDisk(ctx, t.VirtualMachine, t.Disk)
	if errors.Is(err, openstack.ErrorVolumeNotFound) {
		return nil
	} else if err != nil {
		return err
	}

	if len(volume.Attachments) == 0 && volume.Status == "available" && !t.attachmentRequested {
		return nil
	}
	instanceUUID, err := t.currentInstanceUUID(ctx)
	if err != nil {
		return err
	}
	owned := false
	for _, attachment := range volume.Attachments {
		if attachment.ServerID == instanceUUID {
			owned = true
			break
		}
	}
	// Nova can have an attachment record before Cinder exposes it.
	if !owned && (t.attachmentRequested || len(volume.Attachments) == 0) {
		pages, err := volumeattach.List(t.ClientSet.Compute, instanceUUID).AllPages(ctx)
		if err != nil {
			return err
		}
		attachments, err := volumeattach.ExtractVolumeAttachments(pages)
		if err != nil {
			return err
		}
		for _, attachment := range attachments {
			if attachment.VolumeID == volume.ID {
				owned = true
				break
			}
		}
	}
	if owned {
		if err := volumeattach.Delete(ctx, t.ClientSet.Compute, instanceUUID, volume.ID).ExtractErr(); err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
			return err
		}
		waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err := volumes.WaitForStatus(waitCtx, t.ClientSet.BlockStorage, volume.ID, "available"); err != nil {
			return errors.Join(errors.New("timed out waiting for volume to be available"), err)
		}
		t.attachmentRequested = false
		return nil
	}
	// Nova may already have cleared its attachment record while Cinder is still
	// finishing detach; wait for the volume to become available before returning.
	if volume.Status == "detaching" && (t.attachmentRequested || len(volume.Attachments) == 0) {
		waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err := volumes.WaitForStatus(waitCtx, t.ClientSet.BlockStorage, volume.ID, "available"); err != nil {
			return errors.Join(errors.New("timed out waiting for volume to be available"), err)
		}
		t.attachmentRequested = false
		return nil
	}

	return nil
}

func (t *OpenStack) Exists(ctx context.Context) (bool, error) {
	_, err := t.ClientSet.GetVolumeForDisk(ctx, t.VirtualMachine, t.Disk)
	if errors.Is(err, openstack.ErrorVolumeNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	return true, nil
}

func (t *OpenStack) GetCurrentChangeID(ctx context.Context) (*vmware.ChangeID, error) {
	volume, err := t.ClientSet.GetVolumeForDisk(ctx, t.VirtualMachine, t.Disk)
	if errors.Is(err, openstack.ErrorVolumeNotFound) {
		return &vmware.ChangeID{}, nil
	} else if err != nil {
		return nil, err
	}

	if changeID, ok := volume.Metadata["change_id"]; ok {
		return vmware.ParseChangeID(changeID)
	}

	return &vmware.ChangeID{}, nil
}

func (t *OpenStack) WriteChangeID(ctx context.Context, changeID *vmware.ChangeID) error {
	volume, err := t.ClientSet.GetVolumeForDisk(ctx, t.VirtualMachine, t.Disk)
	if errors.Is(err, openstack.ErrorVolumeNotFound) {
		return nil
	} else if err != nil {
		return err
	}

	if volume.Metadata == nil {
		volume.Metadata = make(map[string]string)
	}
	volume.Metadata["change_id"] = changeID.Value

	_, err = volumes.Update(ctx, t.ClientSet.BlockStorage, volume.ID, volumes.UpdateOpts{
		Metadata: volume.Metadata,
	}).Extract()

	return err
}
