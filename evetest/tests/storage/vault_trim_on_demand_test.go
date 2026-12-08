// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package storage_test

import (
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	// revive:disable:dot-imports
	. "github.com/onsi/gomega"

	eveconfig "github.com/lf-edge/eve-api/go/config"
	"github.com/lf-edge/eve-api/go/evecommon"
	eveinfo "github.com/lf-edge/eve-api/go/info"
	"github.com/lf-edge/eve/evetest"
	"github.com/lf-edge/eve/evetest/matchers"
	"github.com/lf-edge/eve/evetest/netmodels"
	pillartypes "github.com/lf-edge/eve/pkg/pillar/types"
)

// Config properties of the on-demand vault trim. They are spelled out because
// the pillar module evetest builds against predates them; the constants in
// pkg/pillar/types replace these once it is bumped.
const (
	vaultTrimPressureIntervalKey = "timer.vault.trim.pressure.interval"
	vaultTrimCronKey             = "timer.vault.trim.cron"
)

const (
	// headroomTarget is how much space is left unprovisioned once the test has
	// reserved the rest with a blank volume. A real device has this when most
	// of its disk is provisioned to volumes; here it is small enough that
	// freed-but-untrimmed blocks can exceed it with a few GiB of writes, and
	// large enough that what EVE itself keeps on the disk above its reserved
	// floor (k3s and etcd state) still leaves space once the blocks are trimmed.
	headroomTarget = 12 * evetest.GiB
	// ghostBeyondHeadroom is how far past the headroom the test leaves
	// freed-but-untrimmed blocks.
	ghostBeyondHeadroom = 1 * evetest.GiB
	// volumeAlignment is the granularity Longhorn rounds volume sizes to.
	volumeAlignment = 2 * evetest.MiB
	// diskScanIntervalSecs makes volumemgr re-evaluate the remaining space
	// often enough that the test does not wait on its 5 minute default.
	diskScanIntervalSecs = 10
	// onDemandTrimIntervalSecs is the minimum time between two on-demand trims
	// while the feature is on.
	onDemandTrimIntervalSecs = 60

	ballastFile = "/persist/vault/volumes/vault-trim-test-ballast"
)

// VolumeMgrStatus reads the part of volumemgr's publication of the same name
// that tells how much disk space is left to volumes. The name matters:
// evetest.ReadPublication locates the file by the type's name.
type VolumeMgrStatus struct {
	RemainingSpace uint64
	SpaceHeadroom  uint64
}

// TestVaultTrimAvoidsLowDiskSpaceMaintenance verifies that an EVE-k node whose
// vault holds more freed-but-untrimmed blocks than it has unprovisioned disk
// space left trims the vault by itself and leaves maintenance mode, instead of
// staying in it until the next scheduled trim.
//
// On EVE-k the vault is ext4 on a ZFS zvol that is not told about freed blocks.
// volumemgr charges what ZFS holds beyond what ext4 uses to EVE as overhead,
// so after a large deletion, for example Longhorn purging a snapshot, the
// remaining space for volumes drops to zero and nodeagent puts the device in
// maintenance mode with reason LOW_DISK_SPACE although most of the disk is
// free. Only the scheduled trim, by default on weekends, gave the blocks back.
//
// The test needs the node to be close to its provisioning limit, as the nodes
// that hit this are, so it first reserves most of the disk with a blank volume.
// No data is written to that volume, which Longhorn provisions thinly.
//
// Network model: SingleEthWithDHCP, only for management connectivity.
//
// Device config: EVE-k on ZFS with the scheduled vault trim switched off, so
// that the only trim the test can observe is the on-demand one, and a short
// disk scan interval. The on-demand trim is off for the first part of the test
// and on for the second.
//
// Phases:
//  1. Bring the device up with the on-demand trim off and wait for the vault.
//  2. Provision a blank volume that leaves headroomTarget of the disk
//     unprovisioned, as reported by volumemgr.
//  3. Write a file of random data into a directory volumemgr counts as app
//     usage, so that while it exists it is not charged to EVE, and require the
//     device to be out of maintenance mode with it in place.
//  4. Delete the file. Its blocks stay allocated in the zvol; require the
//     device to enter maintenance mode with LOW_DISK_SPACE, which shows the
//     blocks alone cause it.
//  5. Turn the on-demand trim on and require vaultmgr to start and finish a
//     trim by itself, and the device to leave maintenance mode.
//  6. Remove the volume.
func TestVaultTrimAvoidsLowDiskSpaceMaintenance(test *testing.T) {
	evetestT := evetest.Init(test)
	t := NewGomegaWithT(evetestT)
	defer evetest.Close()
	log := evetest.Logger()

	devName := "edge-dev"
	evetest.Setup(
		evetest.RequireEdgeDevice{
			Name: devName,
			// The blocks only pile up where the vault is ext4 on a zvol, which
			// is what EVE-k uses.
			WithHypervisor:    evetest.HypervisorKubevirt,
			WithFilesystem:    evetest.FilesystemZFS,
			DeviceReusePolicy: evetest.ResetDeviceConfig,
		},
		evetest.RequireNetworkModel{
			NetworkModel: netmodels.SingleEthWithDHCP,
		},
	)
	device := evetest.GetEdgeDevice(devName)
	evetest.Checkpoint("setup-done")

	// Held open for the whole test: Adam only streams what is sent after the
	// subscription, and the maintenance flag changes on events.
	infoUpdates, stopInfo := device.WatchDeviceInfo()
	defer stopInfo()

	devConfig := newVaultTrimDeviceConfig(devName, 0)
	device.ApplyConfig(devConfig, true, true)
	device.WaitForClusterNodeIsReady(20 * time.Minute)
	waitForVaultMounted(t, device)
	evetest.Checkpoint("vault-ready")

	// Whatever the device did while it came up is not what is tested here.
	var status VolumeMgrStatus
	t.Eventually(func() (uint64, error) {
		err := evetest.ReadPublication(device, "volumemgr", false,
			"volumemgr", &status)
		return status.SpaceHeadroom, err
	}, 5*time.Minute, 5*time.Second).Should(BeNumerically(">", headroomTarget),
		"the disk must have more than %d bytes unprovisioned to start from "+
			"(volumemgr status: %+v)", headroomTarget, status)

	// Phase 2.
	volumeSize := (status.SpaceHeadroom - headroomTarget) /
		volumeAlignment * volumeAlignment
	log.Infof("headroom is %d bytes, reserving %d of it with a blank volume",
		status.SpaceHeadroom, volumeSize)
	volUUID := devConfig.AddBlankVolume("vault-trim-reserve", volumeSize, false)
	volUpdates, stopVol := device.WatchVolumeInfo(volUUID)
	defer stopVol()
	device.ApplyConfig(devConfig, false, false)
	t.Eventually(volUpdates, 15*time.Minute).Should(Receive(matchers.SatisfyPredicate(
		"the reserving volume is created",
		func(info *eveinfo.ZInfoVolume) bool {
			return info.State == eveinfo.ZSwState_CREATED_VOLUME
		}).StopIf(volumeHasError)),
		"the %d byte volume that leaves %d bytes of headroom was not created",
		volumeSize, headroomTarget)
	evetest.Checkpoint("headroom-reserved")

	var headroom uint64
	t.Eventually(func() (uint64, error) {
		err := evetest.ReadPublication(device, "volumemgr", false,
			"volumemgr", &status)
		return status.SpaceHeadroom, err
	}, 3*time.Minute, 5*time.Second).Should(BeNumerically("<=", headroomTarget+evetest.GiB),
		"volumemgr must count the volume as provisioned (status: %+v)", status)
	headroom = status.SpaceHeadroom
	ghostSize := headroom + ghostBeyondHeadroom
	log.Infof("headroom is now %d bytes, the test will free %d bytes", headroom, ghostSize)

	// Phase 3. Start from a vault without blocks left over from boot, so that
	// what is freed below is all there is.
	runInPillarShell(t, device, "fstrim /persist/vault", 10*time.Minute)
	runInPillarShell(t, device, "sync", time.Minute)
	defer removeBallast(device)
	writeBallast(t, device, ghostSize)
	evetest.Checkpoint("ballast-written")
	expectNoMaintenanceMode(t, infoUpdates, 2*time.Minute,
		fmt.Sprintf("data under %s must not be charged to EVE as overhead", ballastFile))

	// Phase 4.
	runInPillarShell(t, device, "rm "+ballastFile, time.Minute)
	runInPillarShell(t, device, "sync", time.Minute)
	evetest.Checkpoint("blocks-freed")
	t.Eventually(infoUpdates, 5*time.Minute).Should(Receive(matchers.SatisfyPredicate(
		"the device is in maintenance mode for lack of disk space",
		func(info *eveinfo.ZInfoDevice) bool {
			return info.GetMaintenanceMode() && slices.Contains(
				info.GetMaintenanceModeReasons(),
				eveinfo.MaintenanceModeReason_MAINTENANCE_MODE_REASON_LOW_DISK_SPACE)
		})),
		"freeing %d bytes of the vault must exhaust the %d bytes of headroom",
		ghostSize, headroom)
	evetest.Checkpoint("in-maintenance-mode")

	// Phase 5.
	lastTrim := readTrimStatus(t, device)
	setConfigItem(devConfig, vaultTrimPressureIntervalKey,
		strconv.Itoa(onDemandTrimIntervalSecs))
	// Config items are applied in maintenance mode, volumes and apps are not.
	device.ApplyConfig(devConfig, true, false)
	evetest.Checkpoint("on-demand-trim-enabled")

	t.Eventually(func() (bool, error) {
		trim := readTrimStatus(t, device)
		return trim.LastStartTime.After(lastTrim.LastStartTime) &&
			trim.LastEndTime.After(trim.LastStartTime), nil
	}, 10*time.Minute, 10*time.Second).Should(BeTrue(),
		"vaultmgr must start and finish a trim by itself (last before: %+v)", lastTrim)
	trim := readTrimStatus(t, device)
	t.Expect(trim.LastError).To(BeEmpty(), "the trim must succeed")

	t.Eventually(infoUpdates, 5*time.Minute).Should(Receive(matchers.SatisfyPredicate(
		"the device left maintenance mode",
		func(info *eveinfo.ZInfoDevice) bool { return !info.GetMaintenanceMode() })),
		"the device must leave maintenance mode once the vault is trimmed")
	evetest.Checkpoint("left-maintenance-mode")

	// Phase 6.
	devConfig.DeleteVolume(volUUID)
	device.ApplyConfig(devConfig, false, false)
}

// newVaultTrimDeviceConfig returns the device configuration of the test, with
// the on-demand vault trim at the given interval; 0 switches it off.
func newVaultTrimDeviceConfig(devName string, onDemandIntervalSecs int) *evetest.EdgeDeviceConfig {
	devConfig := evetest.NewEdgeDeviceConfig(devName)
	dhcpNet := devConfig.AddNetwork(evetest.DHCPNetworkConfig{
		NetworkType: evecommon.NetworkType_V4Only,
	})
	devConfig.AddNetworkAdapter(evetest.NetworkAdapterConfig{
		LogicalLabel:  "ethernet0",
		PhysicalLabel: "eth0",
		InterfaceName: "eth0",
		NetworkUUID:   dhcpNet,
		Usage:         evecommon.PhyIoMemberUsage_PhyIoUsageMgmtAndApps,
	})
	cfgProps := pillartypes.NewConfigItemValueMap()
	cfgProps.SetGlobalValueInt(pillartypes.DiskScanMetricInterval, diskScanIntervalSecs)
	devConfig.SetConfigProperties(cfgProps)
	// An empty schedule switches the scheduled trim off.
	setConfigItem(devConfig, vaultTrimCronKey, "")
	setConfigItem(devConfig, vaultTrimPressureIntervalKey,
		strconv.Itoa(onDemandIntervalSecs))
	return devConfig
}

// setConfigItem sets a config property that pillartypes does not know yet,
// replacing the value if the configuration already has one.
func setConfigItem(devConfig *evetest.EdgeDeviceConfig, key, value string) {
	for _, item := range devConfig.ConfigItems {
		if item.Key == key {
			item.Value = value
			return
		}
	}
	devConfig.ConfigItems = append(devConfig.ConfigItems, &eveconfig.ConfigItem{
		Key: key, Value: value,
	})
}

// expectNoMaintenanceMode requires every device info message that arrives
// during the given time to report the device out of maintenance mode. The
// updates a watch buffered earlier are dropped first, so that only what the
// device reports from now on counts; the device reports at least every
// DevInfoInterval, so a state that holds is seen several times.
func expectNoMaintenanceMode(t *WithT, updates <-chan *eveinfo.ZInfoDevice,
	duration time.Duration, reason string) {
	for drained := false; !drained; {
		select {
		case <-updates:
		default:
			drained = true
		}
	}
	deadline := time.After(duration)
	seen := 0
	for {
		select {
		case info := <-updates:
			seen++
			t.Expect(info.GetMaintenanceMode()).To(BeFalse(),
				"%s (reasons: %v)", reason, info.GetMaintenanceModeReasons())
		case <-deadline:
			t.Expect(seen).To(BeNumerically(">", 0),
				"the device reported nothing in %s", duration)
			return
		}
	}
}

// runInPillarShell runs a shell command in the pillar container, where the
// vault is mounted and fstrim and zfs live, and fails the test if it fails.
func runInPillarShell(t *WithT, device *evetest.EdgeDevice, command string,
	timeout time.Duration) {
	_, _, err := device.RunShellScript("eve exec pillar "+command, timeout, 0)
	t.Expect(err).To(BeNil(), "%q failed", command)
}

// writeBallast fills a file with incompressible data, since ZFS compresses
// zeros to almost nothing. The file is in a directory volumemgr counts as
// application usage, so volumemgr does not charge it to EVE as overhead.
func writeBallast(t *WithT, device *evetest.EdgeDevice, size uint64) {
	mibs := size / evetest.MiB
	runInPillarShell(t, device, "mkdir -p /persist/vault/volumes", time.Minute)
	runInPillarShell(t, device, fmt.Sprintf(
		"dd if=/dev/urandom of=%s bs=1M count=%d conv=fsync", ballastFile, mibs),
		20*time.Minute)
}

// removeBallast removes the file if a failed test left it behind. The device
// may be unreachable by then, so it is best effort.
func removeBallast(device *evetest.EdgeDevice) {
	if _, _, err := device.RunShellScript(
		"eve exec pillar rm -f "+ballastFile, time.Minute, 0); err != nil {
		evetest.Logger().Warnf("could not remove %s: %v", ballastFile, err)
	}
}

// readTrimStatus returns what vaultmgr last published about the vault trim.
func readTrimStatus(t *WithT, device *evetest.EdgeDevice) pillartypes.VaultTrimStatus {
	var status pillartypes.VaultStatus
	t.Expect(evetest.ReadPublication(device, "vaultmgr", false,
		pillartypes.DefaultVaultName, &status)).To(Succeed(),
		"vaultmgr must publish the default vault status")
	return status.TrimStatus
}
