package middleware

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"http-services/db/msqldb"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

type queryLogPool struct{ gorm.ConnPool }

func (queryLogPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return driver.RowsAffected(2), nil
}

func TestDatabaseQueries(t *testing.T) {
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: queryLogPool{}, SkipInitializeWithVersion: true}), &gorm.Config{DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Use(msqldb.QueryTimingPlugin{}); err != nil {
		t.Fatal(err)
	}
	logger, output := requestParamsTestLogger()
	t.Cleanup(zap.ReplaceGlobals(logger))
	r := gin.New()
	r.Use(TraceID(), DatabaseQueries())
	r.GET("/empty", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.GET("/load", func(c *gin.Context) {
		ctx := msqldb.WithQueryTimingStage(c.Request.Context(), "lookup")
		if err := db.WithContext(ctx).Exec("SELECT ?", "not-in-summary").Error; err != nil {
			t.Fatal(err)
		}
		c.String(http.StatusOK, "ok")
	})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/empty", nil))
	// 禁用 Info 日志时仍执行 handler，但不创建请求统计。
	undo := zap.ReplaceGlobals(zap.NewNop())
	silent := httptest.NewRecorder()
	r.ServeHTTP(silent, httptest.NewRequest(http.MethodGet, "/load", nil))
	undo()
	if silent.Code != http.StatusOK || silent.Body.String() != "ok" {
		t.Fatalf("disabled logger changed response: %s", silent.Body)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/load", nil))
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("response changed: %d %q", w.Code, w.Body.String())
	}
	entries := filterRequestLogs(t, output, "msg", "http.database.queries")
	if len(entries) != 1 || strings.Contains(output.String(), "not-in-summary") {
		t.Fatalf("unexpected summary: %s", output)
	}
	got := entries[0]
	trace := w.Header().Get(TraceIDHeader)
	if got["route"] != "/load" || trace == "" || got["trace_id"] != trace || got["sql_count"] != float64(1) ||
		got["sql_other_count"] != float64(1) || got["sql_rows_affected"] != float64(2) || got["sql_errors"] != float64(0) ||
		got["response_bytes"] != float64(2) || !strings.Contains(output.String(), `"stage":"lookup"`) {
		t.Fatalf("bad query summary: %+v", got)
	}
}
