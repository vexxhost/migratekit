package vmware_nbdkit

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"github.com/vexxhost/migratekit/internal/target"
	"github.com/vexxhost/migratekit/internal/vmware"
	"github.com/vmware/govmomi/vim25/mo"
)

//go:embed windows_disks.ps1
var windowsOnlineDisksScript string

// virt-v2v converts LF to CRLF via String.unix2dos when writing Windows
// --firstboot files, so keep the template LF-only to avoid \r\r\n endings.
// Extract the embedded PowerShell body by marker rather than line count.
const windowsFirstbootBatchHeader = "@echo off\n" +
	`powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -Command "$s=[IO.File]::ReadAllText('%~f0');&([ScriptBlock]::Create($s.Substring($s.IndexOf('#__MIGRATEKIT_'+'PS__'))))"` + "\n" +
	"exit /b %errorlevel%\n"

// The conversion tool's default firstboot hook selects disks by a VirtIO name.
// VirtIO SCSI disks can instead have a QEMU name. Select only the Cinder serials
// belonging to this conversion so that unrelated SAN disks keep their policy.
func (s *NbdkitServers) windowsDiskFirstbootScript(ctx context.Context, targets []*migrationTarget) (string, error) {
	opts, _ := ctx.Value("volumeCreateOpts").(*target.VolumeCreateOpts)
	if opts == nil || opts.BusType != "scsi" || len(targets) <= 1 {
		return "", nil
	}
	isWindows, err := s.isWindowsGuest(ctx)
	if err != nil || !isWindows {
		return "", err
	}
	ids := make([]string, 0, len(targets))
	for _, mt := range targets {
		destination, ok := mt.Target.(*target.OpenStack)
		if !ok {
			return "", fmt.Errorf("Windows disk setup requires OpenStack volume identities")
		}
		volumeID, err := destination.VolumeID(ctx)
		if err != nil {
			return "", err
		}
		ids = append(ids, volumeID)
	}
	return renderWindowsOnlineDisksBatch(ids), nil
}

func (s *NbdkitServers) isWindowsGuest(ctx context.Context) (bool, error) {
	osType, _ := ctx.Value("osType").(string)
	if osType != "" && !strings.EqualFold(osType, "auto") {
		return strings.EqualFold(osType, "windows"), nil
	}
	var vm mo.VirtualMachine
	if err := s.VirtualMachine.Properties(ctx, s.VirtualMachine.Reference(), []string{"config.guestId"}, &vm); err != nil {
		return false, err
	}
	if vm.Config == nil {
		return false, nil
	}
	return vmware.IsWindowsGuest(vm.Config.GuestId), nil
}

func renderWindowsOnlineDisksBatch(ids []string) string {
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = "'" + strings.ReplaceAll(id, "'", "''") + "'"
	}
	body := strings.ReplaceAll(windowsOnlineDisksScript, "\r\n", "\n")
	body = strings.Replace(body, "__MIGRATEKIT_VOLUME_SERIALS__", strings.Join(quoted, ","), 1)
	return windowsFirstbootBatchHeader + body
}
