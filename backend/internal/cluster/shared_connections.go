package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jkfujr/opsd/internal/protocol"
	"github.com/jkfujr/opsd/internal/sharedsql"
)

func saveSharedCapacity(ctx context.Context, store *sharedsql.Store, node, kind, id string, value any) error {
	body, _ := json.Marshal(value)
	old, err := store.Object(ctx, kind, id)
	if err == nil && string(old.Body) == string(body) {
		return nil
	}
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	return store.Transact(ctx, node, false, func(tx *sharedsql.Tx) error {
		old, err := tx.Object(ctx, kind, id)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		return tx.Put(ctx, sharedsql.Object{Kind: kind, ID: id, Revision: old.Revision + 1, Body: body}, old.Revision)
	})
}

func (n *Node) publishSharedCapacity(ctx context.Context, store *sharedsql.Store, state *SharedLocal) error {
	id := n.ID + "/" + state.ProxyID
	if err := n.checkSharedCapacityPresence(ctx, store, "proxy_capacity", id); err == sql.ErrNoRows {
		observed, e := n.readProxyRouting(ctx, state.ProxyID, nil)
		if e != nil {
			return e
		}
		if e = saveSharedCapacity(ctx, store, n.ID, "proxy_capacity", id, sharedProxyConnections(observed)); e != nil {
			return e
		}
	} else if err != nil {
		return err
	}
	for _, ref := range state.Cluster.Members {
		if ref.NodeID != n.ID {
			continue
		}
		id := ref.NodeID + "/" + ref.InstanceID
		if err := n.checkSharedCapacityPresence(ctx, store, "database_capacity", id); err == nil {
			continue
		} else if err != sql.ErrNoRows {
			return err
		}
		var observed protocol.DatabaseReadResult
		if err := n.Call(ctx, n.ID, "database.read", DatabaseRPC{InstanceID: ref.InstanceID, ExpectedClusterID: state.Binding.GaleraID, Scope: "health"}, &observed); err != nil {
			return err
		}
		if err := saveSharedCapacity(ctx, store, n.ID, "database_capacity", id, observed.State.MaxConnections); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) checkSharedCapacityPresence(ctx context.Context, store *sharedsql.Store, kind, id string) error {
	cache := &n.sharedMaintenance
	now := n.Now()
	if !now.Before(cache.capacitiesUntil) {
		cache.capacities = make(map[string]bool)
		cache.capacitiesUntil = now.Add(sharedMaintenanceTTL)
	}
	key := kind + "/" + id
	if cache.capacities[key] {
		return nil
	}
	_, err := store.Object(ctx, kind, id)
	if err == nil {
		cache.capacities[key] = true
	}
	return err
}

func sharedProxyConnections(observation protocol.ProxyRoutingObservation) map[string]int {
	limits := map[string]int{}
	for _, server := range observation.Servers {
		limits[server.Key()] = max(limits[server.Key()], server.MaxConnections)
	}
	for key := range limits {
		limits[key] += sharedsql.MonitorConnections
	}
	return limits
}

const capacityReadTimeout = 3 * time.Second

type ProxyBackendCapacity struct {
	protocol.ProxyEndpoint
	NodeID         string `json:"node_id"`
	InstanceID     string `json:"instance_id"`
	Name           string `json:"name"`
	Current        *int64 `json:"current,omitempty"`
	Planned        *int64 `json:"planned,omitempty"`
	MaxConnections *int64 `json:"max_connections,omitempty"`
	Excess         *int64 `json:"excess,omitempty"`
	ElapsedMS      int64  `json:"elapsed_ms"`
	Error          string `json:"error,omitempty"`
}

type ProxyRoutingCapacity struct {
	Allowed  bool                   `json:"allowed"`
	Backends []ProxyBackendCapacity `json:"backends"`
	Error    string                 `json:"error,omitempty"`
}

type capacityRead[T any] struct {
	value   T
	elapsed time.Duration
	err     error
}

func readCapacityTargets[T any](ctx context.Context, refs []DatabaseRef, read func(context.Context, DatabaseRef) (T, error)) []capacityRead[T] {
	ctx, cancel := context.WithTimeout(ctx, capacityReadTimeout)
	defer cancel()
	out := make([]capacityRead[T], len(refs))
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Go(func() {
			start := time.Now()
			out[i].value, out[i].err = read(ctx, ref)
			out[i].elapsed = time.Since(start)
		})
	}
	wg.Wait()
	return out
}

func (n *Node) readCapacityMembers(ctx context.Context, c ManagedDatabaseCluster) []capacityRead[protocol.DatabaseState] {
	return readCapacityTargets(ctx, c.Members, func(ctx context.Context, ref DatabaseRef) (protocol.DatabaseState, error) {
		var result protocol.DatabaseReadResult
		err := n.Call(ctx, ref.NodeID, "database.read", DatabaseRPC{InstanceID: ref.InstanceID, ExpectedClusterID: c.ClusterID, Scope: "health"}, &result)
		if err == nil && (result.State.ClusterID != c.ClusterID || result.State.MaxConnections <= 0) {
			err = fault("dependency_unavailable", "Galera 集群身份或整机连接上限读回无效")
		}
		return result.State, err
	})
}

func (n *Node) readCapacityProxies(ctx context.Context, c ManagedDatabaseCluster, groups *protocol.ProxyHostgroups) []capacityRead[protocol.ProxyRoutingObservation] {
	return readCapacityTargets(ctx, c.Proxies, func(ctx context.Context, ref DatabaseRef) (protocol.ProxyRoutingObservation, error) {
		var result protocol.ProxyRoutingObservation
		err := n.Call(ctx, ref.NodeID, "database.proxy_routing.read", DatabaseRPC{InstanceID: ref.InstanceID, Hostgroups: groups}, &result)
		if err == nil && result.Fingerprint == "" {
			err = fault("dependency_unavailable", "代理配置指纹读回无效")
		}
		return result, err
	})
}

func capacityEndpointKey(endpoint protocol.ProxyEndpoint) string {
	host := strings.TrimSuffix(strings.ToLower(endpoint.Host), ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	}
	return (protocol.ProxyEndpoint{Host: host, Port: endpoint.Port}).Key()
}

func capacityReadError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "读取超时"
	}
	return wireError(err).Message
}

func proxyCapacityLimits(obs protocol.ProxyRoutingObservation, action *protocol.ProxyRouteAction) map[string]int {
	limits := map[string]int{}
	changed := map[protocol.ProxyEndpoint]bool{}
	if action != nil {
		for _, endpoint := range action.Remove {
			changed[endpoint] = true
		}
		for _, server := range action.Servers {
			changed[server.ProxyEndpoint] = true
			limits[capacityEndpointKey(server.ProxyEndpoint)] = server.MaxConnections
		}
	}
	for _, servers := range [][]protocol.ProxyRouteServer{obs.Servers, obs.RuntimeServers} {
		for _, server := range servers {
			if action != nil && action.Hostgroups.Contains(server.Hostgroup) && changed[server.ProxyEndpoint] {
				continue
			}
			key := capacityEndpointKey(server.ProxyEndpoint)
			limits[key] = max(limits[key], server.MaxConnections)
		}
	}
	for key := range limits {
		limits[key] += sharedsql.MonitorConnections
	}
	return limits
}

func connectionCapacity(c ManagedDatabaseCluster, policy *protocol.ProxyRoutingPolicy, members []capacityRead[protocol.DatabaseState], proxies []capacityRead[protocol.ProxyRoutingObservation], targets []ProxyRoutePreview, newPoolBudget int, allowPartial bool) (ProxyRoutingCapacity, error) {
	out := ProxyRoutingCapacity{Allowed: true, Backends: make([]ProxyBackendCapacity, len(c.Members))}
	aliases := map[string]int{}
	var unknown, conflicts []string
	for i, ref := range c.Members {
		result := members[i]
		row := &out.Backends[i]
		row.NodeID, row.InstanceID, row.Name = ref.NodeID, ref.InstanceID, ref.Name
		row.ElapsedMS = result.elapsed.Milliseconds()
		endpoint, _ := sharedBackendEndpoint(c, ref)
		proposed := c
		proposed.ProxyRouting = policy
		plannedEndpoint, _ := sharedBackendEndpoint(proposed, ref)
		registered, _ := proxyEndpoint(ref.Address)
		actual, actualErr := proxyEndpoint(result.value.MemberAddress)
		row.ProxyEndpoint = plannedEndpoint
		if row.Host == "" || localCapacityAddress(row.ProxyEndpoint) {
			row.ProxyEndpoint = actual
			row.Port = 3306
		}
		var addresses []protocol.ProxyEndpoint
		if result.err != nil {
			row.Error = capacityReadError(result.err)
		} else if actualErr != nil {
			row.Error = "未读到有效的 Galera 成员地址"
		} else if (policy != nil || c.ProxyRouting != nil) && !slices.ContainsFunc([]protocol.ProxyEndpoint{endpoint, plannedEndpoint, registered}, func(known protocol.ProxyEndpoint) bool {
			return capacityEndpointKey(protocol.ProxyEndpoint{Host: known.Host, Port: 3306}) == capacityEndpointKey(protocol.ProxyEndpoint{Host: actual.Host, Port: 3306})
		}) {
			row.Error = "实读 Galera 成员地址与登记地址和代理地址均不匹配"
		} else {
			row.MaxConnections = &result.value.MaxConnections
			// wsrep_node_address 可能使用复制端口，代理地址使用 SQL 端口。
			addresses = append(addresses, protocol.ProxyEndpoint{Host: actual.Host, Port: 3306})
			actual.Port = row.Port
			addresses = append(addresses, actual)
		}
		for _, endpoint := range append(addresses, endpoint, plannedEndpoint, registered) {
			if endpoint.Host == "" || endpoint.Port == 0 || localCapacityAddress(endpoint) {
				continue
			}
			key := capacityEndpointKey(endpoint)
			if other, exists := aliases[key]; exists && other != i {
				row.Error = "数据库成员地址重复，无法确定连接归属"
				row.MaxConnections = nil
				out.Backends[other].Error = row.Error
				out.Backends[other].MaxConnections = nil
				continue
			}
			aliases[key] = i
		}
	}
	for _, row := range out.Backends {
		if row.Error != "" {
			unknown = append(unknown, fmt.Sprintf("数据库 %s（%s）读取 %d 毫秒，%s", row.Name, row.ProxyEndpoint.Key(), row.ElapsedMS, row.Error))
		}
	}
	proxiesKnown := true
	for i, proxy := range proxies {
		if proxy.err != nil {
			proxiesKnown = false
			unknown = append(unknown, fmt.Sprintf("代理 %s 读取 %d 毫秒，%s", c.Proxies[i].Name, proxy.elapsed.Milliseconds(), capacityReadError(proxy.err)))
		}
	}

	current := make([]int64, len(c.Members))
	for i := range current {
		current[i] = 2
	}
	add := func(demand []int64, limits map[string]int, direction int64) {
		for endpoint, limit := range limits {
			if i, ok := aliases[endpoint]; ok {
				demand[i] += int64(limit) * direction
			}
		}
	}
	for _, proxy := range proxies {
		add(current, proxyCapacityLimits(proxy.value, nil), 1)
	}
	planned := slices.Clone(current)
	check := func(before, after []int64, allowDecrease bool) {
		if !proxiesKnown {
			return
		}
		for i, row := range out.Backends {
			if row.MaxConnections == nil || row.Error != "" {
				continue
			}
			limit := *row.MaxConnections
			if after[i] > limit && (!allowDecrease || after[i] >= before[i]) {
				conflicts = append(conflicts, fmt.Sprintf("数据库 %s（%s）当前需求 %d，目标需求 %d，实读上限 %d，超额 %d", row.Name, row.ProxyEndpoint.Key(), before[i], after[i], limit, after[i]-limit))
			}
		}
	}
	for _, target := range targets {
		index := slices.IndexFunc(c.Proxies, func(ref DatabaseRef) bool { return ref.NodeID == target.NodeID && ref.InstanceID == target.InstanceID })
		if index < 0 || proxies[index].err != nil {
			continue
		}
		observation := proxies[index].value
		if observation.PendingChanges || observation.ClusterSync || observation.SplitRouting ||
			observation.Fingerprint != target.Action.ExpectedFingerprint || observation.UnmanagedFingerprint != target.Action.UnmanagedFingerprint {
			conflicts = append(conflicts, fmt.Sprintf("代理 %s 的配置与预览不一致，请重新预览", c.Proxies[index].Name))
		}
		before := slices.Clone(planned)
		add(planned, proxyCapacityLimits(observation, nil), -1)
		add(planned, proxyCapacityLimits(observation, &target.Action), 1)
		check(before, planned, true)
	}
	for i := range planned {
		planned[i] += int64(newPoolBudget)
	}
	if !allowPartial && len(conflicts) == 0 {
		check(current, planned, false)
	}

	if proxiesKnown {
		for i, row := range out.Backends {
			row.Current, row.Planned = &current[i], &planned[i]
			if row.MaxConnections != nil {
				excess := max(0, planned[i]-*row.MaxConnections)
				row.Excess = &excess
			}
			out.Backends[i] = row
		}
	}
	code := "conflict"
	if len(unknown) > 0 {
		code = "dependency_unavailable"
	}
	if problems := append(unknown, conflicts...); len(problems) > 0 {
		out.Allowed, out.Error = false, strings.Join(problems, "；")
		return out, fault(code, out.Error)
	}
	return out, nil
}

func localCapacityAddress(endpoint protocol.ProxyEndpoint) bool {
	ip, err := netip.ParseAddr(endpoint.Host)
	return strings.EqualFold(endpoint.Host, "localhost") || err == nil && (ip.Unmap().IsLoopback() || ip.IsUnspecified())
}

func (n *Node) sharedConnectionLimits(ctx context.Context) (map[string]int, error) {
	directory, err := n.Directory(ctx)
	if err != nil {
		return nil, err
	}
	limits := make(map[string]int, len(directory.Members))
	for _, member := range directory.Members {
		if !n.Active(ctx, member.ID) {
			continue
		}
		status := SharedStatus{SQLMaxOpen: n.sharedSQLMaxOpen}
		if member.ID != n.ID {
			if err := n.Call(ctx, member.ID, "shared.status", nil, &status); err != nil {
				return nil, err
			}
		}
		if status.SQLMaxOpen < 0 || status.SQLMaxOpen > protocol.MaxSharedSQLConnections {
			return nil, fault("conflict", member.Name+" 的共享 SQL 池连接上限无效")
		}
		limits[member.ID] = status.SQLMaxOpen
	}
	return limits, nil
}

func (n *Node) checkSharedConnections(ctx context.Context, c ManagedDatabaseCluster, limits map[string]int) error {
	newPoolBudget := 0
	for node, limit := range limits {
		if !slices.ContainsFunc(c.Proxies, func(ref DatabaseRef) bool { return ref.NodeID == node }) {
			newPoolBudget += protocol.SharedSQLConnectionLimit(limit) + sharedsql.MonitorConnections
		}
	}
	members, proxies := n.readConnectionCapacity(ctx, c, nil)
	_, err := connectionCapacity(c, c.ProxyRouting, members, proxies, nil, newPoolBudget, false)
	return err
}

func (n *Node) readConnectionCapacity(ctx context.Context, c ManagedDatabaseCluster, groups *protocol.ProxyHostgroups) ([]capacityRead[protocol.DatabaseState], []capacityRead[protocol.ProxyRoutingObservation]) {
	var members []capacityRead[protocol.DatabaseState]
	var wg sync.WaitGroup
	wg.Go(func() { members = n.readCapacityMembers(ctx, c) })
	proxies := n.readCapacityProxies(ctx, c, groups)
	wg.Wait()
	return members, proxies
}
