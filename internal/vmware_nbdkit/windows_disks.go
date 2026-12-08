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

// virt-v2v invokes Windows --firstboot files via `call "%%~nf"` (quoted and
// without .bat) under EnableDelayedExpansion, and runs String.unix2dos on the
// content. Keep the template LF-only, disable delayed expansion, resolve %~f0
// inside a subroutine so cmd.exe always supplies the canonical path with .bat,
// and slice the PowerShell body by marker via an environment variable.
const windowsFirstbootBatchHeader = "@echo off\n" +
	"setlocal DisableDelayedExpansion\n" +
	"call :run\n" +
	"endlocal & exit /b %errorlevel%\n" +
	":run\n" +
	"set \"MIGRATEKIT_SCRIPT=%~f0\"\n" +
	`"%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -Command "$s=[IO.File]::ReadAllText($env:MIGRATEKIT_SCRIPT);&([ScriptBlock]::Create($s.Substring($s.IndexOf('#__MIGRATEKIT_'+'PS__'))))"` + "\n" +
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
