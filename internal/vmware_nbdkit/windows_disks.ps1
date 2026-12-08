$ErrorActionPreference = 'Stop'
# Enumerate present disk interfaces directly via SetupAPI so discovery works on
# Server 2008 R2 through 2025 without the Storage PowerShell module, and covers
# basic disks, dynamic disks, and Storage Spaces physical pool members.
Add-Type @'
using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Text;
using Microsoft.Win32.SafeHandles;

public static class MigratekitConvertedDisk {
    const uint DIGCF_PRESENT = 0x02;
    const uint DIGCF_DEVICEINTERFACE = 0x10;
    const int ERROR_INSUFFICIENT_BUFFER = 122;
    const int ERROR_NO_MORE_ITEMS = 259;
    const uint GENERIC_READ_WRITE = 0xc0000000;
    const uint FILE_SHARE_ALL = 7;
    const uint OPEN_EXISTING = 3;
    const uint IOCTL_STORAGE_QUERY_PROPERTY = 0x2d1400;
    const uint IOCTL_DISK_GET_DISK_ATTRIBUTES = 0x700f0;
    const uint IOCTL_DISK_SET_DISK_ATTRIBUTES = 0x7c0f4;
    const ulong OFFLINE_AND_READONLY_MASK = 3;

    static readonly Guid GUID_DEVINTERFACE_DISK = new Guid("53f56307-b6bf-11d0-94f2-00a0c91efb8b");

    [StructLayout(LayoutKind.Sequential)]
    struct SP_DEVICE_INTERFACE_DATA {
        public uint cbSize;
        public Guid InterfaceClassGuid;
        public uint Flags;
        public IntPtr Reserved;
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

    static List<string> EnumerateDiskPaths() {
        var paths = new List<string>();
        Guid diskGuid = GUID_DEVINTERFACE_DISK;
        IntPtr infoSet = SetupDiGetClassDevs(ref diskGuid, IntPtr.Zero, IntPtr.Zero, DIGCF_PRESENT | DIGCF_DEVICEINTERFACE);
        if (infoSet == new IntPtr(-1)) {
            throw new Win32Exception(Marshal.GetLastWin32Error());
        }
        try {
            uint index = 0;
            while (true) {
                var ifData = new SP_DEVICE_INTERFACE_DATA();
                ifData.cbSize = (uint)Marshal.SizeOf(typeof(SP_DEVICE_INTERFACE_DATA));
                if (!SetupDiEnumDeviceInterfaces(infoSet, IntPtr.Zero, ref diskGuid, index, ref ifData)) {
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
        return paths;
    }

    static SafeFileHandle Open(string path, uint access) {
        var handle = CreateFile(path, access, FILE_SHARE_ALL, IntPtr.Zero, OPEN_EXISTING, 0, IntPtr.Zero);
        if (handle.IsInvalid) {
            int error = Marshal.GetLastWin32Error();
            handle.Dispose();
            throw new Win32Exception(error);
        }
        return handle;
    }

    static byte[] Query(SafeFileHandle handle, uint code, byte[] input, uint size, out uint returned) {
        var output = new byte[size];
        if (!DeviceIoControl(handle, code, input, input == null ? 0 : (uint)input.Length, output, size, out returned, IntPtr.Zero)) {
            throw new Win32Exception(Marshal.GetLastWin32Error());
        }
        return output;
    }

    static string Serial(SafeFileHandle handle) {
        uint returned;
        var descriptor = Query(handle, IOCTL_STORAGE_QUERY_PROPERTY, new byte[12], 4096, out returned);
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
        var data = Query(handle, IOCTL_DISK_GET_DISK_ATTRIBUTES, null, 16, out returned);
        if (returned < 16) {
            throw new InvalidOperationException("Incomplete disk attributes");
        }
        return BitConverter.ToUInt64(data, 8);
    }

    static bool EnsureOnline(string path, string expected) {
        using (var handle = Open(path, 0)) {
            if (!String.Equals(Serial(handle), expected, StringComparison.OrdinalIgnoreCase)) {
                return false;
            }
            if ((Attributes(handle) & OFFLINE_AND_READONLY_MASK) == 0) {
                return true;
            }
        }
        using (var handle = Open(path, GENERIC_READ_WRITE)) {
            if (!String.Equals(Serial(handle), expected, StringComparison.OrdinalIgnoreCase)) {
                return false;
            }
            if ((Attributes(handle) & OFFLINE_AND_READONLY_MASK) == 0) {
                return true;
            }
            // SET_DISK_ATTRIBUTES: persist only OFFLINE and READ_ONLY changes.
            // Other attributes, including storage-pool management, are preserved.
            var input = new byte[40];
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

    public static string[] EnsureAllOnline(string[] expectedSerials) {
        var bySerial = new Dictionary<string, List<string>>(StringComparer.OrdinalIgnoreCase);
        foreach (string path in EnumerateDiskPaths()) {
            try {
                using (var handle = Open(path, 0)) {
                    string serial = Serial(handle);
                    if (String.IsNullOrEmpty(serial)) {
                        continue;
                    }
                    List<string> matches;
                    if (!bySerial.TryGetValue(serial, out matches)) {
                        matches = new List<string>();
                        bySerial[serial] = matches;
                    }
                    matches.Add(path);
                }
            } catch {
                // A disk interface may still be settling during early boot.
            }
        }

        var remaining = new List<string>();
        foreach (string expected in expectedSerials) {
            List<string> matches;
            if (!bySerial.TryGetValue(expected, out matches) || matches.Count == 0) {
                remaining.Add(expected);
                continue;
            }
            if (matches.Count > 1) {
                throw new InvalidOperationException("Ambiguous converted disk serial: " + expected);
            }
            if (!EnsureOnline(matches[0], expected)) {
                remaining.Add(expected);
            }
        }
        return remaining.ToArray();
    }
}
'@

$remaining = @(__MIGRATEKIT_VOLUME_SERIALS__)
$lastError = $null
for ($attempt = 0; $attempt -lt 60 -and $remaining.Count -gt 0; $attempt++) {
    try {
        $remaining = @([MigratekitConvertedDisk]::EnsureAllOnline([string[]]$remaining))
        $lastError = $null
    } catch [InvalidOperationException] {
        if ($_.Exception.Message -like 'Ambiguous*') {
            throw
        }
        $lastError = $_
    } catch {
        $lastError = $_
    }
    if ($remaining.Count -gt 0) {
        Start-Sleep -Seconds 2
    }
}
if ($remaining.Count -gt 0) {
    if ($lastError) {
        throw $lastError
    }
    throw ('Converted volumes were not discovered during firstboot: ' + ($remaining -join ', '))
}
