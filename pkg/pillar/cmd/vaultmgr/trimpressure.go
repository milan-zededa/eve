// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package vaultmgr

import (
	"time"

	"github.com/lf-edge/eve/pkg/pillar/types"
)

// trimPolicy holds the tunables of the pressure-driven vault trim.
type trimPolicy struct {
	// interval is the minimum time between two trims. 0 disables the feature.
	interval time.Duration
	// minPercent and marginPercent are shares of the vault size, in percent.
	minPercent    uint64
	marginPercent uint64
}

// trimSample is one measurement of the vault.
type trimSample struct {
	// trimmable is the estimate of blocks the vault filesystem freed but the
	// zvol still holds.
	trimmable uint64
	// vaultSize is the size of the vault filesystem.
	vaultSize uint64
	// headroom is the disk space neither provisioned to volumes nor reserved
	// for EVE, as published by volumemgr.
	headroom uint64
}

// shouldTrimUnderPressure decides whether a vault trim is worth starting now.
//
// The device runs out of space for volumes when the blocks EVE holds without
// using exceed headroom. A trim is started once they come within a margin of
// that, but never for less than minPercent of the vault: a trim costs I/O in
// proportion to what it frees, so small amounts are left to the scheduled trim.
//
// lastEnd is when the previous trim finished (zero if none ran) and residual is
// what the estimate still showed right after it. ZFS cannot free a block that
// ext4 only partly freed, so part of the estimate may be out of reach of any
// trim; requiring growth beyond residual keeps that from starting a trim every
// interval.
func shouldTrimUnderPressure(p trimPolicy, s trimSample, lastEnd time.Time,
	residual uint64, now time.Time) bool {
	if p.interval == 0 || s.vaultSize == 0 {
		return false
	}
	if !lastEnd.IsZero() && now.Sub(lastEnd) < p.interval {
		return false
	}
	minTrim := s.vaultSize / 100 * p.minPercent
	if s.trimmable < residual+minTrim {
		return false
	}
	margin := s.vaultSize / 100 * p.marginPercent
	return s.trimmable+margin >= s.headroom
}

// refreshPressureConfig caches the pressure trim settings from globalConfig
// under trimMu. Called together with refreshTrimConfig.
func (ctx *vaultMgrContext) refreshPressureConfig() {
	ctx.trimMu.Lock()
	ctx.trimPolicy = trimPolicy{
		interval: time.Duration(ctx.globalConfig.GlobalValueInt(
			types.VaultTrimPressureInterval)) * time.Second,
		minPercent: uint64(ctx.globalConfig.GlobalValueInt(
			types.VaultTrimMinPercent)),
		marginPercent: uint64(ctx.globalConfig.GlobalValueInt(
			types.VaultTrimHeadroomMarginPercent)),
	}
	ctx.trimMu.Unlock()
}

// setSpaceHeadroom records the headroom volumemgr last published.
func (ctx *vaultMgrContext) setSpaceHeadroom(headroom uint64) {
	ctx.trimMu.Lock()
	ctx.spaceHeadroom = headroom
	ctx.spaceHeadroomKnown = true
	ctx.trimMu.Unlock()
}

// pressureInputs returns what the pressure check needs from the cached state.
func (ctx *vaultMgrContext) pressureInputs() (policy trimPolicy,
	headroom uint64, headroomKnown bool, residual uint64, timeout time.Duration) {
	ctx.trimMu.Lock()
	defer ctx.trimMu.Unlock()
	return ctx.trimPolicy, ctx.spaceHeadroom, ctx.spaceHeadroomKnown,
		ctx.trimResidual, time.Duration(ctx.trimMaxSecs) * time.Second
}

// trimUnderPressure starts a vault trim if the blocks freed by the vault
// filesystem are about to use up the disk space left to volumes. It runs the
// trim in the calling goroutine.
func (ctx *vaultMgrContext) trimUnderPressure(now time.Time) {
	policy, headroom, headroomKnown, residual, timeout := ctx.pressureInputs()
	if policy.interval == 0 || !headroomKnown {
		return
	}
	trimmable, vaultSize, err := handler.TrimmableBytes()
	if err != nil {
		log.Warnf("trimUnderPressure: cannot estimate trimmable bytes: %v", err)
		return
	}
	sample := trimSample{trimmable: trimmable, vaultSize: vaultSize, headroom: headroom}
	lastEnd := ctx.getTrimStatus().LastEndTime
	if !shouldTrimUnderPressure(policy, sample, lastEnd, residual, now) {
		log.Tracef("trimUnderPressure: no trim needed: %+v residual %d", sample, residual)
		return
	}
	log.Noticef("trimUnderPressure: starting trim: %+v residual %d", sample, residual)
	ctx.runTrim("pressure", timeout, false)
}

// runTrim runs one vault trim and records its outcome in the trim status.
// Trims never overlap. With wait the call queues behind a running trim,
// otherwise it gives up and returns false.
func (ctx *vaultMgrContext) runTrim(source string, timeout time.Duration, wait bool) bool {
	if wait {
		ctx.trimRunMu.Lock()
	} else if !ctx.trimRunMu.TryLock() {
		log.Noticef("runTrim: %s trim skipped, another trim is running", source)
		return false
	}
	defer ctx.trimRunMu.Unlock()

	ts := types.VaultTrimStatus{LastStartTime: time.Now()}
	ctx.setTrimStatus(ts)
	getAndPublishAllVaultStatuses(ctx)
	err := handler.TrimVault(timeout)
	if err != nil {
		log.Errorf("runTrim: %s trim: %v", source, err)
		ts.LastError = err.Error()
	}
	ts.LastEndTime = time.Now()
	ctx.setTrimStatus(ts)
	ctx.recordTrimResidual(err == nil)
	getAndPublishAllVaultStatuses(ctx)
	return true
}

// recordTrimResidual remembers what the estimate shows right after a trim that
// succeeded. After one that failed or ran out of time part of the estimate is
// still reachable, so nothing is remembered and the interval alone paces the
// next attempt.
func (ctx *vaultMgrContext) recordTrimResidual(succeeded bool) {
	var residual uint64
	if succeeded {
		trimmable, _, err := handler.TrimmableBytes()
		if err != nil {
			log.Warnf("recordTrimResidual: %v", err)
		} else {
			residual = trimmable
		}
	}
	ctx.trimMu.Lock()
	ctx.trimResidual = residual
	ctx.trimMu.Unlock()
}
