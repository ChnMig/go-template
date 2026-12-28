package msqldb

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"gorm.io/gorm"
)

type queryTimingKey struct{}
type queryStageKey struct{}

// QueryTiming 只在本次上下文内汇总 GORM 操作，不保留 SQL 和参数。
type QueryTiming struct {
	mu      sync.Mutex
	entries map[queryTimingGroup]QueryTimingEntry
	parent  *QueryTiming
}

type queryTimingGroup struct{ stage, operation, table string }

type QueryTimingEntry struct {
	Stage      string  `json:"stage"`
	Operation  string  `json:"operation"`
	Table      string  `json:"table"`
	Count      int64   `json:"count"`
	DurationMS float64 `json:"duration_ms"`
	MaxMS      float64 `json:"max_ms"`
	Errors     int64   `json:"errors"`
	Rows       int64   `json:"rows_affected"`
}

// WithQueryTiming 开启一次独立统计，已有上级统计时也会向上汇总。
func WithQueryTiming(ctx context.Context) (context.Context, *QueryTiming) {
	parent, _ := ctx.Value(queryTimingKey{}).(*QueryTiming)
	t := &QueryTiming{entries: make(map[queryTimingGroup]QueryTimingEntry), parent: parent}
	return context.WithValue(ctx, queryTimingKey{}, t), t
}

// 嵌套范围分别统计，每个父级只累计一次。
func (t *QueryTiming) record(group queryTimingGroup, ms float64, rows int64, failed bool) {
	for current := t; current != nil; current = current.parent {
		current.mu.Lock()
		entry := current.entries[group]
		entry.Stage, entry.Operation, entry.Table = group.stage, group.operation, group.table
		entry.Count++
		entry.DurationMS += ms
		entry.MaxMS = max(entry.MaxMS, ms)
		entry.Rows += max(rows, 0)
		if failed {
			entry.Errors++
		}
		current.entries[group] = entry
		current.mu.Unlock()
	}
}

// WithQueryTimingStage 用固定的阶段名区分鉴权、读取等操作，避免以请求参数分组。
func WithQueryTimingStage(ctx context.Context, stage string) context.Context {
	return context.WithValue(ctx, queryStageKey{}, stage)
}

// Snapshot 按累计耗时降序返回副本，可与正在执行的操作并发使用。
func (t *QueryTiming) Snapshot() []QueryTimingEntry {
	t.mu.Lock()
	out := make([]QueryTimingEntry, 0, len(t.entries))
	for _, entry := range t.entries {
		out = append(out, entry)
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].DurationMS != out[j].DurationMS {
			return out[i].DurationMS > out[j].DurationMS
		}
		if out[i].Stage != out[j].Stage {
			return out[i].Stage < out[j].Stage
		}
		if out[i].Table != out[j].Table {
			return out[i].Table < out[j].Table
		}
		return out[i].Operation < out[j].Operation
	})
	return out
}

// QueryTimingPlugin 仅统计通过 WithQueryTiming 显式启用的上下文。
// 计时覆盖 GORM 的操作回调，不含事务控制语句和 Row 返回之后的 Scan。
type QueryTimingPlugin struct{}

func (QueryTimingPlugin) Name() string { return "http_query_timing" }

func (QueryTimingPlugin) Initialize(db *gorm.DB) error {
	type register func(string, func(*gorm.DB)) error
	operations := []struct {
		name          string
		before, after register
	}{
		{"query", db.Callback().Query().Before("gorm:query").Register, db.Callback().Query().After("gorm:query").Before("gorm:preload").Register},
		{"create", db.Callback().Create().Before("gorm:create").Register, db.Callback().Create().After("gorm:create").Before("gorm:save_after_associations").Register},
		{"update", db.Callback().Update().Before("gorm:update").Register, db.Callback().Update().After("gorm:update").Before("gorm:save_after_associations").Register},
		{"delete", db.Callback().Delete().Before("gorm:delete").Register, db.Callback().Delete().After("gorm:delete").Before("gorm:after_delete").Register},
		{"row", db.Callback().Row().Before("gorm:row").Register, db.Callback().Row().After("gorm:row").Register},
		{"raw", db.Callback().Raw().Before("gorm:raw").Register, db.Callback().Raw().After("gorm:raw").Register},
	}
	for _, operation := range operations {
		key := "http:query_timing:" + operation.name
		if err := operation.before(key+":start", func(tx *gorm.DB) {
			if tx.Error == nil && !tx.DryRun && tx.Statement.Context.Value(queryTimingKey{}) != nil {
				tx.InstanceSet(key, time.Now())
			}
		}); err != nil {
			return err
		}
		if err := operation.after(key+":finish", func(tx *gorm.DB) {
			timing, ok := tx.Statement.Context.Value(queryTimingKey{}).(*QueryTiming)
			if !ok || tx.DryRun {
				return
			}
			value, _ := tx.InstanceGet(key)
			started, ok := value.(time.Time)
			if !ok || started.IsZero() {
				return
			}
			tx.InstanceSet(key, time.Time{})
			// 没有生成 SQL 或被 GORM 的全表写保护拦截时，跳过本次统计。
			if tx.Statement.SQL.Len() == 0 || errors.Is(tx.Error, gorm.ErrMissingWhereClause) {
				return
			}
			ms := float64(time.Since(started)) / float64(time.Millisecond)
			stage, _ := tx.Statement.Context.Value(queryStageKey{}).(string)
			group := queryTimingGroup{stage, operation.name, tx.Statement.Table}
			timing.record(group, ms, tx.RowsAffected, tx.Error != nil)
		}); err != nil {
			return err
		}
	}
	return nil
}
