package cluster

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jkfujr/opsd/internal/protocol"
)

type capacityExecutor struct {
	lostExecutor
	maxConnections int64
	proxy          protocol.ProxyRoutingObservation
}

func (e *capacityExecutor) Call(ctx context.Context, p protocol.Payload) (protocol.Payload, error) {
	switch request := p.(type) {
	case *protocol.DatabaseRead:
		if request.UseMetrics || request.Scope != "health" || request.ClusterID != "galera" {
			return nil, fmt.Errorf("容量读取未使用实时 Galera 健康入口")
		}
		return &protocol.DatabaseReadResult{State: protocol.DatabaseState{ClusterID: request.ClusterID, MemberAddress: "10.0.0.1:4567", MaxConnections: e.maxConnections}}, nil
	case *protocol.ProxyRoutingRead:
		return &protocol.ProxyRoutingReadResult{Routing: e.proxy}, nil
	default:
		return e.lostExecutor.Call(ctx, p)
	}
}

func TestQueuedProxyRoutingRechecksConnectionCapacityBeforeDispatch(t *testing.T) {
	n, _ := openTestNode(t)
	ctx := t.Context()
	var c ManagedDatabaseCluster
	c.Name, c.Coordinator, c.ClusterID = "集群", n.ID, "galera"
	c.CoordinatorEpoch = 1
	register := func(id, kind, address string) DatabaseRef {
		t.Helper()
		password := "test-password"
		instance, err := n.saveDatabaseInstance(ctx, DatabaseInstanceInput{DatabaseInstance: DatabaseInstance{ID: id, Name: id, Kind: kind, Address: address, Username: "admin"}, Password: &password})
		if err != nil {
			t.Fatal(err)
		}
		return DatabaseRef{NodeID: n.ID, InstanceID: instance.ID, InstanceRevision: instance.Revision, Name: instance.Name, Address: instance.Address}
	}
	c.Members = []DatabaseRef{register("C052", "galera", "127.0.0.1:3306")}
	c.Members[0].Address = "10.0.0.1:3306"
	for i := range 5 {
		c.Proxies = append(c.Proxies, register(fmt.Sprintf("代理%d", i), "proxysql", fmt.Sprintf("127.0.0.1:%d", 6032+i)))
	}
	policy, observation, _ := rankingInput(n.Now(), 100)
	policy.Backends[0].NodeID, policy.Backends[0].InstanceID = n.ID, c.Members[0].InstanceID
	observation.Hostgroups = policy.Hostgroups
	observation.Fingerprint, observation.UnmanagedFingerprint = strings.Repeat("a", 64), strings.Repeat("b", 64)
	observation.Servers = []protocol.ProxyRouteServer{{ProxyEndpoint: policy.Backends[0].ProxyEndpoint, Hostgroup: 10, State: "ONLINE", Weight: 1000, MaxConnections: 20}}
	observation.RuntimeServers = []protocol.ProxyRouteServer{{ProxyEndpoint: policy.Backends[0].ProxyEndpoint, Hostgroup: 20, State: "ONLINE", Weight: 1000, MaxConnections: 20}}
	executor := &capacityExecutor{maxConnections: 512, proxy: observation}
	n.Executor = executor
	c.ProxyRouting = &policy
	c, err := n.saveDatabaseCluster(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	input := ProxyRoutingPreviewInput{ExpectedRevision: c.Revision, Enabled: true, Automatic: true}
	previous, err := n.PreviewProxyRouting(ctx, c, input)
	if err != nil || previous.Capacity == nil || !previous.Capacity.Allowed || *previous.Capacity.Backends[0].Current != 122 {
		t.Fatal("旧上限预览不符合场景", previous.Capacity, err)
	}
	op, err := n.ApplyProxyRouting(ctx, c, previous, "system:capacity-test", "old-preview", "")
	if err != nil || op.State != protocol.Accepted {
		t.Fatal("旧预览未进入待执行队列", op, err)
	}
	executor.maxConnections = 100
	current, err := n.PreviewProxyRouting(ctx, c, input)
	if err != nil || current.Capacity == nil || current.Capacity.Allowed {
		t.Fatal("新预览未报告实时超限", current.Capacity, err)
	}
	row := current.Capacity.Backends[0]
	if *row.Current != 122 || *row.Planned != 122 || *row.MaxConnections != 100 || *row.Excess != 22 {
		t.Fatal("超限数字错误", current.Capacity.Error)
	}
	for i := range 3 {
		input.PoolLimits = append(input.PoolLimits, ProxyPoolLimit{NodeID: c.Proxies[i].NodeID, InstanceID: c.Proxies[i].InstanceID, MaxConnections: 2})
	}
	for count, want := range []int64{104, 86, 68} {
		plan, err := n.PreviewProxyRouting(ctx, c, ProxyRoutingPreviewInput{ExpectedRevision: c.Revision, Enabled: true, Automatic: true, PoolLimits: input.PoolLimits[:count+1]})
		if err != nil || plan.Capacity == nil || !plan.Capacity.Allowed || *plan.Capacity.Backends[0].Planned != want || len(plan.Targets) != count+1 {
			t.Fatal("逐台降额预算不符", count+1, plan.Capacity, err)
		}
	}
	n.advance()
	saved, err := n.operation(ctx, op.ID)
	if err != nil || saved.State != protocol.AttentionRequired || saved.Error == nil || saved.Error.Code != "conflict" {
		t.Fatal("应用未在写入前停止", saved, err)
	}
	for _, value := range []string{"C052", "122", "100", "22"} {
		if !strings.Contains(saved.Error.Message, value) {
			t.Fatal("操作结果缺少后端或容量数字", saved.Error)
		}
	}
	var writes int
	if err := n.DB.QueryRow("SELECT count(*) FROM queue WHERE kind='database_step'").Scan(&writes); err != nil || writes != 0 {
		t.Fatal("超限时已提交代理步骤", writes, err)
	}
}

func TestConnectionCapacityReportsUnreadableMember(t *testing.T) {
	c := ManagedDatabaseCluster{Members: []DatabaseRef{
		{NodeID: "a", InstanceID: "db", Name: "C001", Address: "10.0.0.1"},
		{NodeID: "b", InstanceID: "db", Name: "C052", Address: "10.0.0.2"},
	}}
	members := []capacityRead[protocol.DatabaseState]{
		{value: protocol.DatabaseState{MemberAddress: "10.0.0.1", MaxConnections: 100}},
		{err: context.DeadlineExceeded, elapsed: capacityReadTimeout},
	}
	result, err := connectionCapacity(c, nil, members, nil, nil, 0, false)
	if err == nil || result.Allowed || *result.Backends[0].MaxConnections != 100 || result.Backends[1].MaxConnections != nil || !strings.Contains(result.Error, "C052") || !strings.Contains(result.Error, "读取超时") {
		t.Fatal(result, err)
	}
}
