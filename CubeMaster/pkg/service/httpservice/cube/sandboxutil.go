// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

const defaultCreateSandboxTimeout = 600 * time.Second

func createSandboxWriteDeadlineBudget() time.Duration {
	timeout := defaultCreateSandboxTimeout
	if cfg := config.GetConfig(); cfg != nil && cfg.CubeletConf != nil && cfg.CubeletConf.CreateTimeoutInsec > 0 {
		timeout = time.Duration(cfg.CubeletConf.CreateTimeoutInsec) * time.Second
	}
	return timeout + snapshotResponseWriteDeadlineBuffer
}

func createSandboxGinHandler(c *gin.Context) {
	extendWriteDeadline(c.Writer, createSandboxWriteDeadlineBudget())
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, createSandbox(c.Request, rt))
}

func deleteSandboxGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, deleteSandbox(c.Request, rt))
}

// deleteSandboxByIDGinHandler serves DELETE /cube/sandbox/:sandbox_id.
func deleteSandboxByIDGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, deleteSandboxByID(c.Request, rt, c.Param("sandbox_id")))
}
