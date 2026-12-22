package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/erikgeiser/promptkit/confirmation"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/thediveo/enumflag/v2"
	"github.com/vexxhost/migratekit/cmd"
	"github.com/vexxhost/migratekit/internal/nbdkit"
	"github.com/vexxhost/migratekit/internal/openstack"
	"github.com/vexxhost/migratekit/internal/target"
	"github.com/vexxhost/migratekit/internal/vmware"
	"github.com/vexxhost/migratekit/internal/vmware_nbdkit"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/session/keepalive"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

type BusTypeOpts enumflag.Flag

const (
	Virtio BusTypeOpts = iota
	Scsi
)

var BusTypeOptsIds = map[BusTypeOpts][]string{
	Virtio: {"virtio"},
	Scsi:   {"scsi"},
}

type CompressionMethodOpts enumflag.Flag

const (
	None CompressionMethodOpts = iota
	Zlib
	Fastlz
	Skipz
)

var CompressionMethodOptsIds = map[CompressionMethodOpts][]string{
	None:   {"none"},
	Zlib:   {"zlib"},
	Fastlz: {"fastlz"},
	Skipz:  {"skipz"},
}

var (
	debug                  bool
	endpoint               string
	username               string
	password               string
	vmwareInsecure         bool
	path                   string
	compressionMethod      CompressionMethodOpts = Skipz
	flavorId               string
	networkMapping         cmd.NetworkMappingFlag
	availabilityZone       string
	volumeType             string
	securityGroups         []string
	configDrive            bool
	enablev2v              bool
	busType                BusTypeOpts
	vzUnsafeVolumeByName   bool
	deleteExistingSnapshot bool
	osType                 string
	enableQemuGuestAgent   bool
	guestNetworkConfigs    []string
	luksKeyFiles           []string
)

var activeSourceLease *vmware.MigrationLease
var recoverSourceLock bool

var rootCmd = &cobra.Command{
	Use:   "migratekit",
	Short: "Near-live migration toolkit for VMware to OpenStack",
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		// Validate before authentication, replication or shutting down the source.
		keyArgs, keyErr := validateLUKSKeyOptions(luksKeyFiles, enablev2v, cmd.Name())
		if keyErr != nil {
			return keyErr
		}
		if err := validateGuestNetworkOptions(guestNetworkConfigs, enablev2v, cmd.Name(), networkMapping.Mappings); err != nil {
			return err
		}
		if debug {
			log.SetLevel(log.DebugLevel)
		}

		endpointUrl := &url.URL{
			Scheme: "https",
			Host:   endpoint,
			User:   url.UserPassword(username, password),
			Path:   "sdk",
		}

		var err error

		// validBuses := []string{"scsi", "virtio"}
		// if !slices.Contains(validBuses, busType) {
		// 	log.Fatal("Invalid bus type: ", busType, ". Valid options are: ", validBuses)
		// }

		thumbprint, err := vmware.GetEndpointThumbprint(endpointUrl, vmwareInsecure)
		if err != nil {
			return err
		}

		ctx := cmd.Context()

		soapClient := soap.NewClient(endpointUrl, vmwareInsecure)
		vimClient, err := vim25.NewClient(ctx, soapClient)
		if err != nil {
			log.WithError(err).Error("Failed to create VMware client")
			return err
		}

		vimClient.RoundTripper = keepalive.NewHandlerSOAP(
			vimClient.RoundTripper,
			15*time.Second,
			nil,
		)

		mgr := session.NewManager(vimClient)
		err = mgr.Login(ctx, endpointUrl.User)
		if err != nil {
			log.WithError(err).Error("Failed to login to VMware")
			return err
		}

		finder := find.NewFinder(vimClient)
		vm, err := finder.VirtualMachine(ctx, path)

		if err != nil {
			switch err.(type) {
			case *find.NotFoundError:
				log.WithError(err).Error("Virtual machine not found, list of all virtual machines:")

				vms, err := finder.VirtualMachineList(ctx, "*")
				if err != nil {
					return err
				}

				for _, vm := range vms {
					log.Info(" - ", vm.InventoryPath)
				}

				os.Exit(1)
			default:
				return err
			}
		}

		var o mo.VirtualMachine
		err = vm.Properties(ctx, vm.Reference(), []string{"config"}, &o)
		if err != nil {
			return err
		}

		if err := vmware.ValidateSnapshotDisks(o.Config.Hardware.Device); err != nil {
			return err
		}
		if err := validateGuestNetworkMACsOnVM(guestNetworkConfigs, o.Config.Hardware.Device); err != nil {
			return err
		}

		if o.Config.ChangeTrackingEnabled == nil || !*o.Config.ChangeTrackingEnabled {
			return errors.New("change tracking is not enabled on the virtual machine")
		}

		activeSourceLease, err = vmware.AcquireMigrationLease(ctx, vm, recoverSourceLock)
		if err != nil {
			return err
		}

		if err := prepareMigrationSnapshot(ctx, vm, deleteExistingSnapshot, confirmSnapshotRemoval); err != nil {
			return err
		}

		ctx = context.WithValue(ctx, "vm", vm)
		ctx = context.WithValue(ctx, "vddkConfig", &vmware_nbdkit.VddkConfig{
			Debug:       debug,
			Endpoint:    endpointUrl,
			Thumbprint:  thumbprint,
			Compression: nbdkit.CompressionMethod(CompressionMethodOptsIds[compressionMethod][0]),
		})

		log.Info("Setting Disk Bus: ", BusTypeOptsIds[busType][0])
		v := target.VolumeCreateOpts{
			AvailabilityZone: availabilityZone,
			VolumeType:       volumeType,
			BusType:          BusTypeOptsIds[busType][0],
		}
		ctx = context.WithValue(ctx, "volumeCreateOpts", &v)

		ctx = context.WithValue(ctx, "vzUnsafeVolumeByName", vzUnsafeVolumeByName)

		ctx = context.WithValue(ctx, "osType", osType)

		ctx = context.WithValue(ctx, "enableQemuGuestAgent", enableQemuGuestAgent)
		ctx = context.WithValue(ctx, "guestNetworkConfigs", guestNetworkConfigs)
		ctx = context.WithValue(ctx, "luksKeys", keyArgs)

		cmd.SetContext(ctx)

		return nil
	},
}

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Run a migration cycle",
	Long: `This command will run a migration cycle on the virtual machine without shutting off the source virtual machine.

- If no data for this virtual machine exists on the target, it will do a full copy.
- If data exists on the target, it will only copy the changed blocks.

It handles the following additional cases as well:

- If VMware indicates the change tracking has reset, it will do a full copy.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()

		vm := ctx.Value("vm").(*object.VirtualMachine)
		vddkConfig := ctx.Value("vddkConfig").(*vmware_nbdkit.VddkConfig)

		servers := vmware_nbdkit.NewNbdkitServers(vddkConfig, vm)
		err := servers.MigrationCycle(ctx, false)
		if err != nil {
			return err
		}

		log.Info("Migration completed")
		return nil
	},
}

var cutoverCmd = &cobra.Command{
	Use:   "cutover",
	Short: "Cutover to the new virtual machine",
	Long: `This commands will cutover into the OpenStack virtual machine from VMware by executing the following steps:

- Run a migration cycle
- Shut down the source virtual machine
- Run a final migration cycle to capture missing changes & run virt-v2v-in-place
- Spin up the new OpenStack virtual machine with the migrated disk`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()

		vm := ctx.Value("vm").(*object.VirtualMachine)
		vddkConfig := ctx.Value("vddkConfig").(*vmware_nbdkit.VddkConfig)

		clients, err := openstack.NewClientSet(ctx)
		if err != nil {
			return err
		}

		log.Info("Ensuring OpenStack resources exist")

		flavor, err := flavors.Get(ctx, clients.Compute, flavorId).Extract()
		if err != nil {
			return err
		}

		log.WithFields(log.Fields{
			"flavor": flavor.Name,
		}).Info("Flavor exists, ensuring network resources exist")

		v := openstack.PortCreateOpts{}
		if len(securityGroups) > 0 {
			v.SecurityGroups = &securityGroups
		}
		ctx = context.WithValue(ctx, "portCreateOpts", &v)

		networks, err := clients.EnsurePortsForVirtualMachine(ctx, vm, &networkMapping)
		if err != nil {
			return err
		}

		log.Info("Starting migration cycle")

		servers := vmware_nbdkit.NewNbdkitServers(vddkConfig, vm)
		servers.ClientSet = clients
		err = servers.MigrationCycle(ctx, false)
		if err != nil {
			return err
		}

		log.Info("Completed migration cycle, shutting down source VM")

		powerState, err := vm.PowerState(ctx)
		if err != nil {
			return err
		}

		if powerState == types.VirtualMachinePowerStatePoweredOff {
			log.Warn("Source VM is already off, skipping shutdown")
		} else {
			err := vm.ShutdownGuest(ctx)
			if err != nil {
				return err
			}

			err = vm.WaitForPowerState(ctx, types.VirtualMachinePowerStatePoweredOff)
			if err != nil {
				return err
			}

			log.Info("Source VM shut down, starting final migration cycle")
		}

		servers = vmware_nbdkit.NewNbdkitServers(vddkConfig, vm)
		servers.ClientSet = clients
		err = servers.MigrationCycle(ctx, enablev2v)
		if err != nil {
			return err
		}

		log.Info("Final migration cycle completed, spinning up new OpenStack VM")

		err = clients.CreateResourcesForVirtualMachine(ctx, vm, flavorId, networks, availabilityZone, configDrive)
		if err != nil {
			return err
		}

		log.Info("Cutover completed")

		return nil
	},
}

func init() {
	rootCmd.PersistentFlags().BoolVar(&deleteExistingSnapshot, "delete-existing-snapshot", false, "Delete and consolidate an existing migratekit snapshot after the previous migration has stopped")

	rootCmd.PersistentFlags().BoolVar(&debug, "debug", false, "Enable debug logging")

	rootCmd.PersistentFlags().StringVar(&endpoint, "vmware-endpoint", "", "VMware endpoint (hostname or IP only)")
	rootCmd.MarkPersistentFlagRequired("vmware-endpoint")

	rootCmd.PersistentFlags().StringVar(&username, "vmware-username", "", "VMware username")
	rootCmd.MarkPersistentFlagRequired("vmware-username")

	rootCmd.PersistentFlags().StringVar(&password, "vmware-password", "", "VMware password")
	rootCmd.MarkPersistentFlagRequired("vmware-password")

	rootCmd.PersistentFlags().StringVar(&path, "vmware-path", "", "VMware VM path (e.g. '/Datacenter/vm/VM')")
	rootCmd.MarkPersistentFlagRequired("vmware-path")

	rootCmd.PersistentFlags().BoolVar(&vmwareInsecure, "vmware-insecure", true, "Skip TLS certificate verification for the vCenter endpoint (set to false to verify it and protect against MITM attacks)")

	rootCmd.PersistentFlags().Var(enumflag.New(&compressionMethod, "compression-method", CompressionMethodOptsIds, enumflag.EnumCaseInsensitive), "compression-method", "Specifies the compression method to use for the disk")

	rootCmd.PersistentFlags().StringVar(&availabilityZone, "availability-zone", "", "Openstack availability zone for blockdevice & server")

	rootCmd.PersistentFlags().StringVar(&volumeType, "volume-type", "", "Openstack volume type")

	rootCmd.PersistentFlags().Var(enumflag.New(&busType, "disk-bus-type", BusTypeOptsIds, enumflag.EnumCaseInsensitive), "disk-bus-type", "Specifies the type of disk controller to attach disk devices to.")

	rootCmd.PersistentFlags().BoolVar(&recoverSourceLock, "recover-source-lock", false, "Replace a stale source lease only after the previous migration has stopped")

	rootCmd.PersistentFlags().BoolVar(&vzUnsafeVolumeByName, "vz-unsafe-volume-by-name", false, "Only use the name to find a volume - workaround for virtuozzu - dangerous option")

	rootCmd.PersistentFlags().StringVar(&osType, "os-type", "", "Set os_type in the volume (image) metadata, (if set to \"auto\", it tries to detect the type from VMware GuestId)")

	rootCmd.PersistentFlags().BoolVar(&enableQemuGuestAgent, "enable-qemu-guest-agent", false, "Sets the hw_qemu_guest_agent metadata parameter to yes")

	cutoverCmd.Flags().StringVar(&flavorId, "flavor", "", "OpenStack Flavor ID")
	cutoverCmd.MarkFlagRequired("flavor")

	cutoverCmd.Flags().Var(&networkMapping, "network-mapping", "Network mapping (e.g. 'mac=00:11:22:33:44:55,network-id=6bafb3d3-9d4d-4df1-86bb-bb7403403d24,subnet-id=47ed1da7-82d4-4e67-9bdd-5cb4993e06ff[,ip=1.2.3.4]')")
	cutoverCmd.MarkFlagRequired("network-mapping")

	cutoverCmd.Flags().StringSliceVar(&securityGroups, "security-groups", nil, "Openstack security groups, comma separated (e.g. '42c5a89e-4034-4f2a-adea-b33adc9614f4,6647122c-2d46-42f1-bb26-f38007730fdc')")

	cutoverCmd.Flags().BoolVar(&enablev2v, "run-v2v", true, "Run virt2v-inplace on destination VM")
	cutoverCmd.Flags().BoolVar(&configDrive, "config-drive", false, "Provide destination metadata and network configuration on a config drive")
	cutoverCmd.Flags().StringArrayVar(&guestNetworkConfigs, "guest-network-config", nil, "Windows guest static IP configuration forwarded to virt-v2v --mac (MAC:ip:ADDRESS,GATEWAY,PREFIX[,DNS...]); repeat for multiple NICs")
	cutoverCmd.Flags().StringArrayVar(&luksKeyFiles, "luks-key-file", nil, "LUKS unlock key file for conversion (SELECTOR=PATH, where SELECTOR is all, a LUKS UUID, or a libguestfs device path); repeat for multiple keys")

	cutoverCmd.Flags().StringVar(&availabilityZone, "availability-zone", "", "OpenStack availability zone for blockdevice & server")
	cutoverCmd.MarkFlagRequired("availability-zone")

	rootCmd.AddCommand(migrateCmd)
	rootCmd.AddCommand(cutoverCmd)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := executeCommand(ctx); err != nil {
		os.Exit(1)
	}
}

func executeCommand(ctx context.Context) (err error) {
	defer func() {
		if activeSourceLease == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if cleanupErr := activeSourceLease.Release(cleanup); cleanupErr != nil {
			log.WithError(cleanupErr).Error("Failed to release source migration lease")
			err = errors.Join(err, cleanupErr)
		}
		activeSourceLease = nil
	}()
	return rootCmd.ExecuteContext(ctx)
}

func confirmSnapshotRemoval() (bool, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return false, errors.New("source has an existing migratekit snapshot: stop the previous migration, review the snapshot, then use --delete-existing-snapshot to remove it or clean it up manually")
	}
	return confirmation.New("Delete existing snapshot?", confirmation.Undecided).RunPrompt()
}

func prepareMigrationSnapshot(ctx context.Context, vm *object.VirtualMachine, allowDelete bool, confirm func() (bool, error)) error {
	var state mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"snapshot"}, &state); err != nil {
		return err
	}
	if state.Snapshot == nil {
		return nil
	}
	var refs []types.ManagedObjectReference
	var collect func([]types.VirtualMachineSnapshotTree)
	collect = func(trees []types.VirtualMachineSnapshotTree) {
		for _, tree := range trees {
			if tree.Name == "migratekit" {
				refs = append(refs, tree.Snapshot)
			}
			collect(tree.ChildSnapshotList)
		}
	}
	collect(state.Snapshot.RootSnapshotList)
	if len(refs) == 0 {
		return nil
	}
	if len(refs) > 1 {
		return errors.New("multiple migratekit snapshots exist: review and remove the intended snapshots manually before retrying")
	}
	if !allowDelete {
		accepted, err := confirm()
		if err != nil {
			return err
		}
		if !accepted {
			return errors.New("unable to continue without deleting existing snapshot")
		}
	}
	consolidate := true
	task, err := vm.RemoveSnapshot(ctx, refs[0].Value, false, &consolidate)
	if err != nil {
		return err
	}
	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("waiting for existing snapshot removal: %w", err)
	}
	return nil
}

func validateLUKSKeyOptions(values []string, runV2V bool, command string) ([]string, error) {
	if len(values) > 0 && (command != "cutover" || !runV2V) {
		return nil, errors.New("--luks-key-file requires cutover with --run-v2v=true")
	}
	return vmware_nbdkit.LUKSKeyFileArgs(values)
}

func validateGuestNetworkOptions(configs []string, runV2V bool, command string, mappings map[string]cmd.NetworkMapping) error {
	if len(configs) > 0 && (command != "cutover" || !runV2V) {
		return fmt.Errorf("--guest-network-config requires cutover with --run-v2v=true")
	}
	seenMACs := make(map[string]struct{}, len(configs))
	for _, config := range configs {
		mac, addresses, found := strings.Cut(config, ":ip:")
		hardware, err := net.ParseMAC(mac)
		if !found || err != nil || len(hardware) != 6 || !strings.EqualFold(mac, hardware.String()) {
			return fmt.Errorf("invalid --guest-network-config %q: expected MAC:ip:ADDRESS,GATEWAY,PREFIX[,DNS...]", config)
		}
		normalizedMAC := hardware.String()
		if _, dup := seenMACs[normalizedMAC]; dup {
			return fmt.Errorf("duplicate --guest-network-config entry for MAC %s", normalizedMAC)
		}
		seenMACs[normalizedMAC] = struct{}{}
		if len(mappings) > 0 {
			if _, ok := mappings[normalizedMAC]; !ok {
				return fmt.Errorf("--guest-network-config MAC %s does not match any --network-mapping", normalizedMAC)
			}
		}
		fields := strings.Split(addresses, ",")
		ip := net.ParseIP(fields[0])
		if ip == nil {
			return fmt.Errorf("invalid --guest-network-config IP address in %q", config)
		}
		if len(fields) > 1 && fields[1] != "" {
			gateway := net.ParseIP(fields[1])
			if gateway == nil || (gateway.To4() == nil) != (ip.To4() == nil) {
				return fmt.Errorf("invalid --guest-network-config gateway in %q", config)
			}
		}
		if len(fields) > 2 && fields[2] != "" {
			prefix, err := strconv.Atoi(fields[2])
			max := 128
			if ip.To4() != nil {
				max = 32
			}
			if err != nil || prefix < 1 || prefix > max {
				return fmt.Errorf("invalid --guest-network-config prefix length in %q", config)
			}
		}
		if len(fields) > 3 {
			for _, dns := range fields[3:] {
				if net.ParseIP(dns) == nil {
					return fmt.Errorf("invalid --guest-network-config DNS address in %q", config)
				}
			}
		}
	}
	return nil
}

func validateGuestNetworkMACsOnVM(configs []string, devices []types.BaseVirtualDevice) error {
	if len(configs) == 0 {
		return nil
	}
	vmMACs := make(map[string]struct{})
	for _, device := range devices {
		if nic, ok := device.(types.BaseVirtualEthernetCard); ok {
			mac := strings.ToLower(nic.GetVirtualEthernetCard().MacAddress)
			if mac != "" {
				vmMACs[mac] = struct{}{}
			}
		}
	}
	for _, config := range configs {
		mac, _, _ := strings.Cut(config, ":ip:")
		normalized := strings.ToLower(mac)
		if _, ok := vmMACs[normalized]; !ok {
			return fmt.Errorf("--guest-network-config MAC %s does not match any NIC on the source VM", normalized)
		}
	}
	return nil
}
