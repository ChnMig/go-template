package msqldb

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 只替换连接，保留 GORM 的真实 SQL 构造和回调顺序。
type timingPool struct{ gorm.ConnPool }
type timingResult struct{}

func (timingResult) LastInsertId() (int64, error) { return 1, nil }
func (timingResult) RowsAffected() (int64, error) { return 1, nil }

func (timingPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return timingResult{}, nil
}

func (timingPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, context.DeadlineExceeded
}

func timingDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(mysql.New(mysql.Config{
		Conn: timingPool{}, SkipInitializeWithVersion: true,
	}), &gorm.Config{
		SkipDefaultTransaction: true, DisableAutomaticPing: true,
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Use(QueryTimingPlugin{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestQueryTimingCallbacks(t *testing.T) {
	db := timingDB(t)
	ctx, timing := WithQueryTiming(t.Context())
	ctx = WithQueryTimingStage(ctx, "load")
	type item struct {
		ID   uint
		Name string
	}
	q := db.WithContext(ctx)
	for _, result := range []*gorm.DB{
		q.Create(&item{Name: "one"}),
		q.Model(&item{ID: 1}).Update("name", "two"),
		q.Delete(&item{ID: 1}),
		q.Exec("SELECT 1"),
	} {
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("write changed: rows=%d err=%v", result.RowsAffected, result.Error)
		}
	}
	// 构造子查询、显式 DryRun 和全表写保护均不应增加计数。
	sub := q.Model(&item{}).Select("id")
	if err := q.Where("id IN (?)", sub).Find(&[]item{}).Error; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("query error changed: %v", err)
	}
	if _, err := q.Raw("SELECT 1").Rows(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("rows error changed: %v", err)
	}
	if err := q.Session(&gorm.Session{DryRun: true}).Find(&[]item{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := q.Delete(&item{}).Error; !errors.Is(err, gorm.ErrMissingWhereClause) {
		t.Fatal(err)
	}
	want := map[string]int64{"query": 1, "row": 1, "create": 0, "delete": 0, "update": 0, "raw": 0}
	for _, e := range timing.Snapshot() {
		failures, ok := want[e.Operation]
		if !ok || e.Count != 1 || e.Stage != "load" || e.Errors != failures || e.Rows != 1-failures || e.DurationMS < 0 || e.MaxMS != e.DurationMS {
			t.Fatalf("unexpected metrics: %+v", e)
		}
		if e.Operation != "row" && e.Operation != "raw" && e.Table != "items" {
			t.Fatalf("unexpected table: %+v", e)
		}
		delete(want, e.Operation)
	}
	if len(want) != 0 {
		t.Fatalf("missing operations: %v", want)
	}
}

func TestQueryTimingNestedAndConcurrentScopes(t *testing.T) {
	db := timingDB(t)
	parent, outer := WithQueryTiming(t.Context())
	child, inner := WithQueryTiming(parent)
	other, separate := WithQueryTiming(t.Context())
	var wg sync.WaitGroup
	for _, ctx := range []context.Context{parent, child, child, other, t.Context()} {
		wg.Go(func() {
			if err := db.WithContext(ctx).Exec("SELECT 1").Error; err != nil {
				t.Error(err)
			}
			_ = outer.Snapshot()
		})
	}
	wg.Wait()
	for timing, count := range map[*QueryTiming]int64{outer: 3, inner: 2, separate: 1} {
		entries := timing.Snapshot()
		if len(entries) != 1 || entries[0].Count != count || entries[0].Rows != count {
			t.Fatalf("want %d operations, got %+v", count, entries)
		}
		entries[0].Count = 999
		if timing.Snapshot()[0].Count != count {
			t.Fatal("snapshot changed the collector")
		}
	}
}
