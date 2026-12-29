// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/internal/webhooktest"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	ec "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestConnectResumeOpensWindowWithoutShorteningPolicy(t *testing.T) {
	const id = "sb-connect-resume"
	for _, tc := range []struct {
		name        string
		stored      int
		requested   *int
		minimum     bool
		wantWindow  int
		wantRefresh bool
	}{
		{"shorter connect keeps old window", 600, types.TimeoutPtr(30), true, 600, true},
		{"longer connect extends", 30, types.TimeoutPtr(600), true, 600, true},
		{"finite connect cannot replace never", -1, types.TimeoutPtr(30), true, -1, true},
		{"connect can request never", 600, types.TimeoutPtr(-1), true, -1, true},
		{"explicit resume can shorten", 600, types.TimeoutPtr(30), false, 30, true},
		{"explicit resume can replace never", -1, types.TimeoutPtr(30), false, 30, true},
		{"nil uses stored window", 60, nil, false, 60, true},
		{"explicit zero preserves absolute deadline", 60, types.TimeoutPtr(0), false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &mockTimeoutProvider{
				returnDeadlines: map[string]DeadlineInfo{
					id: {Found: true, TimeoutSeconds: &tc.stored},
				},
				returnPolicies: map[string]IdlePolicy{
					id: {SandboxID: id, PolicyID: "pol-existing", TimeoutSeconds: tc.stored},
				},
			}
			SetTimeoutProvider(p)
			t.Cleanup(func() { SetTimeoutProvider(nil) })
			req := &types.UpdateRequest{SandboxID: id, Action: "resume", Timeout: tc.requested, MinimumRemaining: tc.minimum}
			if err := rebaseResumePolicy(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if p.called != tc.wantRefresh {
				t.Fatalf("refresh=%t, want %t", p.called, tc.wantRefresh)
			}
			if tc.wantRefresh && (p.lastSandboxID != id || p.lastTimeoutSeconds != tc.wantWindow) {
				t.Fatalf("sandbox=%q, window=%d; want %q and a fresh %d-second window", p.lastSandboxID, p.lastTimeoutSeconds, id, tc.wantWindow)
			}
		})
	}
}

func TestResumeRebaseRejectsUnavailablePolicy(t *testing.T) {
	t.Cleanup(func() { SetTimeoutProvider(nil) })
	for _, timeout := range []*int{nil, types.TimeoutPtr(0)} {
		for _, p := range []TimeoutProvider{nil, &mockTimeoutProvider{}, &mockTimeoutProvider{returnErr: errors.New("store unavailable")}} {
			SetTimeoutProvider(p)
			if err := rebaseResumePolicy(context.Background(), &types.UpdateRequest{SandboxID: "s", Action: "resume", Timeout: timeout}); err == nil {
				t.Errorf("timeout=%v: an unconfirmed policy must fail closed", timeout)
			}
		}
	}

	t.Run("timeout=0 upgrades importable legacy row without refreshing EndAt", func(t *testing.T) {
		p := &mockTimeoutProvider{
			returnPolicies: map[string]IdlePolicy{
				"s": {SandboxID: "s", PolicyID: "", TimeoutSeconds: 60},
			},
			upgradePolicy: IdlePolicy{SandboxID: "s", PolicyID: "pol-upgraded", TimeoutSeconds: 60},
		}
		SetTimeoutProvider(p)
		require.NoError(t, rebaseResumePolicy(context.Background(), &types.UpdateRequest{SandboxID: "s", Action: "resume", Timeout: types.TimeoutPtr(0)}))
		require.Equal(t, 1, p.upgradeCalls)
		require.False(t, p.called, "timeout=0 must not call RefreshTimeout")
	})

	t.Run("timeout=0 rejects unimportable legacy row with empty PolicyID", func(t *testing.T) {
		p := &mockTimeoutProvider{
			returnPolicies: map[string]IdlePolicy{
				"s": {SandboxID: "s", PolicyID: "", TimeoutSeconds: 60},
			},
		}
		SetTimeoutProvider(p)
		require.Error(t, rebaseResumePolicy(context.Background(), &types.UpdateRequest{SandboxID: "s", Action: "resume", Timeout: types.TimeoutPtr(0)}))
		require.Equal(t, 1, p.upgradeCalls)
	})
}

func TestUpdateResumeRejectsTimeoutBelowNever(t *testing.T) {
	ctx := context.Background()
	invalid := -2

	t.Run("rejects before sandbox id resolution", func(t *testing.T) {
		rsp := Update(ctx, &types.UpdateRequest{
			RequestID:    "req-resume-invalid-timeout-and-id",
			SandboxID:    " ",
			InstanceType: "cubebox",
			Action:       "resume",
			Timeout:      &invalid,
		})
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) ||
			rsp.Ret.RetMsg != "timeout must be >= -1 (use -1 for never timeout)" {
			t.Fatalf("timeout validation should take precedence, got ret=%+v", rsp.Ret)
		}
	})

	t.Run("rejects timeout below never-timeout sentinel", func(t *testing.T) {
		rsp := Update(ctx, &types.UpdateRequest{
			RequestID:    "req-resume-timeout-minus-two",
			SandboxID:    "sb-resume-timeout-minus-two",
			InstanceType: "cubebox",
			Action:       "resume",
			Timeout:      &invalid,
		})
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) ||
			rsp.Ret.RetMsg != "timeout must be >= -1 (use -1 for never timeout)" {
			t.Fatalf("timeout=-2 should be rejected as params error, got ret=%+v", rsp.Ret)
		}
	})

	t.Run("never-timeout is not rejected by validation", func(t *testing.T) {
		never := types.NeverTimeout
		rsp := Update(ctx, &types.UpdateRequest{
			RequestID:    "req-resume-never-with-blank-id",
			SandboxID:    " ",
			InstanceType: "cubebox",
			Action:       "resume",
			Timeout:      &never,
		})
		if rsp.Ret.RetMsg == "timeout must be >= -1 (use -1 for never timeout)" {
			t.Fatalf("timeout=-1 must not fail timeout validation, got ret=%+v", rsp.Ret)
		}
	})

	t.Run("rejects minimum_remaining with timeout=0", func(t *testing.T) {
		rsp := Update(ctx, &types.UpdateRequest{
			RequestID:        "req-resume-min-remaining-zero",
			SandboxID:        "sb-resume-min-remaining-zero",
			InstanceType:     "cubebox",
			Action:           "resume",
			Timeout:          types.TimeoutPtr(0),
			MinimumRemaining: true,
		})
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) ||
			rsp.Ret.RetMsg != "minimum_remaining requires a positive timeout or -1" {
			t.Fatalf("minimum_remaining with timeout=0 should be rejected as params error, got ret=%+v", rsp.Ret)
		}
	})
}

func TestResumeFromPauseSnapshotTimeoutZeroPreservesDeadlineAndStampsAnnotations(t *testing.T) {
	const id = "sb-resume-preserve"
	for _, tc := range []struct {
		name           string
		provider       func(nowMs int64) *mockTimeoutProvider
		wantPolicyID   string
		wantMinSec     int
		wantMaxSec     int
		wantExactSec   *int
		wantUpgrades   int
	}{
		{
			name: "finite policy stamps remaining seconds and avoids idle_sync",
			provider: func(nowMs int64) *mockTimeoutProvider {
				return &mockTimeoutProvider{
					returnPolicies: map[string]IdlePolicy{
						id: {SandboxID: id, PolicyID: "pol-preserved", TimeoutSeconds: 180},
					},
					returnDeadlines: map[string]DeadlineInfo{
						id: {Found: true, TimeoutSeconds: types.TimeoutPtr(180), EndAtMs: nowMs + 45_000},
					},
				}
			},
			wantPolicyID: "pol-preserved",
			wantMinSec:   44,
			wantMaxSec:   46,
		},
		{
			name: "never-timeout policy stamps -1",
			provider: func(_ int64) *mockTimeoutProvider {
				return &mockTimeoutProvider{
					returnPolicies: map[string]IdlePolicy{
						id: {SandboxID: id, PolicyID: "pol-never", TimeoutSeconds: types.NeverTimeout},
					},
					returnDeadlines: map[string]DeadlineInfo{
						id: {Found: true, TimeoutSeconds: types.TimeoutPtr(types.NeverTimeout), EndAtMs: 0},
					},
				}
			},
			wantPolicyID: "pol-never",
			wantExactSec: types.TimeoutPtr(types.NeverTimeout),
		},
		{
			name: "legacy row upgrades once before Create and stamps remaining seconds",
			provider: func(nowMs int64) *mockTimeoutProvider {
				return &mockTimeoutProvider{
					upgradePolicy: IdlePolicy{SandboxID: id, PolicyID: "pol-upgraded", TimeoutSeconds: 120},
					returnDeadlines: map[string]DeadlineInfo{
						id: {Found: true, TimeoutSeconds: types.TimeoutPtr(120), EndAtMs: nowMs + 30_000},
					},
				}
			},
			wantPolicyID: "pol-upgraded",
			wantMinSec:   29,
			wantMaxSec:   31,
			wantUpgrades: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := webhooktest.SnapshotDB(t)
			pausesnap.Init(db)
			t.Cleanup(func() { pausesnap.Init(nil) })
			require.NoError(t, db.Create(&models.PauseSnapshotRecord{
				SandboxID: id, SnapshotID: "snap-1", Status: pausesnap.StatusReady,
				NodeID: "node-1", NodeIP: "127.0.0.1", Backend: "xfs",
			}).Error)

			provider := tc.provider(time.Now().UnixMilli())
			oldProvider := getTimeoutProvider()
			SetTimeoutProvider(provider)
			t.Cleanup(func() { SetTimeoutProvider(oldProvider) })

			oldCleanup := cleanupPausePackageAfterResume
			cleanupPausePackageAfterResume = func(context.Context, string, string, string, string, string) {}
			t.Cleanup(func() { cleanupPausePackageAfterResume = oldCleanup })

			var capturedAnnotations map[string]string
			idleSyncCalls := 0
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
				return &types.CreateCubeSandboxReq{InstanceType: "cubebox"}, nil
			})
			patches.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, _ string, req *cubebox.RunCubeSandboxRequest, reserve func() error) (*cubebox.RunCubeSandboxResponse, error) {
				require.NoError(t, reserve())
				capturedAnnotations = make(map[string]string, len(req.Annotations))
				for k, v := range req.Annotations {
					capturedAnnotations[k] = v
				}
				return &cubebox.RunCubeSandboxResponse{
					RequestID: req.RequestID,
					SandboxID: req.Annotations[constants.CubeAnnotationDesiredSandboxID],
					SandboxIP: "10.0.0.1",
					Ret:       &ec.Ret{RetCode: ec.ErrorCode_Success},
				}, nil
			})
			patches.ApplyFunc(refreshProxyMapAfterResume, func(context.Context, string, string, string, *cubebox.RunCubeSandboxResponse) error { return nil })
			patches.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
			patches.ApplyFunc(pausesnap.DropPausedTombstone, func(context.Context, string, string, string) error { return nil })
			patches.ApplyFunc(syncNodeIdleTimerFromStore, func(context.Context, string, string, string, string) {
				idleSyncCalls++
			})

			rsp := resumeFromPauseSnapshot(context.Background(), &types.UpdateRequest{
				RequestID:    "req-preserve",
				SandboxID:    id,
				InstanceType: "cubebox",
				Action:       "resume",
				Timeout:      types.TimeoutPtr(0),
			}, "127.0.0.1")

			require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode, "ret=%+v", rsp.Ret)
			require.False(t, provider.called, "RefreshTimeout must not be invoked when Timeout == 0")
			require.Equal(t, tc.wantUpgrades, provider.upgradeCalls)
			require.Zero(t, idleSyncCalls, "stamping policy directly on Create must avoid extra idle_sync")
			require.Equal(t, tc.wantPolicyID, capturedAnnotations[idleAnnoPolicyID])
			gotSec, err := strconv.Atoi(capturedAnnotations[idleAnnoTimeoutSeconds])
			require.NoError(t, err)
			if tc.wantExactSec != nil {
				require.Equal(t, *tc.wantExactSec, gotSec)
			} else {
				require.GreaterOrEqual(t, gotSec, tc.wantMinSec)
				require.LessOrEqual(t, gotSec, tc.wantMaxSec)
			}
		})
	}
}

func stubResumeUpdate(t *testing.T, resumeRsp *types.Res) {
	t.Helper()
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, sandboxID string, opts sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(resumeFromPauseSnapshot, func(ctx context.Context, req *types.UpdateRequest, hostIP string) *types.Res {
		return resumeRsp
	})
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{}}
	})
}
