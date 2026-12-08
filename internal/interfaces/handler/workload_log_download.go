package handler

import (
	"context"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"olixops-k8s-ctl/internal/application"
	"olixops-k8s-ctl/internal/application/api"
)

func downloadWorkloadLogs(service api.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		in, err := decodeJSON[application.WorkloadLogDownloadOptions](c)
		if err != nil {
			operationResult(c, nil, err)
			return
		}
		ctx := c.Request.Context()
		if !in.AllAvailable {
			boundedCtx, cancel := context.WithTimeout(ctx, api.ReadTimeout)
			defer cancel()
			ctx = boundedCtx
		}
		file, err := service.ExportWorkloadLogs(ctx, in)
		if err != nil {
			operationResult(c, nil, err)
			return
		}
		c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
		c.Header("X-Content-Type-Options", "nosniff")
		if file.Stream != nil {
			c.Header("Content-Type", "text/plain; charset=utf-8")
			if err := file.Stream(c.Writer); err != nil {
				if c.Writer.Written() {
					panic(http.ErrAbortHandler)
				}
				c.Header("Content-Disposition", "")
				operationResult(c, nil, err)
			}
			return
		}
		body := io.MultiReader(strings.NewReader(file.Notice), strings.NewReader(file.Text))
		c.DataFromReader(http.StatusOK, int64(len(file.Notice)+len(file.Text)), "text/plain; charset=utf-8", body, nil)
	}
}
