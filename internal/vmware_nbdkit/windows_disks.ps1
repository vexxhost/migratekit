#__MIGRATEKIT_PS__
$ErrorActionPreference = 'Stop'
# Enumerate present disk interfaces directly via SetupAPI (including hidden
# Storage Spaces pool members) and optionally supplement with Get-PhysicalDisk
# when the Storage module is present. This works from Server 2008 R2 through
# Server 2025 and covers basic disks, dynamic disks, and Storage Spaces pools.
Add-Type @'
using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Text;
using Microsoft.Win32.SafeHandles;

public sealed class MigratekitOnlineResult {
    public string[] Remaining;
    public Dictionary<string, string> Errors;
}

public static class MigratekitConvertedDisk {
    const uint DIGCF_PRESENT = 0x02;
    const uint DIGCF_DEVICEINTERFACE = 0x10;
    const int ERROR_INSUFFICIENT_BUFFER = 122;
    const int ERROR_NO_MORE_ITEMS = 259;
    const uint GENERIC_READ_WRITE = 0xc0000000;
    const uint FILE_SHARE_ALL = 7;
    const uint OPEN_EXISTING = 3;
    const uint IOCTL_STORAGE_GET_DEVICE_NUMBER = 0x2d1080;
    const uint IOCTL_STORAGE_QUERY_PROPERTY = 0x2d1400;
    const uint IOCTL_DISK_GET_DISK_ATTRIBUTES = 0x700f0;
    const uint IOCTL_DISK_SET_DISK_ATTRIBUTES = 0x7c0f4;
    const ulong OFFLINE_AND_READONLY_MASK = 3;

    static readonly Guid GUID_DEVINTERFACE_DISK = new Guid("53f56307-b6bf-11d0-94f2-00a0c91efb8b");
    static readonly Guid GUID_DEVINTERFACE_HIDDEN_DISK = new Guid("7fccc86c-228a-40ad-8a58-f590af7bfdce");

    [StructLayout(LayoutKind.Sequential)]
    struct SP_DEVICE_INTERFACE_DATA {
        public uint cbSize;
        public Guid InterfaceClassGuid;
        public uint Flags;
        public IntPtr Reserved;
    }

    struct DiskCandidate {
        public string Path;
        public bool HasDeviceNumber;
    }

    [DllImport("setupapi.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    static extern IntPtr SetupDiGetClassDevs(ref Guid classGuid, IntPtr enumerator, IntPtr hwndParent, uint flags);

    [DllImport("setupapi.dll", SetLastError = true)]
    static extern bool SetupDiEnumDeviceInterfaces(IntPtr infoSet, IntPtr devInfo, ref Guid classGuid, uint memberIndex, ref SP_DEVICE_INTERFACE_DATA ifData);

    [DllImport("setupapi.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    static extern bool SetupDiGetDeviceInterfaceDetail(IntPtr infoSet, ref SP_DEVICE_INTERFACE_DATA ifData, IntPtr detail, uint detailSize, out uint requiredSize, IntPtr devInfo);

    [DllImport("setupapi.dll", SetLastError = true)]
    static extern bool SetupDiDestroyDeviceInfoList(IntPtr infoSet);

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    static extern SafeFileHandle CreateFile(string path, uint access, uint share, IntPtr security, uint creation, uint flags, IntPtr template);

    [DllImport("kernel32.dll", SetLastError = true)]
    static extern bool DeviceIoControl(SafeFileHandle handle, uint code, byte[] input, uint inputSize, byte[] output, uint outputSize, out uint returned, IntPtr overlapped);

    static void EnumerateInterfacePaths(Guid interfaceGuid, List<string> paths) {
        Guid guid = interfaceGuid;
        IntPtr infoSet = SetupDiGetClassDevs(ref guid, IntPtr.Zero, IntPtr.Zero, DIGCF_PRESENT | DIGCF_DEVICEINTERFACE);
        if (infoSet == new IntPtr(-1)) {
            throw new Win32Exception(Marshal.GetLastWin32Error());
        }
        try {
            uint index = 0;
            while (true) {
                SP_DEVICE_INTERFACE_DATA ifData = new SP_DEVICE_INTERFACE_DATA();
                ifData.cbSize = (uint)Marshal.SizeOf(typeof(SP_DEVICE_INTERFACE_DATA));
                if (!SetupDiEnumDeviceInterfaces(infoSet, IntPtr.Zero, ref guid, index, ref ifData)) {
                    int err = Marshal.GetLastWin32Error();
                    if (err == ERROR_NO_MORE_ITEMS) {
                        break;
                    }
                    throw new Win32Exception(err);
                }
                index++;

                uint requiredSize = 0;
                SetupDiGetDeviceInterfaceDetail(infoSet, ref ifData, IntPtr.Zero, 0, out requiredSize, IntPtr.Zero);
                int sizeErr = Marshal.GetLastWin32Error();
                if (sizeErr != ERROR_INSUFFICIENT_BUFFER || requiredSize < 8) {
                    continue;
                }

                IntPtr buf = Marshal.AllocHGlobal((int)requiredSize);
                try {
                    Marshal.WriteInt32(buf, IntPtr.Size == 8 ? 8 : 6);
                    if (!SetupDiGetDeviceInterfaceDetail(infoSet, ref ifData, buf, requiredSize, out requiredSize, IntPtr.Zero)) {
                        continue;
                    }
                    string path = Marshal.PtrToStringUni(new IntPtr(buf.ToInt64() + 4));
                    if (!String.IsNullOrEmpty(path)) {
                        paths.Add(path);
                    }
                } finally {
                    Marshal.FreeHGlobal(buf);
                }
            }
        } finally {
            SetupDiDestroyDeviceInfoList(infoSet);
        }
    }

    static SafeFileHandle Open(string path, uint access) {
        SafeFileHandle handle = CreateFile(path, access, FILE_SHARE_ALL, IntPtr.Zero, OPEN_EXISTING, 0, IntPtr.Zero);
        if (handle.IsInvalid) {
            int error = Marshal.GetLastWin32Error();
            handle.Dispose();
            throw new Win32Exception(error);
        }
        return handle;
    }

    static byte[] Query(SafeFileHandle handle, uint code, byte[] input, uint size, out uint returned) {
        byte[] output = new byte[size];
        if (!DeviceIoControl(handle, code, input, input == null ? 0 : (uint)input.Length, output, size, out returned, IntPtr.Zero)) {
            throw new Win32Exception(Marshal.GetLastWin32Error());
        }
        return output;
    }

    static string DeviceIdentity(SafeFileHandle handle, string fallbackPath, out bool hasDeviceNumber) {
        hasDeviceNumber = false;
        try {
            uint returned;
            byte[] data = Query(handle, IOCTL_STORAGE_GET_DEVICE_NUMBER, null, 12, out returned);
            if (returned >= 8) {
                uint deviceType = BitConverter.ToUInt32(data, 0);
                uint deviceNumber = BitConverter.ToUInt32(data, 4);
                if (deviceNumber != uint.MaxValue) {
                    hasDeviceNumber = true;
                    return deviceType.ToString() + ":" + deviceNumber.ToString();
                }
            }
        } catch {
            // Fall back to the device path when device-number query is unsupported.
        }
        return fallbackPath;
    }

    static string Serial(SafeFileHandle handle) {
        uint returned;
        byte[] descriptor = Query(handle, IOCTL_STORAGE_QUERY_PROPERTY, new byte[12], 4096, out returned);
        if (returned < 28) {
            return "";
        }
        uint offset = BitConverter.ToUInt32(descriptor, 24);
        if (offset == 0 || offset >= returned) {
            return "";
        }
        int end = (int)offset;
        while (end < returned && descriptor[end] != 0) {
            end++;
        }
        return Encoding.ASCII.GetString(descriptor, (int)offset, end - (int)offset).Trim();
    }

    static ulong Attributes(SafeFileHandle handle) {
        uint returned;
        byte[] data = Query(handle, IOCTL_DISK_GET_DISK_ATTRIBUTES, null, 16, out returned);
        if (returned < 16) {
            throw new InvalidOperationException("Incomplete disk attributes");
        }
        return BitConverter.ToUInt64(data, 8);
    }

    static bool EnsureOnline(string path, string expected) {
        using (SafeFileHandle handle = Open(path, 0)) {
            if (!String.Equals(Serial(handle), expected, StringComparison.OrdinalIgnoreCase)) {
                return false;
            }
            if ((Attributes(handle) & OFFLINE_AND_READONLY_MASK) == 0) {
                return true;
            }
        }
        using (SafeFileHandle handle = Open(path, GENERIC_READ_WRITE)) {
            if (!String.Equals(Serial(handle), expected, StringComparison.OrdinalIgnoreCase)) {
                return false;
            }
            if ((Attributes(handle) & OFFLINE_AND_READONLY_MASK) == 0) {
                return true;
            }
            // SET_DISK_ATTRIBUTES: persist only OFFLINE and READ_ONLY changes.
            // Other attributes, including storage-pool management, are preserved.
            byte[] input = new byte[40];
            Array.Copy(BitConverter.GetBytes((uint)40), 0, input, 0, 4);
            input[4] = 1;
            Array.Copy(BitConverter.GetBytes(OFFLINE_AND_READONLY_MASK), 0, input, 16, 8);
            uint returned;
            if (!DeviceIoControl(handle, IOCTL_DISK_SET_DISK_ATTRIBUTES, input, 40, null, 0, out returned, IntPtr.Zero)) {
                throw new Win32Exception(Marshal.GetLastWin32Error());
            }
            if ((Attributes(handle) & OFFLINE_AND_READONLY_MASK) != 0) {
                throw new InvalidOperationException("Converted disk is still offline or read-only");
            }
            return true;
        }
    }

    public static MigratekitOnlineResult EnsureAllOnline(string[] expectedSerials, string[] extraPaths) {
        List<string> candidatePaths = new List<string>();
        EnumerateInterfacePaths(GUID_DEVINTERFACE_DISK, candidatePaths);
        try {
            EnumerateInterfacePaths(GUID_DEVINTERFACE_HIDDEN_DISK, candidatePaths);
        } catch {
            // Hidden-disk interface is unavailable on Windows versions older than 8.1/2012 R2.
        }
        if (extraPaths != null) {
            for (int i = 0; i < extraPaths.Length; i++) {
                if (!String.IsNullOrEmpty(extraPaths[i])) {
                    candidatePaths.Add(extraPaths[i]);
                }
            }
        }

        Dictionary<string, string> seenDevices = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        Dictionary<string, List<DiskCandidate>> bySerial = new Dictionary<string, List<DiskCandidate>>(StringComparer.OrdinalIgnoreCase);
        for (int i = 0; i < candidatePaths.Count; i++) {
            string path = candidatePaths[i];
            try {
                using (SafeFileHandle handle = Open(path, 0)) {
                    bool hasDeviceNumber;
                    string identity = DeviceIdentity(handle, path, out hasDeviceNumber);
                    if (seenDevices.ContainsKey(identity)) {
                        continue;
                    }
                    seenDevices[identity] = path;

                    string serial = Serial(handle);
                    if (String.IsNullOrEmpty(serial)) {
                        continue;
                    }
                    List<DiskCandidate> matches;
                    if (!bySerial.TryGetValue(serial, out matches)) {
                        matches = new List<DiskCandidate>();
                        bySerial[serial] = matches;
                    }
                    DiskCandidate candidate = new DiskCandidate();
                    candidate.Path = path;
                    candidate.HasDeviceNumber = hasDeviceNumber;
                    matches.Add(candidate);
                }
            } catch {
                // A disk interface may still be settling during early boot.
            }
        }

        List<string> remaining = new List<string>();
        Dictionary<string, string> errors = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        for (int i = 0; i < expectedSerials.Length; i++) {
            string expected = expectedSerials[i];
            List<DiskCandidate> matches;
            if (!bySerial.TryGetValue(expected, out matches) || matches.Count == 0) {
                remaining.Add(expected);
                continue;
            }
            if (matches.Count > 1) {
                int confirmed = 0;
                for (int j = 0; j < matches.Count; j++) {
                    if (matches[j].HasDeviceNumber) {
                        confirmed++;
                    }
                }
                if (confirmed > 1) {
                    throw new InvalidOperationException("Ambiguous converted disk serial: " + expected);
                }
                // One alias may have transiently failed IOCTL_STORAGE_GET_DEVICE_NUMBER;
                // retry rather than immediately failing on an unconfirmed collision.
                errors[expected] = "Ambiguous converted disk serial: " + expected;
                remaining.Add(expected);
                continue;
            }
            try {
                if (!EnsureOnline(matches[0].Path, expected)) {
                    remaining.Add(expected);
                }
            } catch (Exception ex) {
                errors[expected] = ex.Message;
                remaining.Add(expected);
            }
        }

        MigratekitOnlineResult result = new MigratekitOnlineResult();
        result.Remaining = remaining.ToArray();
        result.Errors = errors;
        return result;
    }
}
'@

$remaining = @(__MIGRATEKIT_VOLUME_SERIALS__)
$errorsBySerial = @{}
$lastError = $null
for ($attempt = 0; $attempt -lt 60 -and $remaining.Count -gt 0; $attempt++) {
    $extraPaths = @()
    if (Get-Command -Name Get-PhysicalDisk -ErrorAction SilentlyContinue) {
        try {
            $extraPaths = @(Get-PhysicalDisk | Where-Object { $_.DeviceID -match '^\d+$' } | ForEach-Object { '\\.\PhysicalDrive' + $_.DeviceID })
        } catch {
            # Storage Management Provider may still be starting during early boot.
        }
    }
    try {
        $result = [MigratekitConvertedDisk]::EnsureAllOnline([string[]]$remaining, [string[]]$extraPaths)
        $remaining = @($result.Remaining)
        if ($result.Errors) {
            foreach ($key in $result.Errors.Keys) {
                $errorsBySerial[$key] = $result.Errors[$key]
            }
        }
    } catch {
        $inner = $_.Exception.InnerException
        if (($inner -is [System.InvalidOperationException] -and $inner.Message -like 'Ambiguous*') -or ($_.Exception -is [System.InvalidOperationException] -and $_.Exception.Message -like 'Ambiguous*')) {
            throw
        }
        $lastError = $_.Exception.Message
    }
    if ($remaining.Count -gt 0 -and $attempt -lt 59) {
        Start-Sleep -Seconds 2
    }
}
if ($remaining.Count -gt 0) {
    $details = @()
    foreach ($id in $remaining) {
        if ($errorsBySerial.ContainsKey($id)) {
            $details += ($id + ': ' + $errorsBySerial[$id])
        }
    }
    if ($details.Count -gt 0) {
        throw ('Failed to bring converted volumes online: ' + ($details -join '; '))
    }
    if ($lastError) {
        throw ('Failed to bring converted volumes online (' + ($remaining -join ', ') + '): ' + $lastError)
    }
    throw ('Converted volumes were not discovered during firstboot: ' + ($remaining -join ', '))
}
