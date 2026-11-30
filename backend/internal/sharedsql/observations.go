package sharedsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	sqlAcquire = iota
	sqlConnect
	sqlExecute
	sqlCommit
	sqlPhases
)

var sqlPhaseNames = [sqlPhases]string{"acquire", "connect", "sql", "commit"}
var sqlBuckets = [...]time.Duration{time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond, 100 * time.Millisecond, 500 * time.Millisecond, time.Second, 3 * time.Second, 5 * time.Second, 10 * time.Second}

const sqlSecondHistory = 120

type PhaseSecond struct {
	Buckets [len(sqlBuckets) + 1]uint64 `json:"buckets"`
	SumUS   int64                       `json:"sum_us"`
}

type ObservationSecond struct {
	At        int64                  `json:"at"`
	ProcessAt int64                  `json:"process_at_ms"`
	MaxOpen   int                    `json:"max_open"`
	PoolReady bool                   `json:"pool_ready"`
	Arrivals  [2]uint64              `json:"arrivals"`
	InFlight  int                    `json:"in_flight_peak"`
	PoolUsed  int                    `json:"pool_used_peak"`
	Waits     int64                  `json:"waits"`
	WaitUS    int64                  `json:"wait_us"`
	Timeouts  [sqlPhases]uint64      `json:"timeouts"`
	Phases    [sqlPhases]PhaseSecond `json:"phases"`
}

func ObservationPhases() ([sqlPhases]string, [len(sqlBuckets)]int64) {
	var micros [len(sqlBuckets)]int64
	for i, duration := range sqlBuckets {
		micros[i] = duration.Microseconds()
	}
	return sqlPhaseNames, micros
}

type sqlHistogram struct {
	buckets [len(sqlBuckets) + 1]uint64
	sum     time.Duration
}

func (h *sqlHistogram) add(elapsed time.Duration) {
	h.buckets[sqlBucket(elapsed)]++
	h.sum += elapsed
}

func sqlBucket(elapsed time.Duration) int {
	i := 0
	for i < len(sqlBuckets) && elapsed > sqlBuckets[i] {
		i++
	}
	return i
}

type Observations struct {
	mu                                  sync.Mutex
	log                                 func(string, ...any)
	active, acquiring, connecting, peak int
	lastSecond                          int64
	secondArrivals, peakSecond          int
	requests                            [2]uint64
	timeouts                            [sqlPhases]uint64
	phases                              [sqlPhases]sqlHistogram
	seconds                             [sqlSecondHistory]ObservationSecond
}

func NewObservations(log func(string, ...any)) *Observations {
	return &Observations{log: log}
}

// second 的调用方持有 mu。完成秒与新到达的请求使用同一把锁划分。
func (o *Observations) second(at int64) *ObservationSecond {
	sample := &o.seconds[at%sqlSecondHistory]
	if sample.At != at {
		*sample = ObservationSecond{At: at, InFlight: o.active}
	}
	return sample
}

func (o *Observations) CompletedSecond(at int64, inUse int) ObservationSecond {
	o.mu.Lock()
	defer o.mu.Unlock()
	sample := *o.second(at)
	next := o.second(at + 1)
	next.InFlight = max(next.InFlight, o.active)
	next.PoolUsed = max(next.PoolUsed, inUse)
	return sample
}

func (o *Observations) addPhase(sample *ObservationSecond, phase int, elapsed time.Duration) {
	o.phases[phase].add(elapsed)
	sample.Phases[phase].Buckets[sqlBucket(elapsed)]++
	sample.Phases[phase].SumUS += elapsed.Microseconds()
}

func (o *Observations) WriteMetrics(w io.Writer, labels string, stats sql.DBStats, openMetrics bool) {
	o.mu.Lock()
	requests, timeouts, phases := o.requests, o.timeouts, o.phases
	active, acquiring, connecting, peak := o.active, o.acquiring, o.connecting, o.peak
	second := 0
	if o.lastSecond == time.Now().Unix() {
		second = o.secondArrivals
	}
	peakSecond := o.peakSecond
	o.mu.Unlock()

	gauges := []struct {
		name  string
		value int
	}{
		{"in_flight", active}, {"acquiring", acquiring}, {"connecting", connecting}, {"in_flight_peak", peak},
		{"arrivals_this_second", second}, {"arrivals_per_second_peak", peakSecond}, {"pool_in_use", stats.InUse}, {"pool_idle", stats.Idle}, {"pool_max_open", stats.MaxOpenConnections},
	}
	for _, row := range gauges {
		fmt.Fprintf(w, "# TYPE opsd_shared_sql_%s gauge\nopsd_shared_sql_%s{%s} %d\n", row.name, row.name, labels, row.value)
	}
	counter := func(name string) {
		if openMetrics {
			name = strings.TrimSuffix(name, "_total")
		}
		fmt.Fprintln(w, "# TYPE "+name+" counter")
	}
	counter("opsd_shared_sql_requests_total")
	fmt.Fprintf(w, "opsd_shared_sql_requests_total{%s,kind=\"read\"} %d\nopsd_shared_sql_requests_total{%s,kind=\"write\"} %d\n", labels, requests[0], labels, requests[1])
	counter("opsd_shared_sql_pool_wait_total")
	fmt.Fprintf(w, "opsd_shared_sql_pool_wait_total{%s} %d\n", labels, stats.WaitCount)
	counter("opsd_shared_sql_pool_wait_seconds_total")
	fmt.Fprintf(w, "opsd_shared_sql_pool_wait_seconds_total{%s} %.6f\n", labels, stats.WaitDuration.Seconds())
	const histogram = "opsd_shared_sql_phase_seconds"
	counter("opsd_shared_sql_timeouts_total")
	for i, phase := range sqlPhaseNames {
		fmt.Fprintf(w, "opsd_shared_sql_timeouts_total{%s,phase=%q} %d\n", labels, phase, timeouts[i])
	}
	fmt.Fprintln(w, "# TYPE "+histogram+" histogram")
	for i, phase := range sqlPhaseNames {
		h := phases[i]
		var count uint64
		for j, value := range sqlBuckets {
			count += h.buckets[j]
			fmt.Fprintf(w, "%s_bucket{%s,phase=%q,le=%q} %d\n", histogram, labels, phase, fmt.Sprint(value.Seconds()), count)
		}
		count += h.buckets[len(sqlBuckets)]
		fmt.Fprintf(w, "%s_bucket{%s,phase=%q,le=\"+Inf\"} %d\n", histogram, labels, phase, count)
		fmt.Fprintf(w, "%s_sum{%s,phase=%q} %.6f\n", histogram, labels, phase, h.sum.Seconds())
		fmt.Fprintf(w, "%s_count{%s,phase=%q} %d\n", histogram, labels, phase, count)
	}
}

type observationKey struct{}

type sqlObservation struct {
	metrics                *Observations
	db                     *sql.DB
	kind, phase            int
	started, phaseStarted  time.Time
	elapsed                [sqlPhases]time.Duration
	connectError, timedOut bool
	wireTimedOut           atomic.Bool
}

func (s *Store) observe(ctx context.Context, kind int) (context.Context, *sqlObservation) {
	if s.observations == nil {
		return ctx, nil
	}
	o := s.observations
	o.mu.Lock()
	now := time.Now()
	o.active++
	o.acquiring++
	o.peak = max(o.active, o.peak)
	o.requests[kind]++
	sample := o.second(now.Unix())
	sample.Arrivals[kind]++
	sample.InFlight = max(sample.InFlight, o.active)
	if o.lastSecond != now.Unix() {
		o.lastSecond, o.secondArrivals = now.Unix(), 0
	}
	o.secondArrivals++
	o.peakSecond = max(o.peakSecond, o.secondArrivals)
	o.mu.Unlock()
	timing := &sqlObservation{metrics: o, db: s.DB, kind: kind, phase: sqlAcquire, started: now, phaseStarted: now}
	return context.WithValue(ctx, observationKey{}, timing), timing
}

func (s *Store) ObserveRead(ctx context.Context) (context.Context, func(error)) {
	traced, timing := s.observe(ctx, 0)
	return traced, func(err error) { timing.finish(traced, err) }
}

func observation(ctx context.Context) *sqlObservation {
	timing, _ := ctx.Value(observationKey{}).(*sqlObservation)
	return timing
}

func (t *sqlObservation) enter(phase int) {
	if t == nil || t.phase == phase {
		return
	}
	now := time.Now()
	t.elapsed[t.phase] += now.Sub(t.phaseStarted)
	if t.phase == sqlAcquire || phase == sqlAcquire {
		inUse := 0
		if phase == sqlExecute {
			inUse = t.db.Stats().InUse
		}
		t.metrics.mu.Lock()
		if phase == sqlAcquire {
			t.metrics.acquiring++
			t.connectError = false
		} else {
			t.metrics.acquiring--
			sample := t.metrics.second(time.Now().Unix())
			sample.PoolUsed = max(sample.PoolUsed, inUse)
		}
		t.metrics.mu.Unlock()
	}
	t.phase, t.phaseStarted = phase, now
}

func (t *sqlObservation) finish(ctx context.Context, err error) {
	if t == nil {
		return
	}
	elapsed := time.Since(t.started)
	t.elapsed[t.phase] += time.Since(t.phaseStarted)
	timeout := err != nil && (t.timedOut || t.wireTimedOut.Load() || sqlTimeout(err) || errors.Is(ctx.Err(), context.DeadlineExceeded))
	phase := t.phase
	if phase == sqlAcquire && t.connectError {
		phase = sqlConnect
	}
	o := t.metrics
	o.mu.Lock()
	active, acquiring, connecting := o.active, o.acquiring, o.connecting
	sample := o.second(time.Now().Unix())
	for _, phase := range []int{sqlAcquire, sqlExecute, sqlCommit} {
		if t.elapsed[phase] > 0 {
			o.addPhase(sample, phase, t.elapsed[phase])
		}
	}
	if timeout {
		o.timeouts[phase]++
		sample.Timeouts[phase]++
	}
	o.active--
	if t.phase == sqlAcquire {
		o.acquiring--
	}
	o.mu.Unlock()
	if timeout && o.log != nil {
		pool := t.db.Stats()
		remaining := int64(-1)
		if deadline, ok := ctx.Deadline(); ok {
			remaining = max(0, time.Until(deadline).Milliseconds())
		}
		o.log("共享 SQL 超时 kind=%s phase=%s elapsed_ms=%d acquire_ms=%d connect_ms=%d sql_ms=%d commit_ms=%d in_flight=%d acquiring=%d connecting=%d pool_in_use=%d pool_idle=%d pool_wait_count=%d remaining_ms=%d",
			[2]string{"read", "write"}[t.kind], sqlPhaseNames[phase], elapsed.Milliseconds(), t.elapsed[sqlAcquire].Milliseconds(), t.elapsed[sqlConnect].Milliseconds(),
			t.elapsed[sqlExecute].Milliseconds(), t.elapsed[sqlCommit].Milliseconds(), active, acquiring, connecting, pool.InUse, pool.Idle, pool.WaitCount, remaining)
	}
}

func sqlTimeout(err error) bool {
	var timed net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timed) && timed.Timeout()
}

type observedConnector struct {
	driver.Connector
	metrics *Observations
}

type sqlWireKey struct{}

type observedSQLSocket struct {
	*net.TCPConn
	active *atomic.Pointer[sqlObservation]
}

func dialObservedSQL(ctx context.Context, network, address string) (net.Conn, error) {
	var dial net.Dialer
	conn, err := dial.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		if active, ok := ctx.Value(sqlWireKey{}).(*atomic.Pointer[sqlObservation]); ok {
			return &observedSQLSocket{TCPConn: tcp, active: active}, nil
		}
	}
	return conn, nil
}

func (c *observedSQLSocket) Read(p []byte) (int, error) {
	n, err := c.TCPConn.Read(p)
	c.recordTimeout(err)
	return n, err
}

func (c *observedSQLSocket) Write(p []byte) (int, error) {
	n, err := c.TCPConn.Write(p)
	c.recordTimeout(err)
	return n, err
}

// 驱动会把部分套接字超时转换成 ErrInvalidConn。
func (c *observedSQLSocket) recordTimeout(err error) {
	if err != nil && sqlTimeout(err) {
		if t := c.active.Load(); t != nil {
			t.wireTimedOut.Store(true)
		}
	}
}

// 保留 MySQL 驱动供 database/sql 使用的可选接口与原有重试行为。
type observableMySQLConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.Execer
	driver.ExecerContext
	driver.NamedValueChecker
	driver.Pinger
	driver.Queryer
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
}

func (c observedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	start := time.Now()
	o := c.metrics
	o.mu.Lock()
	o.connecting++
	o.mu.Unlock()
	active := new(atomic.Pointer[sqlObservation])
	active.Store(observation(ctx))
	conn, err := c.Connector.Connect(context.WithValue(ctx, sqlWireKey{}, active))
	elapsed := time.Since(start)
	o.mu.Lock()
	o.addPhase(o.second(time.Now().Unix()), sqlConnect, elapsed)
	o.connecting--
	o.mu.Unlock()
	if t := observation(ctx); t != nil {
		t.elapsed[sqlConnect] += elapsed
		t.connectError = err != nil
	}
	if err != nil {
		return nil, err
	}
	if mysql, ok := conn.(observableMySQLConn); ok {
		return observedConnection{observableMySQLConn: mysql, active: active}, nil
	}
	return conn, nil
}

type observedConnection struct {
	observableMySQLConn
	active *atomic.Pointer[sqlObservation]
}

func (c observedConnection) ResetSession(ctx context.Context) error {
	c.active.Store(observation(ctx))
	return c.observableMySQLConn.ResetSession(ctx)
}

func (c observedConnection) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	t := observation(ctx)
	if t != nil {
		c.active.Store(t)
	}
	t.enter(sqlExecute)
	rows, err := c.observableMySQLConn.QueryContext(ctx, query, args)
	if errors.Is(err, driver.ErrBadConn) {
		t.enter(sqlAcquire)
	}
	return rows, err
}

func (c observedConnection) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	t := observation(ctx)
	if t != nil {
		c.active.Store(t)
	}
	t.enter(sqlExecute)
	tx, err := c.observableMySQLConn.BeginTx(ctx, options)
	if errors.Is(err, driver.ErrBadConn) {
		t.enter(sqlAcquire)
	}
	return tx, err
}
