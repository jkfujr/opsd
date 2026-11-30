package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/jkfujr/opsd/internal/storage"
)

func (n *Node) sharedSQLHistoryLoop() {
	rows := make(chan storage.HistoryRow, storage.HistoryBatch)
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.saveSharedSQLSeconds(rows)
	}()
	defer func() {
		close(rows)
		<-done
	}()

	started := time.Now()
	nextSecond := time.NewTimer(time.Until(started.Truncate(time.Second).Add(time.Second)))
	defer nextSecond.Stop()
	var previousPool *sql.DB
	var previousStats sql.DBStats
	var lastSecond int64
	var dropped bool
	for {
		select {
		case <-n.ctx.Done():
			return
		case tick := <-nextSecond.C:
			nextSecond.Reset(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
			at := tick.Unix() - 1
			if at <= lastSecond || at <= started.Unix() {
				continue
			}
			lastSecond = at
			n.sharedMu.Lock()
			state, store := n.sharedLocal, n.shared
			n.sharedMu.Unlock()
			if state == nil {
				continue
			}
			var pool *sql.DB
			var stats sql.DBStats
			if store != nil {
				pool, stats = store.DB, store.DB.Stats()
			}
			sample := n.sharedSQLMetrics.CompletedSecond(at, stats.InUse)
			sample.ProcessAt = started.UnixMilli()
			sample.MaxOpen, sample.PoolReady = n.sharedSQLMaxOpen, pool != nil
			if sample.PoolReady {
				sample.MaxOpen = stats.MaxOpenConnections
			}
			waitStats := stats
			if previousPool != pool {
				waitStats = sql.DBStats{}
				if previousPool != nil {
					waitStats = previousPool.Stats()
				}
				sample.Waits, sample.WaitUS = stats.WaitCount, stats.WaitDuration.Microseconds()
			}
			sample.Waits += waitStats.WaitCount - previousStats.WaitCount
			sample.WaitUS += (waitStats.WaitDuration - previousStats.WaitDuration).Microseconds()
			previousPool, previousStats = pool, stats

			body, _ := json.Marshal(sample)
			select {
			case rows <- storage.HistoryRow{At: at, Body: body}:
				dropped = false
			default:
				if !dropped && n.Log != nil {
					n.Log("共享 SQL 观测写入积压，开始出现缺秒")
				}
				dropped = true
			}
		}
	}
}

func (n *Node) saveSharedSQLSeconds(rows <-chan storage.HistoryRow) {
	var history *storage.LocalHistory
	defer func() {
		if history != nil {
			_ = history.Close()
		}
	}()
	pending := make([]storage.HistoryRow, 0, storage.HistoryBatch)
	var nextWrite, nextPrune time.Time
	var lastError string
	flush := func() {
		if len(pending) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var err error
		if history == nil {
			history, err = storage.OpenSharedSQLHistory(ctx, n.sharedSQLHistoryPath, n.ID)
		}
		if err == nil && !time.Now().Before(nextPrune) {
			err = history.Prune(ctx, time.Now().Add(-storage.SharedSQLHistoryRetention).Unix())
			if err == nil {
				nextPrune = time.Now().Add(time.Hour)
			}
		}
		if err == nil {
			err = history.Save(ctx, pending)
		}
		if err != nil {
			if lastError != err.Error() && n.Log != nil {
				n.Log("共享 SQL 观测写入失败 error=%v", err)
			}
			lastError = err.Error()
			nextWrite = time.Now().Add(5 * time.Second)
			return
		}
		lastError = ""
		pending = pending[:0]
	}
	for row := range rows {
		if len(pending) < cap(pending) {
			pending = append(pending, row)
		}
		if len(pending) >= 5 && !time.Now().Before(nextWrite) {
			flush()
		}
	}
	flush()
}
