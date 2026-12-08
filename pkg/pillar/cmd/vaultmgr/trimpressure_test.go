// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package vaultmgr

import (
	"errors"
	"testing"
	"time"

	"github.com/lf-edge/eve/pkg/pillar/types"
	"github.com/lf-edge/eve/pkg/pillar/vault"
	"github.com/stretchr/testify/assert"
)

const (
	gib       = uint64(1) << 30
	vaultSize = 1000 * gib
)

var basePolicy = trimPolicy{
	interval:      time.Hour,
	minPercent:    5,
	marginPercent: 5,
}

func TestShouldTrimUnderPressure(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		policy   func(*trimPolicy)
		sample   trimSample
		lastEnd  time.Time
		residual uint64
		want     bool
	}{
		{
			// The ticket: 1.85 TB untrimmed against 2 TB of headroom.
			name:   "untrimmed blocks about to use up the headroom",
			sample: trimSample{trimmable: 600 * gib, vaultSize: vaultSize, headroom: 640 * gib},
			want:   true,
		},
		{
			name:   "untrimmed blocks far from the headroom",
			sample: trimSample{trimmable: 100 * gib, vaultSize: vaultSize, headroom: 900 * gib},
			want:   false,
		},
		{
			name:   "right at the margin",
			sample: trimSample{trimmable: 100 * gib, vaultSize: vaultSize, headroom: 150 * gib},
			want:   true,
		},
		{
			name:   "no headroom, untrimmed blocks above the minimum",
			sample: trimSample{trimmable: 60 * gib, vaultSize: vaultSize, headroom: 0},
			want:   true,
		},
		{
			name:   "no headroom but too little to be worth a trim",
			sample: trimSample{trimmable: 10 * gib, vaultSize: vaultSize, headroom: 0},
			want:   false,
		},
		{
			name:    "previous trim finished less than an interval ago",
			sample:  trimSample{trimmable: 600 * gib, vaultSize: vaultSize, headroom: 640 * gib},
			lastEnd: now.Add(-30 * time.Minute),
			want:    false,
		},
		{
			name:    "previous trim finished more than an interval ago",
			sample:  trimSample{trimmable: 600 * gib, vaultSize: vaultSize, headroom: 640 * gib},
			lastEnd: now.Add(-2 * time.Hour),
			want:    true,
		},
		{
			// ZFS could not free these last time, so they are not new.
			name:     "only what the previous trim could not free",
			sample:   trimSample{trimmable: 80 * gib, vaultSize: vaultSize, headroom: 0},
			residual: 40 * gib,
			want:     false,
		},
		{
			name:     "grown past what the previous trim left",
			sample:   trimSample{trimmable: 100 * gib, vaultSize: vaultSize, headroom: 0},
			residual: 40 * gib,
			want:     true,
		},
		{
			name:   "disabled",
			policy: func(p *trimPolicy) { p.interval = 0 },
			sample: trimSample{trimmable: 600 * gib, vaultSize: vaultSize, headroom: 0},
			want:   false,
		},
		{
			name:   "vault size unknown",
			sample: trimSample{trimmable: 600 * gib, vaultSize: 0, headroom: 0},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := basePolicy
			if tt.policy != nil {
				tt.policy(&p)
			}
			got := shouldTrimUnderPressure(p, tt.sample, tt.lastEnd, tt.residual, now)
			assert.Equal(t, tt.want, got)
		})
	}
}

// trimHandler stands in for the vault handler. The embedded nil interface
// makes any other method fail loudly if the code under test starts using it.
type trimHandler struct {
	vault.Handler
	trimmable  []uint64 // successive estimates
	vaultSize  uint64
	trimErr    error
	trimCalls  int
	onTrim     func()
	estimateAt int
}

func (h *trimHandler) GetVaultStatuses() []*types.VaultStatus { return nil }

func (h *trimHandler) TrimVault(time.Duration) error {
	h.trimCalls++
	if h.onTrim != nil {
		h.onTrim()
	}
	return h.trimErr
}

func (h *trimHandler) TrimmableBytes() (uint64, uint64, error) {
	v := h.trimmable[min(h.estimateAt, len(h.trimmable)-1)]
	h.estimateAt++
	return v, h.vaultSize, nil
}

func newTrimTestContext(t *testing.T, h *trimHandler) *vaultMgrContext {
	initTest(t)
	old := handler
	handler = h
	t.Cleanup(func() { handler = old })
	ctx := &vaultMgrContext{globalConfig: types.DefaultConfigItemValueMap()}
	ctx.refreshTrimConfig()
	return ctx
}

func TestTrimUnderPressureNeedsTheHeadroom(t *testing.T) {
	h := &trimHandler{trimmable: []uint64{900 * gib}, vaultSize: vaultSize}
	ctx := newTrimTestContext(t, h)

	ctx.trimUnderPressure(time.Now())
	assert.Equal(t, 0, h.trimCalls, "no trim before volumemgr reported a headroom")

	ctx.setSpaceHeadroom(2000 * gib)
	ctx.trimUnderPressure(time.Now())
	assert.Equal(t, 0, h.trimCalls, "headroom is far away")

	ctx.setSpaceHeadroom(950 * gib)
	ctx.trimUnderPressure(time.Now())
	assert.Equal(t, 1, h.trimCalls)
	assert.False(t, ctx.getTrimStatus().LastEndTime.IsZero())
	assert.Empty(t, ctx.getTrimStatus().LastError)
}

// After a trim that leaves more behind than the minimum, nothing is started
// again until the estimate grows.
func TestTrimUnderPressureDoesNotRepeatOnUnreachableBlocks(t *testing.T) {
	h := &trimHandler{
		// before the trim, right after it, at the next check, then grown
		trimmable: []uint64{900 * gib, 200 * gib, 200 * gib, 400 * gib},
		vaultSize: vaultSize,
	}
	ctx := newTrimTestContext(t, h)
	ctx.setSpaceHeadroom(0)

	now := time.Now()
	ctx.trimUnderPressure(now)
	assert.Equal(t, 1, h.trimCalls)

	later := now.Add(2 * time.Hour)
	ctx.trimUnderPressure(later)
	assert.Equal(t, 1, h.trimCalls, "estimate is what the first trim left")

	ctx.trimUnderPressure(later)
	assert.Equal(t, 2, h.trimCalls, "estimate grew past what the first trim left")
}

func TestTrimUnderPressureRetriesAfterFailedTrim(t *testing.T) {
	h := &trimHandler{
		trimmable: []uint64{900 * gib},
		vaultSize: vaultSize,
		trimErr:   errors.New("fstrim timed out"),
	}
	ctx := newTrimTestContext(t, h)
	ctx.setSpaceHeadroom(0)

	now := time.Now()
	ctx.trimUnderPressure(now)
	assert.Equal(t, 1, h.trimCalls)
	assert.Equal(t, "fstrim timed out", ctx.getTrimStatus().LastError)

	ctx.trimUnderPressure(now.Add(2 * time.Hour))
	assert.Equal(t, 2, h.trimCalls, "a failed trim leaves no residual to wait out")
}

func TestRunTrimNeverOverlaps(t *testing.T) {
	h := &trimHandler{trimmable: []uint64{0}, vaultSize: vaultSize}
	ctx := newTrimTestContext(t, h)

	var skipped bool
	h.onTrim = func() {
		skipped = !ctx.runTrim("scheduled", 0, false)
	}
	assert.True(t, ctx.runTrim("boot", 0, true))
	assert.True(t, skipped, "a trim started while another runs must give up")
	assert.Equal(t, 1, h.trimCalls)
}
