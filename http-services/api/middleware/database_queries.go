package middleware

import (
	"time"

	"http-services/db/msqldb"
	serviceLog "http-services/utils/log"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// DatabaseQueries 可在 TraceID 之后按路由组启用。仅记录带请求上下文的
// GORM 操作，未使用数据库时不输出。统计结果不参与请求处理。
func DatabaseQueries() gin.HandlerFunc {
	return func(c *gin.Context) {
		logger := serviceLog.FromContext(c)
		if !logger.Core().Enabled(zap.InfoLevel) {
			c.Next()
			return
		}
		started := time.Now()
		ctx, timing := msqldb.WithQueryTiming(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		defer func() {
			durationMS := float64(time.Since(started)) / float64(time.Millisecond)
			entries := timing.Snapshot()
			if len(entries) == 0 {
				return
			}
			var reads, writes, other, rows, failures int64
			var duration float64
			for _, entry := range entries {
				switch entry.Operation {
				case "query", "row":
					reads += entry.Count
				case "create", "update", "delete":
					writes += entry.Count
				default:
					other += entry.Count
				}
				rows += entry.Rows
				failures += entry.Errors
				duration += entry.DurationMS
			}
			logger.Info("http.database.queries",
				zap.Float64("duration_ms", durationMS),
				zap.Int("response_bytes", max(c.Writer.Size(), 0)),
				zap.String("route", c.FullPath()),
				zap.Int64("sql_count", reads+writes+other),
				zap.Int64("sql_read_count", reads),
				zap.Int64("sql_write_count", writes),
				zap.Int64("sql_other_count", other),
				zap.Float64("sql_ms", duration),
				zap.Int64("sql_rows_affected", rows),
				zap.Int64("sql_errors", failures),
				zap.Any("sql_by_stage_table", entries))
		}()
		c.Next()
	}
}
