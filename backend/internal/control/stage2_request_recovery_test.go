package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jkfujr/opsd/internal/apiauth"
	"github.com/jkfujr/opsd/internal/cluster"
	"github.com/jkfujr/opsd/internal/httpapi"
	"github.com/jkfujr/opsd/internal/protocol"
)

func TestStage2TargetQueueRecovery(t *testing.T) {
	target := openAPINode(t, "旧版目标", "本机", 1, 1)
	entry := openAPINode(t, "原入口", "本机", 1, 1)
	backup := openAPINode(t, "备用入口", "本机", 1, 1)
	joinAPINodes(t, target, entry, backup)
	target.node.ObservePublic = func(context.Context, protocol.AddressFamily) []protocol.AddressObservation { return nil }
	target.node.Start()
	token, bearer, err := tokenStore(target).Create(t.Context(), apiauth.Input{
		Name: "原键回读", Enabled: true, Grants: []apiauth.Grant{{Module: "nodes", Level: "manage", Scope: "nodes", Resources: []string{target.node.ID}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v2/nodes/" + target.node.ID
	captured := make(chan *httptest.ResponseRecorder, 1)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result := httptest.NewRecorder()
		entry.web.Config.Handler.ServeHTTP(result, r)
		captured <- result
		panic(http.ErrAbortHandler)
	}))
	defer web.Close()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	etagRequest, _ := http.NewRequestWithContext(t.Context(), "GET", entry.web.URL+path, nil)
	etagRequest.Header.Set("Authorization", "Bearer "+bearer)
	etagResponse, err := client.Do(etagRequest)
	if err != nil {
		t.Fatal(err)
	}
	etagResponse.Body.Close()
	if etagResponse.StatusCode != 200 {
		t.Fatalf("节点版本读取：%d", etagResponse.StatusCode)
	}
	const key = "stage2-dropped-202"
	request, _ := http.NewRequestWithContext(t.Context(), "PATCH", web.URL+path, strings.NewReader(`{"name":"单次应用"}`))
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("Idempotency-Key", key)
	request.Header.Set("If-Match", etagResponse.Header.Get("ETag"))
	request.Header.Set("Content-Type", "application/merge-patch+json")
	response, err := client.Do(request)
	if response != nil {
		response.Body.Close()
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("请求应在响应返回前断开：%v", err)
	}
	reply := <-captured
	var original cluster.Operation
	if reply.Code != 202 || json.Unmarshal(reply.Body.Bytes(), &original) != nil {
		t.Fatalf("原入口没有受理：%d %s", reply.Code, reply.Body)
	}
	expected := sha256.Sum256([]byte(entry.node.ID + "\x00" + token.Actor() + "\x00" + key))
	if original.ID != target.node.ID+"_"+hex.EncodeToString(expected[:]) {
		t.Fatalf("目标队列 ID 与 dev.3 契约不符：%s", original.ID)
	}
	entry.web.Close()
	entry.peer.Close()
	if err = entry.node.Close(); err != nil {
		t.Fatal(err)
	}
	recovery, err := backup.node.NewRequestRecovery(make([]byte, 32), []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	claim := cluster.RequestClaim{Actor: token.Actor(), Origin: entry.node.ID, Key: key, Kind: "renameNode", Target: target.node.ID, CreatedAt: time.Now().Add(-25 * time.Hour)}
	receipt, err := recovery.Receipt(t.Context(), claim)
	if err != nil || receipt.OperationID != original.ID {
		t.Fatalf("备用入口以原归属恢复目标回执：%v %+v", err, receipt)
	}
	wrong := claim
	wrong.Actor = "account:" + backup.node.ID + ":1"
	if value, err := recovery.Receipt(t.Context(), wrong); err == nil || value.OperationID != "" {
		t.Fatalf("其他本地管理员不可恢复原 ID：%v %+v", err, value)
	}
	var known httpapi.Operation
	if status := apiCall(t, client, backup.web.URL, "GET", "/api/v2/operations/"+original.ID, bearer, "", "", nil, &known); status != 200 || known.Id != original.ID {
		t.Fatalf("按完整 ID 回读：HTTP %d %+v", status, known)
	}
	if operation := waitAPIOperation(t, target.node, original.ID); operation.State != protocol.Succeeded {
		t.Fatalf("目标操作未成功：%s", operation.State)
	}
	var count int
	if err = target.node.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM queue WHERE request_key=?", key).Scan(&count); err != nil || count != 1 {
		t.Fatalf("目标队列应仅有一条：%d %v", count, err)
	}
	t.Log("原入口丢弃 202 后停止，备用按原归属读到相同 ID，目标仅一条记录")
}
