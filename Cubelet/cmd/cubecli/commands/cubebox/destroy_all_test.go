// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc"

	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type massDestroyFake struct {
	mu                sync.Mutex
	active, maxActive int
	listCalls         int
	listItems         []*pb.CubeSandbox
	calls             []string
	requestIDs        []string
	namespaces        []string
	destroyFn         func(context.Context, *pb.DestroyCubeSandboxRequest) (*pb.DestroyCubeSandboxResponse, error)
}

func (f *massDestroyFake) List(_ context.Context, _ *pb.ListCubeSandboxRequest, _ ...grpc.CallOption) (*pb.ListCubeSandboxResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	return &pb.ListCubeSandboxResponse{Items: f.listItems}, nil
}

func (f *massDestroyFake) Destroy(ctx context.Context, req *pb.DestroyCubeSandboxRequest, _ ...grpc.CallOption) (*pb.DestroyCubeSandboxResponse, error) {
	f.mu.Lock()
	f.active++
	if f.active > f.maxActive {
		f.maxActive = f.active
	}
	f.calls = append(f.calls, req.SandboxID)
	f.requestIDs = append(f.requestIDs, req.RequestID)
	if ns, ok := namespaces.Namespace(ctx); ok {
		f.namespaces = append(f.namespaces, ns)
	}
	fn := f.destroyFn
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.active--; f.mu.Unlock() }()

	if fn != nil {
		return fn(ctx, req)
	}

	switch req.SandboxID {
	case "timeout":
		<-ctx.Done()
		return nil, ctx.Err()
	case "business-error":
		return &pb.DestroyCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Unknown, RetMsg: "failed"}}, nil
	default:
		time.Sleep(20 * time.Millisecond)
		return &pb.DestroyCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}, nil
	}
}

func runDestroyCLI(t *testing.T, ctx context.Context, fake *massDestroyFake, args ...string) (bool, error) {
	t.Helper()
	dialed := false
	cmd := *Destroy
	cmd.Action = func(cliCtx *cli.Context) error {
		return runDestroyAction(cliCtx, func(*cli.Context) (sandboxDestroyClient, func(), error) {
			dialed = true
			return fake, func() {}, nil
		})
	}
	app := &cli.App{
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "namespace", Value: "default"},
			&cli.DurationFlag{Name: "timeout", Value: 60 * time.Second},
		},
		Commands: []*cli.Command{&cmd},
	}
	fullArgs := append([]string{"cubecli"}, args...)
	err := app.RunContext(ctx, fullArgs)
	return dialed, err
}

func TestDestroyAllEmptyNodeSucceedsWithSingleList(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "all", args: []string{"destroy", "--all"}},
		{name: "all_force", args: []string{"destroy", "--all", "--force"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &massDestroyFake{}
			dialed, err := runDestroyCLI(t, context.Background(), fake, tc.args...)
			require.NoError(t, err)
			assert.True(t, dialed)
			assert.Equal(t, 1, fake.listCalls)
			assert.Empty(t, fake.calls)
		})
	}
}

func TestDestroyAllRejectsMutuallyExclusiveArgsBeforeDial(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "positional_arg", args: []string{"destroy", "--all", "sb-1"}},
		{name: "name_flag", args: []string{"destroy", "--all", "--name", "sb-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &massDestroyFake{}
			dialed, err := runDestroyCLI(t, context.Background(), fake, tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--all cannot be combined")
			assert.False(t, dialed)
			assert.Zero(t, fake.listCalls)
			assert.Empty(t, fake.calls)
		})
	}
}

func TestDestroyAllRejectsInvalidOptionsBeforeDial(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "zero_concurrency", args: []string{"destroy", "--all", "--concurrency", "0"}},
		{name: "zero_item_timeout", args: []string{"destroy", "--all", "--item-timeout", "0s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &massDestroyFake{}
			dialed, err := runDestroyCLI(t, context.Background(), fake, tc.args...)
			require.Error(t, err)
			assert.False(t, dialed)
			assert.Zero(t, fake.listCalls)
		})
	}
}

func TestDestroyAllSingleListNamespaceAndExplicitTimeout(t *testing.T) {
	fake := &massDestroyFake{
		listItems: []*pb.CubeSandbox{{Id: "sb-1"}, {Id: "sb-2"}},
		destroyFn: func(ctx context.Context, req *pb.DestroyCubeSandboxRequest) (*pb.DestroyCubeSandboxResponse, error) {
			return &pb.DestroyCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}, nil
		},
	}
	dialed, err := runDestroyCLI(t, context.Background(), fake, "--namespace", "custom-ns", "destroy", "--all", "--concurrency", "2", "--item-timeout", "5s")
	require.NoError(t, err)
	assert.True(t, dialed)
	assert.Equal(t, 1, fake.listCalls, "--all must list only once")
	assert.ElementsMatch(t, []string{"sb-1", "sb-2"}, fake.calls)
	assert.Equal(t, []string{"custom-ns", "custom-ns"}, fake.namespaces)
}

func TestDestroySandboxIDsBoundsConcurrencyAndAggregatesErrors(t *testing.T) {
	fake := &massDestroyFake{}
	ids := []string{"one", "timeout", "two", "business-error", "three"}
	err := destroySandboxIDs(context.Background(), ids, nil, fake, 2, 40*time.Millisecond)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "destroy sandbox timeout")
	assert.Contains(t, err.Error(), "destroy sandbox business-error")
	fake.mu.Lock()
	defer fake.mu.Unlock()
	assert.LessOrEqual(t, fake.maxActive, 2)
	assert.ElementsMatch(t, ids, fake.calls, "one failure must not stop later cleanup")
}

func TestDestroySandboxIDsDeterministicConcurrencyBarrier(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	fake := &massDestroyFake{
		destroyFn: func(_ context.Context, _ *pb.DestroyCubeSandboxRequest) (*pb.DestroyCubeSandboxResponse, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return &pb.DestroyCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}, nil
		},
	}
	ids := []string{"sb-1", "sb-2", "sb-3", "sb-4"}
	done := make(chan error, 1)
	go func() {
		done <- destroySandboxIDs(context.Background(), ids, nil, fake, 2, time.Second)
	}()
	<-started
	<-started
	releaseOnce.Do(func() { close(release) })
	require.NoError(t, <-done)

	fake.mu.Lock()
	defer fake.mu.Unlock()
	assert.Equal(t, 2, fake.maxActive)
	assert.ElementsMatch(t, ids, fake.calls)
}

func TestDestroySandboxIDsRejectsInvalidArgsWithoutDeadlock(t *testing.T) {
	fake := &massDestroyFake{}
	require.Error(t, destroySandboxIDs(context.Background(), []string{"sb-1"}, nil, fake, 0, time.Second))
	require.Error(t, destroySandboxIDs(context.Background(), []string{"sb-1"}, nil, fake, -1, time.Second))
	require.Error(t, destroySandboxIDs(context.Background(), []string{"sb-1"}, nil, fake, 2, 0))
	require.Error(t, destroySandboxIDs(context.Background(), []string{"sb-1"}, nil, fake, 2, -time.Second))
	assert.Empty(t, fake.calls)
}

func TestDestroySandboxIDsStopsDispatchOnParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	fake := &massDestroyFake{
		destroyFn: func(callCtx context.Context, _ *pb.DestroyCubeSandboxRequest) (*pb.DestroyCubeSandboxResponse, error) {
			close(entered)
			<-callCtx.Done()
			return nil, callCtx.Err()
		},
	}
	ids := []string{"sb-1", "sb-2", "sb-3", "sb-4"}
	errCh := make(chan error, 1)
	go func() {
		errCh <- destroySandboxIDs(ctx, ids, nil, fake, 1, 5*time.Second)
	}()
	<-entered
	cancel()
	err := <-errCh
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	assert.Equal(t, []string{"sb-1"}, fake.calls, "remaining sandboxes must not be dispatched after cancellation")
}

func TestDestroySandboxIDsEmptyResponsesAnnotationsCloneRequestIDsAndNamespace(t *testing.T) {
	callerAnnotations := map[string]string{"reason": "cleanup"}
	fake := &massDestroyFake{
		destroyFn: func(_ context.Context, req *pb.DestroyCubeSandboxRequest) (*pb.DestroyCubeSandboxResponse, error) {
			req.Annotations["mutated-by"] = req.SandboxID
			switch req.SandboxID {
			case "nil-rsp":
				return nil, nil
			case "nil-ret":
				return &pb.DestroyCubeSandboxResponse{}, nil
			default:
				return &pb.DestroyCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}, nil
			}
		},
	}
	ctx := namespaces.WithNamespace(context.Background(), "tenant-a")
	ids := []string{"nil-rsp", "nil-ret", "ok-1", "ok-2"}
	err := destroySandboxIDs(ctx, ids, callerAnnotations, fake, 4, time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "destroy sandbox nil-rsp: empty destroy response")
	assert.Contains(t, err.Error(), "destroy sandbox nil-ret: empty destroy response")
	assert.Equal(t, map[string]string{"reason": "cleanup"}, callerAnnotations, "caller annotations map must not be mutated")

	fake.mu.Lock()
	defer fake.mu.Unlock()
	seenReqIDs := make(map[string]struct{}, len(fake.requestIDs))
	for _, rid := range fake.requestIDs {
		require.NotEmpty(t, rid)
		seenReqIDs[rid] = struct{}{}
	}
	assert.Len(t, seenReqIDs, len(ids), "every destroy RPC must carry a unique RequestID")
	assert.Equal(t, []string{"tenant-a", "tenant-a", "tenant-a", "tenant-a"}, fake.namespaces)
}

func TestDestroySandboxIDsEmpty(t *testing.T) {
	err := destroySandboxIDs(context.Background(), nil, nil, &massDestroyFake{}, 8, time.Second)
	require.NoError(t, err)
}
