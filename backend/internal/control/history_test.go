package control

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/jkfujr/opsd/internal/httpapi"
	"github.com/jkfujr/opsd/internal/protocol"
)

func TestOverviewAvailabilityTracksNodeConnection(t *testing.T) {
	a, b := openAPINode(t, "节点 A", "本地", 1, 20), openAPINode(t, "节点 B", "本地", 1, 20)
	b.executor.historyAt = time.Now().UTC().Truncate(5 * time.Minute).Add(-15 * time.Minute)
	sample, err := b.executor.Call(t.Context(), &protocol.MonitoringRead{Stream: "history"})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(sample.(*protocol.MonitoringResult).Metrics)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.node.DB.Exec("INSERT INTO monitoring_samples(collected_at,body) VALUES(?,?)", b.executor.historyAt.Unix(), string(body)); err != nil {
		t.Fatal(err)
	}
	joinAPINodes(t, a, b)
	client, _ := apiAdmin(t, a)
	read := func() httpapi.Overview {
		t.Helper()
		var overview httpapi.Overview
		if status := apiCall(t, client, a.web.URL, http.MethodGet, "/api/v2/overview", "", "", "", nil, &overview); status != 200 {
			t.Fatal("概览读取失败", status)
		}
		return overview
	}
	cold := read()
	if len(cold.Nodes) != 2 || cold.Unavailable == nil || len(*cold.Unavailable) != 0 {
		t.Fatal("首次读取把在线节点标为不可用", cold)
	}
	for _, item := range cold.Nodes {
		if !item.Node.Connected || item.Reading.Read.State != "queued" {
			t.Fatal("首次读取未同时保留连接和排队状态", item)
		}
	}

	b.node.Start()
	staleDeadline := time.Now().Add(6 * time.Second)
	for {
		overview := read()
		if overview.StaleSamples != nil && len(*overview.StaleSamples) == 1 {
			if (*overview.StaleSamples)[0] != b.node.ID || (overview.Unavailable != nil && len(*overview.Unavailable) != 0) {
				t.Fatal("历史样本过期与离线状态混淆", overview)
			}
			break
		}
		if time.Now().After(staleDeadline) {
			t.Fatal("概览未报告在线节点的历史样本过期", overview)
		}
		time.Sleep(30 * time.Millisecond)
	}

	_ = b.node.Close()
	b.peer.Close()
	deadline := time.Now().Add(18 * time.Second)
	for a.node.Connected(b.node.ID) {
		if time.Now().After(deadline) {
			t.Fatal("节点连接状态未转为离线")
		}
		time.Sleep(30 * time.Millisecond)
	}
	offline := read()
	if offline.Unavailable == nil || len(*offline.Unavailable) != 1 || (*offline.Unavailable)[0] != b.node.ID ||
		offline.StaleSamples == nil || len(*offline.StaleSamples) != 0 {
		t.Fatal("概览离线列表错误", offline)
	}
}

func TestHistoryHTTPWindowAndOffline(t *testing.T) {
	a, b, c := openAPINode(t, "节点 A", "本地", 1, 20), openAPINode(t, "节点 B", "本地", 1, 20), openAPINode(t, "节点 C", "本地", 1, 20)
	joinAPINodes(t, a, b, c)
	client, _ := apiAdmin(t, a)
	from := time.Now().UTC().Truncate(5 * time.Minute).Add(-20 * time.Minute)
	to := from.Add(10 * time.Minute)
	for _, at := range []time.Time{from, to} {
		data, _ := json.Marshal(protocol.Metrics{CollectedAt: at, CPUCores: 2, Errors: []string{}})
		if _, err := a.node.DB.Exec("INSERT INTO monitoring_samples(collected_at,body) VALUES(?,?)", at.Unix(), string(data)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string, out any) int {
		return apiCall(t, client, a.web.URL, http.MethodGet, "/api/v2"+path, "", "", "", nil, out)
	}
	var original httpapi.MonitoringHistory
	if status := read("/monitoring/history?group_by=node", &original); status != 200 || original.From == nil || original.To == nil || original.To.Sub(*original.From) != 24*time.Hour || original.Nodes == nil {
		t.Fatal("旧调用方式或默认 24 小时失效", status)
	}
	a.node.Start()
	deadline := time.Now().Add(4 * time.Second)
	for {
		var local httpapi.MonitoringLocal
		if status := read("/nodes/"+a.node.ID+"/monitoring/local", &local); status != 200 {
			t.Fatal("本机历史状态读取失败", status)
		}
		if local.State == "ready" {
			if local.DbBytes == 0 || local.MaxDbBytes != 32<<20 || local.WalBudgetBytes != 4<<20 {
				t.Fatal(local)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("未切换到本机库", local)
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = c.node.Close()
	c.peer.Close()
	var window httpapi.MonitoringHistory
	query := "/monitoring/history?from=" + url.QueryEscape(from.Format(time.RFC3339)) + "&to=" + url.QueryEscape(to.Format(time.RFC3339)) + "&group_by=node"
	status := read(query, &window)
	if status != 200 || window.From == nil || !window.From.Equal(from) || window.To == nil || !window.To.Equal(to) || window.Nodes == nil || len(*window.Nodes) != 2 || window.NodeStatus == nil || len(*window.NodeStatus) != 3 || window.Unavailable == nil || len(*window.Unavailable) != 1 || (*window.Unavailable)[0] != c.node.ID {
		t.Fatal("部分失败结果或节点状态不符", status, window)
	}
	if len(window.Items) != 2 || window.Items[0].SampleCount == nil || *window.Items[0].SampleCount != 1 || window.Items[1].SampleCount == nil || *window.Items[1].SampleCount != 0 {
		t.Fatal("左闭右开或缺口桶错误", window.Items)
	}
	_ = b.node.Close()
	b.peer.Close()
	if status := read(query+"&node_ids="+b.node.ID+","+c.node.ID, nil); status != 503 {
		t.Fatal("全部目标故障未返回 503", status)
	}
	if status := read(query+"&node_id="+a.node.ID+"&node_ids="+b.node.ID, nil); status != 400 {
		t.Fatal("组合筛选未返回 400", status)
	}
}
