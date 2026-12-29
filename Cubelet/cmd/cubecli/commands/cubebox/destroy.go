// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"fmt"
	"log"
	"maps"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/google/uuid"
	"github.com/hashicorp/go-multierror"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc"

	"github.com/tencentcloud/CubeSandbox/Cubelet/cmd/cubecli/commands"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

var Destroy = &cli.Command{
	Name:    "destroy",
	Usage:   "destroy cubebox",
	Aliases: []string{"rm"},
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:    "name",
			Aliases: []string{"n"},
			Usage:   "sandboxId",
		},
		&cli.StringFlag{
			Name:  "annotation",
			Usage: "k=v",
		},
		&cli.BoolFlag{
			Name: "all",
			Aliases: []string{
				"a",
			},
			Usage: "destroy all",
		},
		&cli.UintFlag{
			Name:  "concurrency",
			Usage: "maximum concurrent destroys with --all",
			Value: 8,
		},
		&cli.DurationFlag{
			Name:  "item-timeout",
			Usage: "timeout for each destroy with --all",
			Value: 60 * time.Second,
		},
		&cli.BoolFlag{
			Name:    "force",
			Aliases: []string{"f"},
			Usage:   "skip list,just do destroy",
		},
	},
	Action: func(cliCtx *cli.Context) error {
		return runDestroyAction(cliCtx, func(c *cli.Context) (sandboxDestroyClient, func(), error) {
			conn, _, _, err := commands.NewGrpcConn(c)
			if err != nil {
				return nil, nil, err
			}
			return cubebox.NewCubeboxMgrClient(conn), func() { _ = conn.Close() }, nil
		})
	},
}

type sandboxDestroyClient interface {
	List(context.Context, *cubebox.ListCubeSandboxRequest, ...grpc.CallOption) (*cubebox.ListCubeSandboxResponse, error)
	Destroy(context.Context, *cubebox.DestroyCubeSandboxRequest, ...grpc.CallOption) (*cubebox.DestroyCubeSandboxResponse, error)
}

func parseDestroyAllOptions(cliCtx *cli.Context) (int, time.Duration, error) {
	rawConcurrency := cliCtx.Uint("concurrency")
	if rawConcurrency == 0 || rawConcurrency > uint(math.MaxInt) {
		return 0, 0, fmt.Errorf("--concurrency must be between 1 and %d", math.MaxInt)
	}
	itemTimeout := cliCtx.Duration("item-timeout")
	if itemTimeout <= 0 {
		return 0, 0, fmt.Errorf("--item-timeout must be greater than zero")
	}
	return int(rawConcurrency), itemTimeout, nil
}

func parseDestroyAnnotations(cliCtx *cli.Context) map[string]string {
	tmpAnnation := make(map[string]string)
	if cliCtx.IsSet("annotation") {
		kv := cliCtx.String("annotation")
		m := strings.SplitN(kv, "=", 2)
		if len(m) == 2 {
			tmpAnnation[m[0]] = m[1]
		}
	}
	return tmpAnnation
}

func runDestroyAction(cliCtx *cli.Context, newClient func(*cli.Context) (sandboxDestroyClient, func(), error)) error {
	args := cliCtx.Args().Slice()
	if cliCtx.Bool("all") {
		if len(args) > 0 || cliCtx.IsSet("name") {
			return fmt.Errorf("--all cannot be combined with sandbox IDs or --name")
		}
		concurrency, itemTimeout, err := parseDestroyAllOptions(cliCtx)
		if err != nil {
			return err
		}
		client, closeFn, err := newClient(cliCtx)
		if err != nil {
			return err
		}
		if closeFn != nil {
			defer closeFn()
		}
		listCtx, cancel := commands.AppContext(cliCtx)
		defer cancel()
		resp, err := client.List(listCtx, &cubebox.ListCubeSandboxRequest{})
		if err != nil {
			log.Printf("list sandbox error:%v", err)
			return err
		}
		if len(resp.Items) == 0 {
			log.Printf("no any sandbox exits")
			return nil
		}
		ids := make([]string, 0, len(resp.Items))
		for _, cnt := range resp.Items {
			ids = append(ids, cnt.GetId())
		}
		return destroyAllSandboxes(cliCtx, ids, parseDestroyAnnotations(cliCtx), client, concurrency, itemTimeout)
	}

	client, closeFn, err := newClient(cliCtx)
	if err != nil {
		return err
	}
	if closeFn != nil {
		defer closeFn()
	}
	var ids []string
	if len(args) > 0 {
		ids = args
	} else if cliCtx.IsSet("name") {
		ids = append(ids, cliCtx.String("name"))
	}
	if cliCtx.Bool("force") {
		ctx, cancel := commands.AppContext(cliCtx)
		defer cancel()
		req := &cubebox.ListCubeSandboxRequest{}
		resp, err := client.List(ctx, req)
		if err != nil {
			return err
		}
		for _, id := range ids {
			resolved, err := resolveSandboxIDFromList(resp.Items, strings.TrimSpace(id))
			if err != nil {
				return err
			}
			if err = destroy(cliCtx, &cubebox.DestroyCubeSandboxRequest{
				RequestID: uuid.New().String(),
				SandboxID: resolved,
			}, client); err != nil {
				return err
			}
		}
		return nil
	}

	if len(ids) <= 0 {
		log.Printf("should provide sandboxid")
		return fmt.Errorf("should provide sandboxid")
	}
	tmpAnnation := parseDestroyAnnotations(cliCtx)

	ctx, cancel := commands.AppContext(cliCtx)
	defer cancel()
	req := &cubebox.ListCubeSandboxRequest{}
	resp, err := client.List(ctx, req)
	if err != nil {
		log.Printf("list sandbox error:%v", err)
		return err
	}
	if len(resp.Items) == 0 {
		log.Printf("no any sandbox exits")
		return nil
	}

	for _, id := range ids {
		resolved, err := resolveSandboxIDFromList(resp.Items, strings.TrimSpace(id))
		if err != nil {
			return err
		}
		if err = destroy(cliCtx, &cubebox.DestroyCubeSandboxRequest{
			RequestID:   uuid.New().String(),
			SandboxID:   resolved,
			Annotations: tmpAnnation,
		}, client); err != nil {
			return err
		}
	}
	return nil
}

var DestroyAll = &cli.Command{
	Name:  "destroyall",
	Usage: "destroy all cubeboxes",
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:    "force",
			Aliases: []string{"f"},
			Usage:   "remove all",
		},
	},
	Action: func(context *cli.Context) error {
		log.Printf("cubecli destroyall is deprecated, please use: cubecli unsafe rm --all")
		if !commands.AskForConfirm("will destroy ALL of the container, continue only if you confirm", 3) {
			return nil
		}

		conn, ctx, cancel, err := commands.NewGrpcConn(context)
		if err != nil {
			return err
		}
		defer conn.Close()
		defer cancel()
		client := cubebox.NewCubeboxMgrClient(conn)

		req := &cubebox.ListCubeSandboxRequest{}

		resp, err := client.List(ctx, req)
		if err != nil {
			return err
		}

		sandboxes := resp.Items

		if len(sandboxes) == 0 {
			log.Printf("no any Containers")
			return nil
		}
		log.Printf("Sandboxes:%d", len(sandboxes))

		tmpAnnation := parseDestroyAnnotations(context)

		for _, cnt := range sandboxes {
			if len(cnt.Containers) == 0 {
				continue
			}
			sb := cnt.Containers[0]
			if !context.Bool("force") {
				if sb.GetState() != cubebox.ContainerState_CONTAINER_RUNNING {
					continue
				}
			}
			destroy(context, &cubebox.DestroyCubeSandboxRequest{
				RequestID:   uuid.New().String(),
				SandboxID:   cnt.GetId(),
				Annotations: tmpAnnation,
			}, client)
		}
		return nil
	},
}

func destroyAllSandboxes(cliCtx *cli.Context, ids []string, annotations map[string]string, client sandboxDestroyClient, concurrency int, itemTimeout time.Duration) error {
	base := cliCtx.Context
	if base == nil {
		base = context.Background()
	}
	base = namespaces.WithNamespace(base, cliCtx.String("namespace"))
	if cliCtx.IsSet("timeout") && cliCtx.Duration("timeout") > 0 {
		var cancel context.CancelFunc
		base, cancel = context.WithTimeout(base, cliCtx.Duration("timeout"))
		defer cancel()
	}
	return destroySandboxIDs(base, ids, annotations, client, concurrency, itemTimeout)
}

func destroySandboxIDs(ctx context.Context, ids []string, annotations map[string]string, client sandboxDestroyClient, concurrency int, itemTimeout time.Duration) error {
	if concurrency <= 0 {
		return fmt.Errorf("--concurrency must be greater than zero")
	}
	if itemTimeout <= 0 {
		return fmt.Errorf("--item-timeout must be greater than zero")
	}
	if len(ids) == 0 {
		return nil
	}
	jobs := make(chan string)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var result *multierror.Error
	completed := 0
	worker := func() {
		defer wg.Done()
		for id := range jobs {
			itemCtx, cancel := context.WithTimeout(ctx, itemTimeout)
			rsp, err := client.Destroy(itemCtx, &cubebox.DestroyCubeSandboxRequest{
				RequestID:   uuid.New().String(),
				SandboxID:   id,
				Annotations: maps.Clone(annotations),
			})
			cancel()
			if err == nil {
				if rsp == nil || rsp.GetRet() == nil {
					err = fmt.Errorf("empty destroy response")
				} else if rsp.GetRet().GetRetCode() != errorcode.ErrorCode_Success {
					err = fmt.Errorf("ret_code=%d: %s", rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
				}
			}
			mu.Lock()
			completed++
			if err != nil {
				result = multierror.Append(result, fmt.Errorf("destroy sandbox %s: %w", id, err))
				log.Printf("destroy progress %d/%d: %s failed: %v", completed, len(ids), id, err)
			} else {
				log.Printf("destroy progress %d/%d: %s removed", completed, len(ids), id)
			}
			mu.Unlock()
		}
	}
	if concurrency > len(ids) {
		concurrency = len(ids)
	}
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go worker()
	}
	var cancelErr error
feedLoop:
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			cancelErr = err
			break feedLoop
		}
		select {
		case <-ctx.Done():
			cancelErr = ctx.Err()
			break feedLoop
		case jobs <- id:
		}
	}
	close(jobs)
	wg.Wait()
	if cancelErr != nil {
		result = multierror.Append(result, cancelErr)
	}
	return result.ErrorOrNil()
}

func destroy(context *cli.Context, req *cubebox.DestroyCubeSandboxRequest, client sandboxDestroyClient) error {
	log.Printf("destroy sandbox: %s", req.GetSandboxID())
	ctx, cancel := commands.AppContext(context)
	defer cancel()
	rsp, err := client.Destroy(ctx, req)
	if err != nil {
		log.Printf("destroy failure:%v", err)
		return err
	}
	log.Printf("destroy rsp:%+v", rsp)
	return nil
}
