# migratekit

Migratekit is a CLI tool which can help you to migrate your virtual machines
from VMware to OpenStack in a near-zero downtime.  The goal of this project
is to allow you to move as much data as possible online and only have a short
downtime window to complete the migration.

## How it works

Migratekit has two phases that it operates in to allow you to migrate your
virtual machine with almost no downtime which are documented below.

These phases allow you to move data online as much as possible and have a
final cutover phase which takes the virtual machine offline for a short
period of time to complete the migration.

### Migration phase

You will generally run as many migration cycles as you need, they will run
without any downtime to the virtual machine.

On your first migration cycle, Migratekit will do a full copy of the virtual
machine to the OpenStack cloud.  On subsequent migration cycles, Migratekit
will only copy the changes that have been made to the virtual machine since the
last migration cycle.

### Cutover phase

Once you are ready to cut over to the OpenStack cloud, you will run the cutover
phase.  This will ensure all of the matching resources such as Neutron ports
exist on the cloud, do a final sync of the virtual machine, power it off inside
of VMware, execute a final sync, and then build a new virtual machine on the
OpenStack cloud using the same volumes as the original virtual machine.

## Usage

The easiest supported way of running Migratekit is by using the Docker image,
which bundles OpenVDDK and needs no separate VDDK download or library volume
mount.

> [!NOTE]
> At the moment, Migratekit only supports VMware hypervisors that expose an API
> endpoint.  If you see the following error message, it means that Migratekit
> does not support your VMware hypervisor:
>
> ```
> Error: ServerFaultCode: Current license or ESXi version prohibits execution of the requested operation.
> ```

### Using OpenVDDK

[OpenVDDK](https://github.com/openvddk/openvddk) is an independent, Apache-2.0
implementation of the VDDK read interface. The default `main` image bundles
OpenVDDK 0.7.5 for Linux x86-64, with a pinned release checksum. It uses the
existing nbdkit VDDK plugin for full copies and CBT incremental replication.

The migration and cutover commands below use the bundled library automatically.
Mounting another library at `/usr/lib64/vmware-vix-disklib` overrides the bundled
copy; only do this when choosing to use VMware VDDK instead.

OpenVDDK's network reads require
`VirtualMachine.Provisioning.GetVmFiles` (Allow virtual machine download) for
NFC tickets, plus `Datastore.Browse` and `Datastore.FileManagement` for disk
descriptors. These permissions are included in the account table below.

To build the default image locally with Docker BuildKit:

```bash
docker buildx build --platform linux/amd64 --load -t migratekit:local .
```

The bundled kit, including its license, notices, SBOM and administrative tool,
is under `/usr/lib64/vmware-vix-disklib/`. Its `lib64` link points to the kit's
`lib` directory, matching the library layout expected by nbdkit.

Migratekit uses NBDSSL with NBD as a fallback; OpenVDDK uses only those supported
transports from Migratekit's transport list. For NBDSSL, the ESXi certificate
must match the NFC ticket's thumbprint. NBD sends disk data without encryption.
Local VMDK file access, SAN transport and writing source disks are unsupported
by OpenVDDK. This image does not enable HotAdd. See the upstream
[requirements and known differences](https://github.com/openvddk/openvddk/blob/v0.7.5/evalkit/KNOWN-DIFFERENCES.md)
before choosing the library for a migration.

### Using VMware VDDK instead (optional)

To use VMware VDDK instead of the bundled OpenVDDK, download it from
the VMware website. You will need to create a developer account in order to
download the VDDK as well as accept the EULA.

1. Download [VMware Virtual Disk Development Kit (VDDK) 8.0.2 for Linux](https://developer.broadcom.com/sdks/vmware-virtual-disk-development-kit-vddk/8.0)
2. Once you've downloaded the file, you will need to extract the contents of the
   tarball to a directory on your system.
3. We recommend that you extract the contents of the tarball to `/usr/lib64/vmware-vix-disklib/`
   on your system. Add the following Docker option to override the bundled
   library, adjusting the host path if you extracted it elsewhere:

   ```bash
   -v /usr/lib64/vmware-vix-disklib/:/usr/lib64/vmware-vix-disklib:ro
   ```

### Configuring account for Migratekit

If you are using vCenter, you will need an account with at least the following permissions
to be able to use Migratekit:

| Privilege Name in the vSphere Client             | Purpose                                                            | Required On                   | Privilege Name in the API                          |
|--------------------------------------------------|--------------------------------------------------------------------|-------------------------------|----------------------------------------------------|
| Browse datastore                                 | Enable browsing of VM log files for troubleshooting snapshot issues. | Data stores                   | Datastore.Browse                                   |
| Low level file operations                        | Permit read/write/delete/rename operations in the datastore browser for snapshot troubleshooting. | Data stores                   | Datastore.FileManagement                           |
| Change Configuration - Advanced configuration | Acquire and release an exclusive per-VM migration lease. | Virtual machines | VirtualMachine.Config.AdvancedConfig |
| Change Configuration - Toggle disk change tracking | Enable or disable change tracking of VM disks to manage data changes between snapshots. | Virtual machines               | VirtualMachine.Config.ChangeTracking               |
| Change Configuration - Acquire disk lease        | Allow disk lease operations to read VM disks using the VMware vSphere Virtual Disk Development Kit (VDDK). | Virtual machines               | VirtualMachine.Config.DiskLease                    |
| Provisioning - Allow read-only disk access       | Enable read-only access to VM disks for data reading using the VDDK. | Virtual machines               | VirtualMachine.Provisioning.DiskRandomRead         |
| Provisioning - Allow disk access                 | Permit read access to VM disks for troubleshooting using the VDDK.  | Virtual machines               | VirtualMachine.Provisioning.DiskRandomAccess       |
| Provisioning - Allow virtual machine download    | Enable downloading of VM-related files to facilitate troubleshooting. | Root host or vCenter Server    | VirtualMachine.Provisioning.GetVmFiles             |
| Snapshot management                              | Facilitate Discovery, Software Inventory, and Dependency Mapping on VMs. | Virtual machines               | VirtualMachine.State.*                             |
| Guest operations                                 | Allow creation and management of VM snapshots for replication.      | Virtual machines               | VirtualMachine.GuestOperations.*                   |
| Interaction Power Off                            | Permit powering off the VM during migration to Migratekit.         | Virtual machines               | VirtualMachine.Interact.PowerOff                   |

### Protect the migration runner's root disk

Replication attaches destination volumes to the machine running Migratekit and
copies complete guest disks onto them. These copies retain the guest's partition
and filesystem identifiers, including labels and UUIDs. A Linux runner that
selects its root filesystem by an identifier also present on a copied guest disk
can boot that guest filesystem after a restart. Running Migratekit in Docker
does not isolate the host from the attached disks.

Before migrating Linux guests, ensure that the runner's bootloader, initramfs,
and `/etc/fstab` select its own root filesystem unambiguously while copied disks
are attached. Use identifiers unique to the runner or a stable device path
provided by its platform. Check both labels and UUIDs; choosing another disk
cloned from the same image does not necessarily give it a different identity.
Keep the guest's copied filesystem identifiers intact for its own boot.

If a runner starts the copied guest filesystem, stop the runner and confirm that
its previous migration workers have stopped. Identify and detach only the
replication volumes attached to that runner, then boot its own root disk and
correct its root-device selection before resuming migration. Keep the replication
volumes for recovery; detaching them does not require deleting their data.
Resume snapshot cleanup and migration recovery only after the previous worker
has stopped.

### Running Migratekit

Assuming that you already have Docker installed on your system, you can use the
following command to run the Migratekit Docker container:

> [!WARNING]
> Ubuntu Noble Numbat (24.04) LTS was released with additional restrictions on [unprivileged user namespaces](https://discourse.ubuntu.com/t/ubuntu-24-04-lts-noble-numbat-release-notes/39890#unprivileged-user-namespace-restrictions),
> we suggest either disabling them or using Ubuntu Jammy Jellyfish (22.04) LTS until a solution is found.

```bash
docker run -it --rm --privileged \
  --network host \
  -v /dev:/dev \
  --env-file <(env | grep OS_) \
  ghcr.io/vexxhost/migratekit:main \
  --help
```

If you want to get started with running your first migration cycle, you can run
it with the following command:

```bash
docker run -it --rm --privileged \
  --network host \
  -v /dev:/dev \
  --env-file <(env | grep OS_) \
  ghcr.io/vexxhost/migratekit:main \
  migrate \
  --vmware-endpoint vmware.local \
  --vmware-username username \
  --vmware-password password \
  --vmware-path /ha-datacenter/vm/migration-test
```

In the example above, you would run the migration cycle against a virtual machine
located at `/ha-datacenter/vm/migration-test` on the VMware endpoint `vmware.local`
(which can be both an ESXi host or a vCenter server).  The endpoint can also be
an IP address if you do not have a DNS entry for the endpoint.

You will also need to make sure you have all of your OpenStack environment variables
set in your environment before running the command so that Migratekit can connect
to the OpenStack cloud.

Once you've ran this command a few times and you're happy that you're ready to
cutover, you can run the following command to cutover to the OpenStack cloud:

```bash
docker run -it --rm --privileged \
  --network host \
  -v /dev:/dev \
  --env-file <(env | grep OS_) \
  ghcr.io/vexxhost/migratekit:main \
  cutover \
  --vmware-endpoint vmware.local \
  --vmware-username username \
  --vmware-password password \
  --vmware-path /ha-datacenter/vm/migration-test \
  --flavor b542cedb-d3b4-4446-a43f-5416711440ee \
  --network-mapping mac=00:0c:29:7d:2d:68,network-id=2a81f1b0-c1b8-48dd-bd8e-4d976608c06d,subnet-id=21a7110b-2ab2-4cc1-8372-8b552f7a4438,ip=192.168.2.20
```

TLS certificates of the vCenter endpoint are verified by default. If your vCenter
uses a self-signed certificate that is not trusted by the host, add
`--vmware-insecure` to skip verification. This disables protection against
man-in-the-middle attacks on the connection that carries the vCenter credentials,
so only use it on networks you trust.

You should run it with the same arguments, however, this time you will need to
specify the flavor that you want to use for the virtual machine on the OpenStack
cloud as well as the network mapping that you want to use for the virtual machine.

The network mapping allows Migratekit to know what network to attach the virtual
machine to on the OpenStack cloud, as well as the IP address that you want to
assign to the virtual machine since it cannot map this information from VMware.

The format of the network mapping is as follows:

- `mac`: The MAC address of the virtual interface on the virtual machine that you
         want to map to the OpenStack network (required).
- `network-id`: The UUID of the network that you want to attach the virtual machine
               to on the OpenStack cloud (required).
- `subnet-id`: The UUID of the subnet that you want to attach the virtual machine
               to on the OpenStack cloud (required).
- `ip`: The IP address that you want to assign to the virtual machine on the OpenStack
        cloud (optional, Neutron will assign an IP address if this is not specified).

You should ideally match the network mapping to the network that the virtual machine
is attached to on the VMware side to ensure that the virtual machine can communicate
with the network once it has been migrated to the OpenStack cloud.

You can use more than one network mapping in case your VMWare machine has more than one.

There are a few optional flags to define the following:
-  `--security-groups`: A comma separated list of security group UUIDs to apply
                       to the virtual machines port, if not supplied only the
                       'default' security group will be applied
-  `--volume-type`: Openstack volume type to be used for the block devices
-  `--availability-zone`: Opentack availabiity zone to be associated with both
                        block device and virtual machine
-  `--run-v2v`: A flag to disable the running of virt-v2v-in-place against the
              destination machine.  Should be disabled with caution as it may
              result in an unbootable instance. To disable flag must be passed
              with an =false e.g. `--run-v2v=false`
   `--disk-bus-type`: Flag to define volume disk bus type, currently only supports
                     scsi and virtio.
-   `--compression-method`: Compression method: skipz, zlib and none.
-   `--os-type`: Sets the "os_type" volume (image) metadata variable.
                 If set to "auto", it tries to recognize the correct operating
                 system via the VMware GuestId.
                 Valid values for the most OpenStack installations are "linux"
                 and "windows"
-   `--enable-qemu-guest-agent`: Sets the "hw_qemu_guest_agent" volume (image) metadata parameter to "yes".
-   `--config-drive`: (`cutover` only) Supplies destination metadata and network
                      configuration on a local config drive for guests that
                      support the OpenStack ConfigDrive datasource (such as
                      multi-interface cloud-init guests or networks with DHCP
                      disabled).

### Windows NIC teams

Converting VMware adapters to VirtIO can change their Windows interface
identities even when their MAC addresses are preserved. Existing Windows LBFO
teams can retain references to the old adapters and remain down. Mapping the
individual VMware NICs to OpenStack ports does not rebuild an LBFO team or
configure the team's addresses inside Windows.

Before cutover, record the team members and their physical MAC addresses,
teaming mode, load-balancing algorithm, active/standby policy, VLAN settings,
addresses, DNS servers and routes. Keep console access or a separate management
interface available for destination configuration. Useful inventory commands
include:

```powershell
Get-NetLbfoTeam
Get-NetLbfoTeamMember
Get-NetLbfoTeamNic
Get-NetAdapter -Physical
Get-NetIPConfiguration
Get-DnsClientServerAddress
Get-NetRoute
```

Map each physical source NIC to its intended destination port. Reserve any
team IP addresses against conflicting allocation, and configure the allowed
address pairs needed for the team's effective MAC and IP on every port that
may carry its traffic. Check the destination's support for guest teaming and
MAC changes, along with security groups and the selected teaming mode.

After cutover, keep the source powered off. Through the destination console,
identify the new physical adapters by MAC, remove stale team membership if
needed, recreate the team, and restore its recorded policy and IP/DNS/routes.
Review the exact adapter selection before changing it to preserve management
access. Migratekit does not automate these guest-specific changes.

Validate application traffic from another machine, reboot persistence, and
failure and recovery of each member in both directions. A team reporting `Up`
while both links are available does not establish working failover. If the
standby reports an external-connectivity failure or traffic stops when the
active link fails, investigate the guest driver and destination network before
accepting the team. Do not treat a successful disk conversion as qualification
of the destination's teaming behavior.

### Independent VMware disks

Migratekit requires every migrated disk to participate in VMware snapshots.
Disks in `independent_persistent` or `independent_nonpersistent` mode are
excluded from those snapshots. Migratekit refuses these configurations before
creating migration snapshots or OpenStack resources and identifies the disk
that needs preparation. Prepare a snapshot-capable copy and verify its
application data before retrying; Migratekit does not silently omit the disk
or change its mode.

### Legacy Windows VMware Tools preparation

The VMware Tools uninstaller on Windows Server 2012 R2 can fail after conversion
with Windows Installer error 1603, leaving VMware services installed. Driver
compatibility and VMware Tools removal are separate checks.

For affected Windows Server 2012 R2 guests, remove VMware Tools with its
supported Windows uninstaller while the guest still runs on VMware, and complete
any restart required by that installer. Keep vSphere console access available in
case removing VMware Tools drops virtual NIC drivers, and confirm that the
guest boots and its disks and management access work before proceeding with the
final migration.

Migratekit normally requests guest shutdown through VMware Tools. After removing
Tools, shut down the source from inside Windows and verify that vSphere reports
it as powered off before running `cutover`. Keep the source powered off while
the destination boots, then check disk access, networking, the guest agent, and
application data on the destination.

A successful migration or boot does not by itself prove that VMware Tools was
removed. Check the installed applications and VMware services after conversion.

### Selecting a VirtIO Windows driver package

To qualify a particular VirtIO driver package for Windows guests, select its
RPM when building the image. This keeps the Fedora and virt-v2v versions
unchanged:

```bash
docker buildx build --platform linux/amd64 --load \
  --build-arg VIRTIO_WIN_PACKAGE=https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/archive-virtio/virtio-win-0.1.271-1/virtio-win-0.1.271-1.noarch.rpm \
  -t migratekit:virtio-0.1.271 .
```

The default uses the `virtio-win` package from the configured repository.
Validate Windows boot, first-boot driver installation, and disk and network
access with the selected package before using it for migrations.

For Windows Server 2012 R2, build the explicit compatibility image:

```bash
bash scripts/build-windows2012r2.sh
# Or provide a custom image tag:
bash scripts/build-windows2012r2.sh migratekit:my-windows2012r2
```

This profile selects `virtio-win-0.1.190-1`. The 2012 R2 boot driver in the
inspected 0.1.285 package is signed by a self-signed development certificate;
Windows rejects it with boot status `0xc0000428`. The older package supplies
drivers whose Authenticode signatures Windows Server 2012 R2 verifies. Keep
Windows signature enforcement enabled when using this profile.

Before copying the source guest, mount the matching
[`virtio-win-0.1.190.iso`](https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/archive-virtio/virtio-win-0.1.190-1/virtio-win-0.1.190.iso)
(also included in the built image at `/usr/share/virtio-win/virtio-win-0.1.190.iso`),
copy the preparation script to that guest, and run it as Administrator. For
example, if its CD drive is `D:`:

```powershell
.\scripts\prepare-windows2012r2.ps1 -DriverDirectory 'D:\viostor\2k12R2\amd64'
```

Legacy driver installation also needs the publisher in Windows' Trusted
Publishers store to run unattended. This script first requires valid
Authenticode signatures on the boot driver and catalog and checks the exact
qualified publisher certificate's SHA-256 fingerprint. It then adds only that
certificate to Local Machine Trusted Publishers. It rejects development
certificates, imports no root certificates, and changes no signature-enforcement
settings. Without this preparation, firstboot can repeatedly fail with
"The publisher of an Authenticode(tm) signed catalog has not yet been
established as trusted." See [Microsoft's Trusted Publishers documentation](https://learn.microsoft.com/en-us/windows-hardware/drivers/install/trusted-publishers-certificate-store).

Use this image for the qualified Server 2012 R2 workload and keep the current
default image for newer Windows releases. The legacy package does not include
the drivers for Server 2022 or Server 2025. Other Migratekit fixes are separate
from this package selection; qualify full copy, incremental replication,
cutover, firstboot, networking and data integrity with the complete build.

### OpenStack API request timeouts

Each OpenStack HTTP request, including reading its response body, has a
two-minute timeout. A stalled API request returns an error so migration
cleanup can run. Disk copying and asynchronous operation polling do not share
this request deadline. Set `MIGRATEKIT_OPENSTACK_REQUEST_TIMEOUT` to a positive
Go duration, for example `10m`, when individual API requests need more time.
Pass this variable into the Docker container explicitly with `-e`.
A timed-out resource-creation request may still have
been accepted by the cloud; inspect resource state before retrying.

### Resizing VMware disks between cycles

If a VMware disk grows between replication cycles, enlarge its existing Cinder
volume before retrying. Remove that volume's `change_id` metadata with
`openstack volume unset --property change_id VOLUME_ID` to force a full copy
of the enlarged disk. Migratekit refuses to attach a destination volume that is
smaller than the current source disk. It does not resize Cinder volumes itself.

### Recovering an interrupted migration

An abrupt process exit can leave a VMware snapshot named `migratekit`. In a
noninteractive invocation, review the snapshot and stop the previous migration
before retrying with `--delete-existing-snapshot`. This explicit option removes
one matching snapshot and waits for consolidation to complete before starting
another migration cycle. Other snapshots and child snapshots are preserved.
Multiple matching snapshots require manual review and cleanup. Review target
volume attachments separately before retrying. Interactive invocations retain
the confirmation prompt when the option is omitted.

### Static addresses inside Windows guests

`--network-mapping` creates OpenStack ports; assigning an IP to a port does not
configure that IP inside Windows. A new VirtIO NIC can receive a new Windows
interface identity even when its MAC is preserved, leaving the old static
address on the former VMware interface.

During conversion, repeat `--guest-network-config` to request virt-v2v's Windows
firstboot IP configuration. Its value is forwarded unchanged to virt-v2v's
`--mac` option. Migratekit checks the MAC, address fields and prefix before
connecting to VMware or starting a cutover; the converter also validates them:

```bash
--guest-network-config '00:11:22:33:44:55:ip:192.0.2.10,192.0.2.1,24,192.0.2.53' \
--guest-network-config '00:11:22:33:44:66:ip:198.51.100.10,,24'
```

The fields after `:ip:` are address, gateway, prefix length, and optional DNS
servers, separated by commas. An empty gateway supports an isolated network.
Use the same MAC and IP in the corresponding OpenStack port mapping. This
option applies when virt-v2v conversion runs and needs successful Windows
firstboot driver setup. Combining it with `--run-v2v=false` is an error.
Without it, guest IP configuration is unchanged by
this option. See [virt-v2v's documentation](https://libguestfs.org/virt-v2v.1.html)
for supported Windows versions and field syntax.

### LUKS keys during conversion

Replication copies encrypted disks as ciphertext. When converting a LUKS guest
with `cutover --run-v2v=true`, provide an unlock passphrase through a regular
file readable inside the container:

```console
migratekit ... cutover --luks-key-file all=/run/secrets/luks-root ...
```

Mount the file read-only when using Docker. Repeat `--luks-key-file` for multiple
keys. The selector before `=` can be `all`, a LUKS UUID, or a libguestfs device
path such as `/dev/sda2`. Prefer a UUID when disk ordering can change. Invalid
selectors and unreadable files fail before authentication or source shutdown.
File paths cannot contain colons because virt-v2v uses colons to separate fields.

Migratekit forwards file references to [virt-v2v's `--key` option](https://www.libguestfs.org/virt-v2v.1.html),
keeping passphrase values out of its command arguments. The destination remains
encrypted and still needs its normal boot-time unlock method. This option is
for conversion; it does not transfer TPM state or configure automatic unlock.
Passphrase validity is checked during final conversion, after source shutdown.
If a key is rejected, keep the source off, correct the key file, and retry.

## Contributing

We welcome contributions to this project, we hope to see this project grow and
become a useful tool for people to migrate their virtual machines from VMware
to OpenStack.

Since VMware environments can be quite complex, we are happy to work with
contributors to add support for more complex VMware environments to Migratekit
for the benefit of the community, but we need your help to do so because of
a lack of access to these environments and their licensing costs.

### Development

In order to have a development environment for Migratekit, it's recommended to
run your development inside of a Docker container.  You can use the following
command to run a development environment for Migratekit:

```bash
docker run -it --rm --privileged \
  --network host \
  -v /dev:/dev \
  -v $(pwd):/app \
  --entrypoint /bin/bash \
  ghcr.io/vexxhost/migratekit:main
```

Once you've launched this, it's recommended to add all of the development headers
and other components, so you can run the following:

```bash
dnf install nbdkit nbdkit-vddk-plugin libnbd golang libnbd-devel virt-v2v
```

From there, you'll be good to go by switching to the `/app` directory and running
any of the commands that you need to run for development.

## Support

If you need help with using Migratekit, you can either open an issue to get
help from the community or you can contact [VEXXHOST](https://vexxhost.com/contact-us/)
for professional support with VMware migration or OpenStack.

### Concurrent migrations and stale source leases

Each invocation claims an exclusive source-VM lease before inspecting migration
snapshots or creating destination resources. The claim uses the VM configuration
version as a conditional update, so a competing invocation cannot overwrite a
lease read from an older configuration. The lease remains held through the whole
command and is released after normal completion, errors and handled interrupts.
The VMware account needs `VirtualMachine.Config.AdvancedConfig` for this update.

A process kill or machine failure can leave a lease behind. Stop the previous
migration and verify that its workers have stopped before using the explicit
`--recover-source-lock` option. Review any existing migration snapshot and volume
attachments as well. Snapshot recovery and attachment cleanup are separate from
the lease; this option does not automatically remove either resource. Never use
recovery to replace a lease held by an active migration.
