package sharedsql

import (
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRequestIsolationOnSchemaTwo(t *testing.T) {
	dsn := os.Getenv("OPSD_STAGE2_TEST_DSN")
	if dsn == "" {
		if os.Getenv("OPSD_DATABASE_TEST") != "1" {
			t.Skip("需要独立 MariaDB 测试库")
		}
		dsn = reservationTestDSN(t)
	}
	ctx := t.Context()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cluster := "stage2-test"
	if err = Initialize(ctx, db, cluster); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, "UPDATE shared_metadata SET phase='active' WHERE id=1 AND cluster_id=?", cluster); err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: db, Cluster: cluster}
	origin := strings.Repeat("a", 32)
	entry := Receipt{Actor: "actor:" + time.Now().Format("150405.000000"), Key: "request", Digest: strings.Repeat("1", 64), Kind: "renameNode", ResourceID: strings.Repeat("b", 32), Result: []byte("encrypted"), CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	const operation = "operation-one"
	if _, err = store.RegisterRequest(ctx, "", entry, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Receipt(ctx, Receipt{Origin: origin, Actor: entry.Actor, Key: entry.Key}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("dev.3 不应命中内部登记：%v", err)
	}
	other := entry
	other.Digest = strings.Repeat("2", 64)
	if _, err = store.RegisterRequest(ctx, "", other, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("同键异参应冲突：%v", err)
	}
	replay := entry
	replay.Result = []byte("different encryption output")
	replay.CreatedAt = entry.CreatedAt.Add(time.Hour)
	registered, err := store.RegisterRequest(ctx, "", replay, "")
	if err != nil || string(registered.Result) != string(entry.Result) || !registered.CreatedAt.Equal(entry.CreatedAt) {
		t.Fatalf("同键不得刷新登记时间或密文：%v", err)
	}
	claim := func(key, id string) error {
		return store.Transact(ctx, "", false, func(tx *Tx) error {
			return tx.ClaimRequestIntent(ctx, entry.Actor, entry.Digest, key, id, "", false)
		})
	}
	var wg sync.WaitGroup
	status := make(chan error, 2)
	wg.Go(func() { status <- claim(entry.Key, operation) })
	wg.Go(func() { status <- claim("other-key", "operation-two") })
	wg.Wait()
	close(status)
	success, conflict := 0, 0
	for err := range status {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrConflict):
			conflict++
		default:
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("并发认领应只有一个成功，成功=%d 冲突=%d", success, conflict)
	}
	intent, err := store.RequestIntent(ctx, entry.Actor, entry.Digest)
	if err != nil || !errors.Is(claim(string(intent.Result), intent.ResourceID), ErrRequestAlreadyDispatched) {
		t.Fatalf("原键重放应保留已派发状态：%v", err)
	}
	write := func(tx *Tx) error {
		return tx.SaveReceipt(ctx, Receipt{Origin: origin, Actor: entry.Actor, Key: entry.Key, Digest: entry.Digest, Kind: "operation", ResourceID: operation, Result: []byte("{}")})
	}
	if err = store.Transact(ctx, "", false, write); err != nil {
		t.Fatal(err)
	}
	old, err := store.Receipt(ctx, Receipt{Origin: origin, Actor: entry.Actor, Key: entry.Key, Digest: entry.Digest})
	if err != nil || old.ResourceID != operation || old.Kind != "operation" {
		t.Fatalf("dev.3 回执必须按原来源读回：%v", err)
	}
	if _, err := store.Receipt(ctx, Receipt{Origin: strings.Repeat("c", 32), Actor: entry.Actor, Key: entry.Key}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("换已认证来源后原接口必须查无记录：%v", err)
	}
	var version, registrationBytes int
	if err = db.QueryRowContext(ctx, "SELECT schema_version FROM shared_metadata WHERE id=1").Scan(&version); err != nil || version != 2 {
		t.Fatalf("登记和回执保持 schema 2：%d %v", version, err)
	}
	if err = db.QueryRowContext(ctx, "SELECT OCTET_LENGTH(result) FROM shared_requests WHERE origin=? AND actor=? AND request_key=?", registrationOrigin, entry.Actor, entry.Key).Scan(&registrationBytes); err != nil || registrationBytes != len(entry.Result) {
		t.Fatalf("数据库应原样保存凭证密文：%d %v", registrationBytes, err)
	}
	if err = store.MarkRegistrationChecked(ctx, "", entry.Actor, entry.Key); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.RequestRegistrations(ctx, entry.Actor); err != nil || len(pending) != 0 {
		t.Fatalf("已核对登记应退出待核对列表：%v %+v", err, pending)
	}
	if read, err := store.RequestRegistration(ctx, entry.Actor, entry.Key); err != nil || string(read.Result) != string(entry.Result) {
		t.Fatalf("已核对后原键和密文继续可读：%v", err)
	}
}

func reservationTestDSN(t *testing.T) string {
	t.Helper()
	ctx := t.Context()
	db := exec.CommandContext(ctx, "docker", "run", "-d", "--rm", "-p", "127.0.0.1::3306", "-e", "MARIADB_ROOT_PASSWORD=stage2-local", "-e", "MARIADB_ROOT_HOST=%", "-e", "MARIADB_DATABASE=stage2", "mariadb:11.8.9")
	body, err := db.CombinedOutput()
	if err != nil {
		t.Fatalf("启动隔离 MariaDB：%v %s", err, body)
	}
	id := strings.TrimSpace(string(body))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
	body, err = exec.CommandContext(ctx, "docker", "port", id, "3306/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("读取测试库端口：%v %s", err, body)
	}
	dsn := "root:stage2-local@tcp(" + strings.TrimSpace(string(body)) + ")/stage2?parseTime=true&timeout=1s"
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for range 120 {
		if err = conn.PingContext(ctx); err == nil {
			return dsn
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("测试库未就绪：%v", err)
	return ""
}
