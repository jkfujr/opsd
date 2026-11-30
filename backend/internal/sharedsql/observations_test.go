package sharedsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

type timedConnector string

func (c timedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if c == "connect" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &timedSQLConn{phase: string(c)}, nil
}
func (timedConnector) Driver() driver.Driver { return nil }

type timedSQLConn struct {
	observableMySQLConn
	phase string
}

func (*timedSQLConn) Close() error                       { return nil }
func (*timedSQLConn) IsValid() bool                      { return true }
func (*timedSQLConn) ResetSession(context.Context) error { return nil }
func (c *timedSQLConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.phase == "sql" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &observationRows{}, nil
}
func (*timedSQLConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (c *timedSQLConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return observedTestTx{ctx}, nil
}

type observationRows struct{ done bool }

func (*observationRows) Columns() []string { return []string{"cluster_id", "schema_version", "phase"} }
func (*observationRows) Close() error      { return nil }
func (r *observationRows) Next(values []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	values[0], values[1], values[2] = "cluster", int64(SchemaVersion), "active"
	return nil
}

type observedTestTx struct{ ctx context.Context }

func (tx observedTestTx) Commit() error {
	<-tx.ctx.Done()
	return tx.ctx.Err()
}
func (observedTestTx) Rollback() error { return nil }

func TestSharedSQLObservationsSeparateTimeoutPhases(t *testing.T) {
	for _, phase := range []string{"acquire", "connect", "sql", "commit"} {
		t.Run(phase, func(t *testing.T) {
			var logs []string
			metrics := NewObservations(func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
			db := sql.OpenDB(observedConnector{Connector: timedConnector(phase), metrics: metrics})
			defer db.Close()
			db.SetMaxOpenConns(1)
			store := &Store{DB: db, Cluster: "cluster", observations: metrics}
			if phase == "acquire" {
				conn, err := db.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			first := time.Now().Unix()
			var err error
			if phase == "commit" {
				err = store.Transact(ctx, "", false, func(*Tx) error { return nil })
			} else {
				_, err = store.Phase(ctx)
			}
			if err == nil || len(logs) != 1 || !strings.Contains(logs[0], "phase="+phase+" ") {
				t.Fatal("超时阶段不符", err, logs)
			}
			if phase == "acquire" && !strings.Contains(logs[0], "acquiring=1 connecting=0 pool_in_use=1 pool_idle=0 pool_wait_count=1") {
				t.Fatal("池占用或等待数不符", logs)
			}
			var report strings.Builder
			metrics.WriteMetrics(&report, `node_id="node"`, db.Stats(), false)
			for _, want := range []string{
				"opsd_shared_sql_in_flight{node_id=\"node\"} 0",
				"opsd_shared_sql_arrivals_per_second_peak{node_id=\"node\"} 1",
				"opsd_shared_sql_phase_seconds_count{node_id=\"node\",phase=\"" + phase + "\"} 1",
				"opsd_shared_sql_timeouts_total{node_id=\"node\",phase=\"" + phase + "\"} 1",
			} {
				if !strings.Contains(report.String(), want) {
					t.Fatal("缺少分段指标", want)
				}
			}
			var arrivals, expired uint64
			for second := first; second <= time.Now().Unix(); second++ {
				sample := metrics.CompletedSecond(second, 0)
				arrivals += sample.Arrivals[0] + sample.Arrivals[1]
				for i, name := range sqlPhaseNames {
					if name == phase {
						expired += sample.Timeouts[i]
					}
				}
			}
			if arrivals != 1 || expired != 1 {
				t.Fatalf("秒级到达或分段超时不符：%d/%d", arrivals, expired)
			}
		})
	}
}
