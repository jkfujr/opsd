package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jkfujr/opsd/internal/account"
	"github.com/jkfujr/opsd/internal/apiauth"
	"github.com/jkfujr/opsd/internal/firewall"
	"github.com/jkfujr/opsd/internal/operations"
	"github.com/jkfujr/opsd/internal/protocol"
	"github.com/jkfujr/opsd/internal/requeststate"
)

func (n *Node) dispatch(ctx context.Context, origin, method string, body json.RawMessage) (any, error) {
	if !n.Active(ctx, origin) {
		return nil, fault("forbidden", "节点未加入或已撤销")
	}
	// 目标侧按**已认证来源节点**授权：成员身份只说明"是谁"，
	// 不说明"能做什么"。本节点自身的本地调用不受此限。
	if !n.authorize(origin, method) {
		n.logDenied(origin, method, "来源节点无权执行此操作")
		return nil, fault("forbidden", "来源节点无权执行此操作")
	}
	access, _ := Access(method)
	if access.InnerAction && !n.authorizeSubmit(ctx, origin, body) {
		n.logDenied(origin, method, "来源节点无权提交此操作")
		return nil, fault("forbidden", "来源节点无权提交此操作")
	}
	if n.sharedEnabled() && origin != n.ID {
		m, err := n.Member(ctx, origin)
		if err != nil {
			return nil, err
		}
		if m.ManagementVersion < protocol.SharedManagementVersion && method != "ping" && method != "directory" {
			return nil, fault("unsupported", "节点版本不支持共享管理")
		}
	}
	if access.Advance {
		result, err := n.dispatchAdvance(ctx, origin, method, body)
		if err == errAdvanceDenied || err == errAdvanceRequest {
			n.logDenied(origin, method, err.Error())
		}
		return result, err
	}
	if strings.HasPrefix(method, "shared.") {
		return n.sharedDispatch(ctx, origin, method, body)
	}
	if strings.HasPrefix(method, "storage.pool.") {
		return n.poolDispatch(ctx, origin, method, body)
	}
	switch method {
	case "storage.save", "storage.save_connection", "storage.get", "storage.check", "storage.probe":
		return n.storageDispatch(ctx, origin, method, body)
	}
	if strings.HasPrefix(method, "archive.") {
		return n.archiveDispatch(ctx, origin, method, body)
	}
	if strings.HasPrefix(method, "api_token.") {
		return n.tokenDispatch(ctx, origin, method, body)
	}
	if validateManagedDatabaseKind(method) {
		return n.databaseDispatch(ctx, origin, method, body)
	}
	if method == "tasks.list" || method == "task.get" || method == "task.run" || method == "task.runs" || method == "task.runs.page" || method == "execution.logs" {
		return n.taskDispatch(ctx, origin, method, body)
	}
	if method == "compose.list" {
		return n.composeProjects(ctx)
	}
	if method == "compose.registration" {
		var selection ComposeSelection
		if err := json.Unmarshal(body, &selection); err != nil {
			return nil, err
		}
		ref, err := n.registeredCompose(ctx, selection.ID)
		if err == sql.ErrNoRows {
			return nil, fault("not_found", "Compose 尚未登记")
		}
		if err == nil && ref.EngineID != selection.EngineID {
			return nil, fault("not_found", "Compose 登记不属于此 Engine")
		}
		return ref, err
	}
	switch method {
	case "api.capabilities":
		var request struct {
			SourceCapabilities bool `json:"source_capabilities"`
		}
		if len(body) > 0 && json.Unmarshal(body, &request) != nil {
			return nil, fault("invalid_request", "能力查询无效")
		}
		var grants *[]string
		if request.SourceCapabilities {
			names := CapabilityNames()
			allowed := make([]string, 0, len(names))
			for _, name := range names {
				if origin == n.ID || n.Capabilities.Has(origin, Capability(name)) {
					allowed = append(allowed, name)
				}
			}
			grants = &allowed
		}
		return struct {
			historyCapability
			AuthorizationVersion int       `json:"authorization_version"`
			ProxyRoutingVersion  int       `json:"proxy_routing_version"`
			SourceCapabilities   *[]string `json:"source_capabilities,omitempty"`
		}{n.localHistoryCapability(), APIAuthorizationVersion, 1, grants}, nil
	case "api.request":
		var request requeststate.Write
		if e := json.Unmarshal(body, &request); e != nil {
			return nil, e
		}
		request.Origin = origin
		return n.requestReceipt(ctx, origin, request)
	case "containers.read", "container.inspect", "container.logs":
		return n.containerDispatch(ctx, method, body)
	case "public_addresses.read":
		return n.PublicAddresses(ctx, n.ID)
	case "public_addresses.refresh":
		var input struct {
			ExpectedRevision *uint64 `json:"expected_revision"`
		}
		if err := json.Unmarshal(body, &input); err != nil {
			return nil, err
		}
		if input.ExpectedRevision != nil {
			return n.RefreshPublic(ctx, *input.ExpectedRevision)
		}
		return n.RefreshPublic(ctx)
	case "public_addresses.patch":
		var p PublicAddressesPatch
		if e := json.Unmarshal(body, &p); e != nil {
			return nil, e
		}
		return n.PatchPublic(ctx, p)
	case "peer_trust.rules":
		return n.LocalTrustRules(ctx)
	case "firewall.config.read":
		return n.FirewallConfig(ctx)
	case "firewall.config.preview_adoption":
		return n.PreviewFirewallAdoption(ctx)
	case "firewall.config.write":
		var request FirewallWrite
		if e := json.Unmarshal(body, &request); e != nil {
			return nil, e
		}
		return n.writeFirewall(ctx, origin, request, false)
	case "ping":
		return n.Self(ctx)
	case "directory":
		var exchange DirectoryExchange
		if e := json.Unmarshal(body, &exchange); e != nil {
			return nil, e
		}
		if len(exchange.Summary) > 6001 {
			return nil, fault("invalid_request", "目录摘要过大")
		}
		if e := n.merge(ctx, exchange.Delta, false); e != nil {
			return nil, e
		}
		d, e := n.Directory(ctx)
		if e != nil {
			return nil, e
		}
		return DirectoryExchange{Summary: directorySummary(d), Delta: directoryDelta(d, exchange.Summary)}, nil
	case "config.read":
		config, err := n.Config(ctx)
		if err == nil {
			if issue := networkConfigurationError(config); issue != nil {
				config.NetworkError = wireError(issue)
			}
		}
		return config, err
	case "account.read":
		return n.Account(ctx)
	case "submit":
		var r Request
		if e := json.Unmarshal(body, &r); e != nil {
			return nil, e
		}
		return n.enqueue(ctx, origin, r)
	case "operation.list":
		var q ListQuery
		if e := json.Unmarshal(body, &q); e != nil {
			return nil, e
		}
		// 来源由成员通道给出，载荷不能影响它。
		q.Origin = origin
		return n.localOperations(ctx, q)
	case "firewall.read":
		var p protocol.FirewallRead
		if e := json.Unmarshal(body, &p); e != nil {
			return nil, e
		}
		return n.executeRead(ctx, &p)
	case "firewall.preview":
		var p protocol.FirewallPreview
		if e := json.Unmarshal(body, &p); e != nil {
			return nil, e
		}
		reply, e := n.executeRead(ctx, &p)
		if e != nil {
			return nil, e
		}
		result, ok := reply.(*protocol.FirewallPreviewResult)
		if !ok {
			return nil, fmt.Errorf("预览应答无效")
		}
		result.Plan.ID = NewOperationID(n.ID)
		b, _ := json.Marshal(result.Plan)
		_, e = n.DB.ExecContext(ctx, "INSERT INTO plans(id,body,created_at) VALUES(?,?,?)", result.Plan.ID, string(b), n.Now().Unix())
		return result.Plan, e
	case "firewall.plan":
		var id string
		if e := json.Unmarshal(body, &id); e != nil {
			return nil, e
		}
		var b string
		var p protocol.ChangePlan
		var operationID sql.NullString
		e := n.DB.QueryRowContext(ctx, "SELECT body,operation_id FROM plans WHERE id=?", id).Scan(&b, &operationID)
		if e == nil {
			e = json.Unmarshal([]byte(b), &p)
		}
		return Plan{ChangePlan: p, OperationID: operationID.String}, e
	case "metrics":
		v, e := n.metrics(ctx, "live")
		if e != nil {
			return nil, e
		}
		query := ListQuery{Pending: true, Limit: 100}
		if origin != n.ID && !n.Capabilities.Has(origin, CapabilityManageMonitoring) {
			query.Origin = origin
		}
		pending, e := n.localOperations(ctx, query)
		n.history.mu.Lock()
		stale := n.history.sampleStale
		n.history.mu.Unlock()
		return metricsRead{MonitoringResult: v, Pending: pending.Items, SampleStale: stale}, e
	case "history":
		var q HistoryQuery
		if e := json.Unmarshal(body, &q); e != nil {
			return nil, e
		}
		return n.localHistory(ctx, q)
	case "history.local":
		return n.localHistoryStatus(ctx)
	case "storage.credentials":
		return n.databaseCredentials(ctx, origin)
	case "storage.status":
		return n.StorageStatus(ctx)
	case "storage.root":
		return n.storageRoots(ctx)
	case "monitoring.storage":
		v, err := n.storageRoots(ctx)
		return archiveStorage(v, n.cluster), err
	default:
		return nil, fault("invalid_request", "未知节点操作")
	}
}
func (n *Node) executeRead(ctx context.Context, p protocol.Payload) (protocol.Payload, error) {
	if n.Executor == nil {
		return nil, fault("dependency_unavailable", "本机执行器不可用")
	}
	return n.Executor.Call(ctx, p)
}
func (n *Node) Submit(ctx context.Context, target string, r Request) (Operation, error) {
	if r.Kind == "database" && n.sharedEnabled() {
		if err := n.sharedWriteAllowed(ctx); err != nil {
			return Operation{}, sharedFault(err)
		}
		return n.createSharedWorkflow(ctx, r, n.ID)
	}
	var out Operation
	e := n.Call(ctx, target, "submit", r, &out)
	return out, e
}
func (n *Node) enqueue(ctx context.Context, origin string, r Request) (Operation, error) {
	if r.Kind == "database" && n.sharedEnabled() {
		return Operation{}, fault("unsupported", "请通过共享数据库受理流程")
	}
	// 回执最先查：同来源、同键、同参的重试必须原样返回原操作，
	// 不能因为原操作仍在途（409）或成员离线（503）而变成一次新失败。
	// 事务内仍会再查一次，这里的快路径只省掉多余的读库。
	// 只在有服务端摘要时走快路径：摘要能证明"同参"，没有摘要就无法排除
	// "同键换参数"，那是事务内（按动作类型）才能判断的事。
	if r.Key != "" && r.InputDigest != "" {
		actor := r.Actor
		prior, hit, e := n.priorOperation(ctx, origin, actor, r.Key, r.InputDigest)
		if e != nil {
			return Operation{}, e
		}
		if hit {
			return prior, nil
		}
	}
	if r.Kind == "storage_pool_create" {
		return n.enqueuePool(ctx, origin, r)
	}
	if r.Kind == "storage_pool_ec" {
		if err := n.checkPoolECSubmission(ctx, &r); err != nil {
			return Operation{}, err
		}
	}
	if r.Kind == "storage_root" {
		if e := n.checkStorageRoot(ctx, r); e != nil {
			if prior, hit, retry := n.retryOperation(ctx, origin, r); retry != nil {
				return Operation{}, retry
			} else if hit {
				return prior, nil
			}
			return Operation{}, e
		}
	}
	if r.Kind == "monitoring_config" {
		value, err := n.normalizeArchiveStorage(ctx, r.Payload, r.InputDigest != "")
		if err != nil {
			return Operation{}, err
		}
		r.Payload = value
	}
	observed, prior, e := n.prepareDatabaseTarget(ctx, origin, r)
	if e != nil {
		return Operation{}, e
	}
	if prior != nil {
		return *prior, nil
	}
	// 测试缝：读回结束、登记之前的位置。生产环境为 nil。
	if n.acceptPause != nil && observed != nil {
		n.acceptPause()
	}
	return n.enqueueTxObserved(ctx, origin, r, nil, observed)
}

// retryOperation 在返回冲突或依赖错误前再查一次回执。
//
// 条件与首查**完全相同**（有键且有服务端摘要）：没有摘要时无法排除
// "同键换参数"，只凭键返回原操作会把另一个请求当成重试。查询故障照实传出，
// 不能降级成 409。
func (n *Node) retryOperation(ctx context.Context, origin string, r Request) (Operation, bool, error) {
	if r.Key == "" || r.InputDigest == "" {
		return Operation{}, false, nil
	}
	return n.priorOperation(ctx, origin, r.Actor, r.Key, r.InputDigest)
}

// priorOperation 按已认证来源、操作者、请求键查已受理的操作。
//
// 摘要不一致说明同一个键被用于另一份参数，按冲突处理；
// 摘要为空（未提供服务端摘要）时只按键命中，与事务内一致。
func (n *Node) priorOperation(ctx context.Context, origin, actor, key, digest string) (Operation, bool, error) {
	var body string
	var recorded []byte
	err := n.DB.QueryRowContext(ctx,
		"SELECT body,request_digest FROM queue WHERE origin=? AND actor=? AND request_key=?",
		origin, actor, key).Scan(&body, &recorded)
	if err == sql.ErrNoRows {
		return Operation{}, false, nil
	}
	if err != nil {
		return Operation{}, false, err
	}
	if digest != "" && hex.EncodeToString(recorded) != digest {
		return Operation{}, false, fault("conflict", "同一请求不能使用不同参数")
	}
	var prior Operation
	if e := json.Unmarshal([]byte(body), &prior); e != nil {
		return Operation{}, false, e
	}
	return prior, true, nil
}

// prepareDatabaseTarget 在**受理节点**上完成读回前的两件事与读回本身。
//
// 读回放在入口节点是错的：真正写库的是受理节点，窗口也在这里；
// 入口拿到的结论未必对应当前这次写入。
func (n *Node) prepareDatabaseTarget(ctx context.Context, origin string, r Request) (*int64, *Operation, error) {
	key := databaseResourceKey(r.Kind, r.Payload)
	if key == "" {
		return nil, nil, nil
	}
	// 1) 在途数与资源版本用**一条**查询读取：两次读之间资源可能变过，
	//    那会让"没有在途"与"版本是 X"这两个结论来自不同快照。
	var inFlight int
	var seq int64
	if e := n.DB.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(terminal=0),0), COALESCE(MAX(seq),0) FROM queue WHERE resource_key=?",
		key).Scan(&inFlight, &seq); e != nil {
		return nil, nil, e
	}
	if inFlight > 0 {
		// 并发同参重试：两份请求都首查未命中，第一份先入队，第二份走到这里。
		// 返回冲突前按**与首查相同的条件**再查一次——第一份此刻已登记，
		// 这次提交应当原样返回它，而不是把重试变成一次失败。
		prior, hit, e := n.retryOperation(ctx, origin, r)
		if e != nil {
			return nil, nil, e
		}
		if hit {
			return nil, &prior, nil
		}
		return nil, nil, fault("conflict", "该数据库已有未结束的操作")
	}
	// 2) 记下读回前的资源版本，事务内据此判断读回是否已经过期。
	// 3) 建库还要向真实集群读回：库里可能是外部建的。
	if databaseChangeKind(r.Payload) == "create_database" {
		cluster, database := databaseTarget(r.Payload)
		exists, e := n.databaseSchemaExists(ctx, cluster, database)
		if e != nil {
			// 读不回来时先确认这次提交是不是重试：第一份可能刚刚完成。
			if prior, hit, e2 := n.retryOperation(ctx, origin, r); e2 != nil {
				return nil, nil, e2
			} else if hit {
				return nil, &prior, nil
			}
			return nil, nil, fault("dependency_unavailable", "无法确认目标库状态，已暂停受理")
		}
		if exists {
			if prior, hit, e2 := n.retryOperation(ctx, origin, r); e2 != nil {
				return nil, nil, e2
			} else if hit {
				return nil, &prior, nil
			}
			return nil, nil, fault("conflict", "该数据库已存在，删除后才可重建")
		}
	}
	return &seq, nil, nil
}
func (n *Node) enqueueTx(ctx context.Context, origin string, r Request, related func(*sql.Tx, Operation) error) (Operation, error) {
	return n.enqueueTxObserved(ctx, origin, r, related, nil)
}

func (n *Node) enqueueTxObserved(ctx context.Context, origin string, r Request, related func(*sql.Tx, Operation) error, observed *int64) (Operation, error) {
	// origin 是**已认证来源节点**，r.Actor 只是声明操作者：
	// 声明只用于同一来源内的幂等分桶，不参与授权，也不能跨来源命中别人的键。
	actor := r.Actor
	if r.InputDigest != "" {
		if _, e := hex.DecodeString(r.InputDigest); e != nil || len(r.InputDigest) != 64 {
			return Operation{}, fault("invalid_request", "请求摘要无效")
		}
		var body string
		var digest []byte
		e := n.DB.QueryRowContext(ctx, "SELECT body,request_digest FROM queue WHERE origin=? AND actor=? AND request_key=?", origin, actor, r.Key).Scan(&body, &digest)
		if e == nil {
			if hex.EncodeToString(digest) != r.InputDigest {
				return Operation{}, fault("conflict", "同一请求不能使用不同参数")
			}
			var prior Operation
			e = json.Unmarshal([]byte(body), &prior)
			return prior, e
		}
		if e != sql.ErrNoRows {
			return Operation{}, e
		}
	}
	if r.Kind == "name" && r.ExpectedRevision != nil {
		var name string
		if e := json.Unmarshal(r.Payload, &name); e != nil {
			return Operation{}, e
		}
		r.Payload, _ = json.Marshal(nameChange{Name: name, ExpectedRevision: *r.ExpectedRevision})
	}
	if r.ID == "" && r.Key != "" {
		sum := sha256.Sum256([]byte(origin + "\x00" + actor + "\x00" + r.Key))
		r.ID = n.ID + "_" + hex.EncodeToString(sum[:])
	}
	payloadLimit := 256 * 1024
	if r.Kind == "database" {
		payloadLimit = 4 * 1024 * 1024
	}
	if operationOwner(r.ID) != n.ID || !operations.ValidID(r.ID) || len(r.Key) > 128 || len(r.Payload) > payloadLimit {
		return Operation{}, fault("invalid_request", "请求标识或内容无效")
	}
	var targetName string
	switch r.Kind {
	case "storage_pool_create", "storage_pool_ec":
		if operationOwner(r.ResourceID) != n.ID || !operations.ValidID(r.ResourceID) {
			return Operation{}, fault("invalid_request", "存储池标识无效")
		}
		r.ExpectedRevision = nil
	case "storage_root":
		// 执行器持有登记文件的修订与锁。
		r.ExpectedRevision = nil
	case "monitoring_config":
		if e := n.validateArchiveRequest(ctx, r.Payload); e != nil {
			return Operation{}, e
		}
		// 共享配置的版本在工作流事务中再次核验。
		r.ExpectedRevision = nil
		r.ResourceID = "monitoring"
	case "monitoring_deploy":
		var d protocol.MonitoringDeployment
		if e := json.Unmarshal(r.Payload, &d); e != nil {
			return Operation{}, e
		}
		if e := d.Validate(); e != nil {
			return Operation{}, fault("invalid_request", e.Error())
		}
		if d.NodeID != n.ID || d.ClusterID != n.cluster {
			return Operation{}, fault("forbidden", "监控部署身份不匹配")
		}
		r.ResourceID = "monitoring"
	case "shared_initialize":
		var input SharedInitialize
		if err := json.Unmarshal(r.Payload, &input); err != nil {
			return Operation{}, err
		}
		if input.Database != protocol.SharedDatabaseName {
			return Operation{}, fault("invalid_request", "OPSD 数据库名称须为 opsd_core")
		}
	case "compose_register":
		var selection ComposeSelection
		if e := json.Unmarshal(r.Payload, &selection); e != nil {
			return Operation{}, e
		}
		if len(selection.ID) != 64 || selection.EngineID == "" {
			return Operation{}, fault("invalid_request", "项目标识无效")
		}
		r.ResourceID = selection.ID
	case "compose":
		var selection ComposeSelection
		if e := json.Unmarshal(r.Payload, &selection); e != nil {
			return Operation{}, e
		}
		ref, e := n.registeredCompose(ctx, selection.ID)
		if e != nil {
			return Operation{}, fault("not_found", "项目尚未登记")
		}
		if ref.EngineID != selection.EngineID {
			return Operation{}, fault("conflict", "Docker Engine 身份不同")
		}
		action := protocol.ComposeAction{Project: ref, Action: selection.Action, ExpectedRevision: selection.ExpectedRevision}
		if e = action.Validate(); e != nil {
			return Operation{}, fault("invalid_request", e.Error())
		}
		r.Payload, _ = json.Marshal(action)
		r.ResourceID = ref.ID

	case "task_save":
		var task ScheduledTask
		if e := json.Unmarshal(r.Payload, &task); e != nil {
			return Operation{}, e
		}
		if _, e := task.schedule(); e != nil {
			return Operation{}, e
		}
		r.ResourceID = task.ID
	case "task_run":
		var action protocol.ShellAction
		if e := json.Unmarshal(r.Payload, &action); e != nil {
			return Operation{}, e
		}
		if e := action.Validate(); e != nil {
			return Operation{}, fault("invalid_request", e.Error())
		}
		r.ResourceID = action.TaskID

	case "database_step":
		var a protocol.DatabaseAction
		if e := json.Unmarshal(r.Payload, &a); e != nil {
			return Operation{}, e
		}
		if e := a.Validate(); e != nil {
			return Operation{}, fault("invalid_request", e.Error())
		}
		if r.ResourceID == "" {
			return Operation{}, fault("invalid_request", "数据库步骤缺少所属集群")
		}
	case "database":
		var input DatabaseSubmission
		if e := json.Unmarshal(r.Payload, &input); e != nil {
			return Operation{}, e
		}
		if input.Cluster.Coordinator != n.ID {
			return Operation{}, fault("forbidden", "数据库变更须由所属协调节点受理")
		}
		if e := validateDatabaseSubmission(input); e != nil {
			return Operation{}, e
		}
	case "container":
		var action protocol.ContainerAction
		if e := json.Unmarshal(r.Payload, &action); e != nil {
			return Operation{}, e
		}
		if e := action.Validate(); e != nil {
			return Operation{}, fault("invalid_request", e.Error())
		}
		if action.ExpectedRevision != "" {
			result, e := n.executeRead(ctx, &protocol.ContainerInspect{ContainerRef: action.ContainerRef})
			if e != nil {
				return Operation{}, e
			}
			current, ok := result.(*protocol.ContainerInspectResult)
			if !ok {
				return Operation{}, fault("dependency_unavailable", "容器状态不可用")
			}
			if reason := current.Container.ReadOnlyReason; reason != "" {
				return Operation{}, fault("forbidden", reason)
			}
			if !current.Container.MatchesRevision(action.ExpectedRevision) {
				return Operation{}, fault("conflict", "容器已经变化，请重新读取")
			}
			if !action.CanApply(current.Container.State) {
				return Operation{}, fault("conflict", "容器当前状态不支持此操作")
			}
			targetName = current.Container.Name
			action.Project = current.Container.Project
			action.ProjectKnown = true
		} else {
			// 已有读取结果可提供显示名称，不增加一次没有版本条件的系统读取。
			n.dockerMu.Lock()
			for _, entry := range n.dockerReads {
				if entry.done != nil {
					continue
				}
				if result, ok := entry.value.(*protocol.DockerReadResult); ok {
					for _, container := range result.State.Containers {
						if container.ContainerRef == action.ContainerRef {
							targetName = container.Name
							action.Project = container.Project
							action.ProjectKnown = true
						}
					}
				}
			}
			n.dockerMu.Unlock()
		}
		r.Payload, _ = json.Marshal(action)
	case "firewall":
		var p protocol.ChangePlan
		if e := json.Unmarshal(r.Payload, &p); e != nil {
			return Operation{}, e
		}
		var body string
		if e := n.DB.QueryRowContext(ctx, "SELECT body FROM plans WHERE id=?", p.ID).Scan(&body); e != nil {
			return Operation{}, e
		}
		b, _ := json.Marshal(p)
		if string(b) != body || !p.Executable {
			return Operation{}, fault("conflict", "预览内容不匹配或不可执行")
		}
	case "component":
		var c protocol.ComponentAction
		if e := json.Unmarshal(r.Payload, &c); e != nil {
			return Operation{}, e
		}
		if c.Component != "firewall" || c.Action != "install" {
			return Operation{}, fault("invalid_request", "不支持此组件操作")
		}
	case "config":
		var c Config
		if e := json.Unmarshal(r.Payload, &c); e != nil {
			return Operation{}, e
		}
		if e := ValidateConfig(c); e != nil {
			return Operation{}, e
		}
		if c.Cached || c.LastSyncedAt != nil {
			return Operation{}, fault("conflict", "请重新读取节点配置")
		}
		before, err := n.Config(ctx)
		if err != nil {
			return Operation{}, err
		}
		if n.sharedEnabled() && (c.Storage != before.Storage || c.PreferredStorage != before.PreferredStorage) {
			return Operation{}, fault("forbidden", "OPSD 数据已绑定共享数据库，历史 CouchDB 配置保持原值")
		}
		if c.Listen != before.Listen {
			return Operation{}, fault("restart_required", "节点通信监听地址需要通过 opsd network 修改后重启节点")
		}
		if err = networkConfigurationChangeError(before, c); err != nil {
			return Operation{}, err
		}
	case "account":
		var a AccountChange
		if e := json.Unmarshal(r.Payload, &a); e != nil {
			return Operation{}, e
		}
		if a.Password != "" && (len(a.Password) < 8 || len(a.Password) > 1024) {
			return Operation{}, fault("invalid_request", "密码长度须为 8 至 1024 字节")
		}
	case "name":
		var name string
		if e := json.Unmarshal(r.Payload, &name); e != nil {
			var change nameChange
			if e = json.Unmarshal(r.Payload, &change); e != nil {
				return Operation{}, e
			}
			name = change.Name
		}
		if name == "" || len(name) > 255 {
			return Operation{}, fault("invalid_request", "名称须为 1 至 255 字节")
		}
	default:
		return Operation{}, fault("invalid_request", "未知修改类型")
	}
	digest := sha256.Sum256(append([]byte(r.Kind+"\x00"), r.Payload...))
	if r.Kind == "database" {
		var input DatabaseSubmission
		_ = json.Unmarshal(r.Payload, &input)
		fixed, _ := json.Marshal(input.Change)
		digest = sha256.Sum256(append([]byte(r.Kind+"\x00"), fixed...))
	}
	if r.InputDigest != "" {
		value, _ := hex.DecodeString(r.InputDigest)
		copy(digest[:], value)
	}
	encrypted, e := seal(r.Payload, []string{n.age.Recipient().String()})
	if e != nil {
		return Operation{}, e
	}
	payload, _ := json.Marshal(encrypted)
	n.mu.Lock()
	defer n.mu.Unlock()
	tx, e := n.DB.BeginTx(ctx, nil)
	if e != nil {
		return Operation{}, e
	}
	defer tx.Rollback()
	var existing string
	var priorDigest []byte
	// 去重与受理用同一归属：已认证来源 + 声明操作者 + 请求键。
	// 同 ID 命中时先核对归属：不是本来源受理的记录，不能读回也不能执行 related。
	var idOrigin string
	var idActor string
	if qe := tx.QueryRowContext(ctx, `SELECT body,request_digest,origin,actor FROM queue WHERE id=?`, r.ID).
		Scan(&existing, &priorDigest, &idOrigin, &idActor); qe == nil {
		if idOrigin != origin || idActor != actor {
			return Operation{}, fault("forbidden", "操作标识已归属其他来源")
		}
	}
	e = tx.QueryRowContext(ctx, `SELECT body,request_digest FROM queue
		WHERE (origin=? AND actor=? AND request_key<>'' AND request_key=?)`,
		origin, actor, r.Key).Scan(&existing, &priorDigest)
	if e != nil && errors.Is(e, sql.ErrNoRows) && r.Key != "" {
		// 迁移前的旧记录：(actor 为空) 且来源列存的是声明操作者。
		// 这类记录**只能用来阻止重复执行**，归属无法确认，因此不读回原结果、
		// 也不执行 related；按已知操作 ID 的授权查询仍然可用。
		var legacy string
		qe := tx.QueryRowContext(ctx, `SELECT body FROM queue
			WHERE actor='' AND origin=? AND request_key<>'' AND request_key=?`, actor, r.Key).Scan(&legacy)
		if qe == nil {
			return Operation{}, fault("outcome_unknown", "旧记录归属无法确认，请按操作标识查询原结果")
		}
		if !errors.Is(qe, sql.ErrNoRows) {
			return Operation{}, qe
		}
	}
	if e == nil {
		if string(digest[:]) != string(priorDigest) {
			return Operation{}, fault("conflict", "同一请求不能使用不同参数")
		}
		var op Operation
		e = json.Unmarshal([]byte(existing), &op)
		if e == nil && related != nil {
			e = related(tx, op)
			if e == nil {
				e = tx.Commit()
			}
		}
		return op, e
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return Operation{}, e
	}
	if r.Actor != "" && r.Key != "" {
		_, priorErr := requeststate.Lookup(ctx, tx, requeststate.Write{Actor: origin, Key: r.Key, Digest: hex.EncodeToString(digest[:])})
		if priorErr == nil || errors.Is(priorErr, requeststate.ErrConflict) {
			return Operation{}, fault("conflict", "同一请求键已用于其他写入")
		}
		if !errors.Is(priorErr, sql.ErrNoRows) {
			return Operation{}, priorErr
		}
	}
	// 建库/删库按**资源**判重，与回执键无关：回执键按已认证来源隔离后，
	// 换入口或换键都不该再产生第二个建库操作。
	resourceKey := databaseResourceKey(r.Kind, r.Payload)
	if resourceKey != "" {
		// 两种动作都要求同资源没有在途操作；只有建库还要看库是否已经存在。
		// 删库如果在“已存在”上也被拒绝，正常的删除就永远做不了。
		inFlight, e := databaseResourceInFlight(ctx, tx, resourceKey)
		if e != nil {
			return Operation{}, e
		}
		if inFlight {
			return Operation{}, fault("conflict", "该数据库已有未结束的操作")
		}
		// 读回发生在事务外：期间若有人推进过同一个库，那次读回已经过期，
		// 按旧结论受理就会在库里已经存在的情况下再建一次。
		if observed != nil {
			var current int64
			if e := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM queue WHERE resource_key=?", resourceKey).Scan(&current); e != nil {
				return Operation{}, e
			}
			if current > *observed {
				return Operation{}, fault("conflict", "该数据库在受理期间已变化，请重新提交")
			}
		}
		// 库是否存在不在这里判断：受理方已经向真实集群读回过。
		// 用历史操作推断会漏掉外部建的库，也会在库被外部删除后永久拒绝重建。
	}
	if r.Kind == "compose_register" {
		var selection ComposeSelection
		if e = json.Unmarshal(r.Payload, &selection); e == nil {
			e = checkComposeRegistration(ctx, tx, selection)
		}
		if e != nil {
			return Operation{}, e
		}
	}
	if r.Kind == "component" {
		var component protocol.ComponentAction
		if e = json.Unmarshal(r.Payload, &component); e != nil {
			return Operation{}, e
		}
		if component.ExpectedRevision != nil {
			state, _, err := firewallState(ctx, tx)
			if err != nil {
				return Operation{}, err
			}
			if state.Revision != *component.ExpectedRevision {
				return Operation{}, fault("conflict", "防火墙配置已经改变")
			}
			if component.Enable && state.Revision != state.ConfirmedRevision {
				return Operation{}, fault("conflict", "请先处理未确认的防火墙配置")
			}
		}
	}
	if r.ExpectedRevision != nil {
		var revision uint64
		switch r.Kind {
		case "name", "config":
			var value string
			e = tx.QueryRowContext(ctx, "SELECT config FROM node_identity WHERE id=1").Scan(&value)
			if e == nil {
				var c Config
				e = json.Unmarshal([]byte(value), &c)
				revision = c.Revision
			}
		case "account":
			e = tx.QueryRowContext(ctx, "SELECT revision FROM account WHERE id=1").Scan(&revision)
		case "task_save":
			e = tx.QueryRowContext(ctx, "SELECT revision FROM scheduled_tasks WHERE id=?", r.ResourceID).Scan(&revision)
			if e == sql.ErrNoRows {
				e = nil
			}
		}
		if e != nil {
			return Operation{}, e
		}
		if revision != *r.ExpectedRevision {
			return Operation{}, fault("precondition_failed", "资源版本已经改变")
		}
	}
	// Actor 保留请求里的**声明操作者**（未核验），Origin 记录已认证来源；
	// 两者不能互相覆盖。
	recordedActor := r.Actor
	if recordedActor == "" {
		recordedActor = origin
	}
	op := Operation{Key: r.Key, Origin: origin, OperationRecord: protocol.OperationRecord{ID: r.ID, State: protocol.Accepted, Revision: 1, Decision: "undecided", Steps: []protocol.OperationStep{}}, NodeID: n.ID, Subject: r.Kind, Actor: recordedActor, CreatedAt: n.Now().UTC(), UpdatedAt: n.Now().UTC(), Executor: "node"}
	if e = n.describeOperation(ctx, tx, r, targetName, &op); e != nil {
		return Operation{}, e
	}
	op.ResourceClaims = requestResources(r)
	if r.Kind == "compose_register" || r.Kind == "compose" || r.Kind == "task_save" || r.Kind == "task_run" || r.Kind == "storage_pool_ec" {
		op.ResourceID = r.ResourceID
	}
	if r.Kind == "database_step" {
		op.ResourceID = r.ResourceID
	}
	if r.Kind == "database" {
		var input DatabaseSubmission
		_ = json.Unmarshal(r.Payload, &input)
		op.ResourceID = input.Cluster.ID
	}
	if r.Kind == "firewall" {
		var p protocol.ChangePlan
		_ = json.Unmarshal(r.Payload, &p)
		op.PlanID = p.ID
	}
	phase := "queued"
	if r.Kind == "task_run" {
		var count, total int
		if e = tx.QueryRowContext(ctx, "SELECT count(*),COALESCE(sum(json_extract(body,'$.resource_id')=?),0) FROM queue WHERE kind='task_run' AND terminal=0", r.ResourceID).Scan(&total, &count); e != nil {
			return op, e
		}
		if count > 0 || total >= 8 {
			op.State = protocol.Rejected
			op.Error = &protocol.Error{Code: "task_busy", Message: "任务正在执行或节点并发已满"}
			phase = "finished"
		}
	}
	b, _ := json.Marshal(op)
	result, e := tx.ExecContext(ctx, "INSERT INTO queue(id,origin,actor,kind,payload,request_key,request_digest,body,terminal,phase,resource_key) VALUES(?,?,?,?,?,?,?,?,?,?,?)", r.ID, origin, actor, r.Kind, string(payload), r.Key, digest[:], string(b), operations.Terminal(op.State), phase, resourceKey)
	if e != nil {
		return op, e
	}
	seq, e := result.LastInsertId()
	if e != nil {
		return op, e
	}
	op.Sequence = uint64(seq)
	b, _ = json.Marshal(op)
	if _, e = tx.ExecContext(ctx, "UPDATE queue SET body=? WHERE id=?", string(b), r.ID); e != nil {
		return op, e
	}
	if op.PlanID != "" && r.Kind != "storage_pool_create" {
		if _, e = tx.ExecContext(ctx, "UPDATE plans SET operation_id=COALESCE(operation_id,?) WHERE id=?", op.ID, op.PlanID); e != nil {
			return op, e
		}
	}
	if e = n.appendTx(ctx, tx, "operation", op.ID, op, n.Now()); e != nil {
		return op, e
	}
	if related != nil {
		if e = related(tx, op); e != nil {
			return op, e
		}
	}
	if e = tx.Commit(); e != nil {
		return op, e
	}
	n.notifyChange(Change{Resource: "operations", NodeID: n.ID})
	return op, nil
}
func (n *Node) operation(ctx context.Context, id string) (Operation, error) {
	var op Operation
	var b string
	e := n.DB.QueryRowContext(ctx, "SELECT body FROM queue WHERE id=?", id).Scan(&b)
	if e == nil {
		e = json.Unmarshal([]byte(b), &op)
	}
	if e == nil && op.State == protocol.AwaitingConfirmation && n.Executor != nil {
		reply, err := n.Executor.Call(ctx, &protocol.OperationQuery{OperationID: id})
		if q, ok := reply.(*protocol.OperationQueryResult); err == nil && ok && q.Record != nil && q.Record.Revision+1 == op.Revision && q.Record.State == op.State {
			op.ConfirmationRemainingSeconds = q.Record.ConfirmationRemainingSeconds
		} else {
			op.ResultPendingSync = true
			op.ConfirmationRemainingSeconds = nil
		}
	}
	return op, e
}
func (n *Node) GetOperation(ctx context.Context, id string) (Operation, error) {
	if n.sharedActive() {
		if op, err := n.sharedOperation(ctx, id); err == nil {
			return op, nil
		}
	}
	target := operationOwner(id)
	if target == "" {
		return Operation{}, fault("invalid_request", "操作标识无效")
	}
	var op Operation
	e := n.Call(ctx, target, "operation.get", id, &op)
	if e != nil && target != n.ID {
		var r Record
		r, err := n.latest(ctx, target, "operation", id)
		if err == nil {
			err = json.Unmarshal(r.Data, &op)
			op.ResultPendingSync = true
			e = err
		}
	}
	if e == nil {
		e = n.observe(ctx, "operation:"+op.ID, op.Revision)
	}
	return op, e
}
func (n *Node) saveOperation(ctx context.Context, op *Operation, phase string) error {
	if op.Error != nil {
		op.Error.RequestID = op.ID
	}
	op.UpdatedAt = n.Now().UTC()
	b, e := json.Marshal(op)
	if e != nil {
		return e
	}
	tx, e := n.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	result, e := tx.ExecContext(ctx, "UPDATE queue SET body=?,phase=?,terminal=? WHERE id=? AND terminal=0 AND json_extract(body,'$.revision')<=?", string(b), phase, operations.Terminal(op.State), op.ID, op.Revision)
	if e != nil {
		return e
	}
	count, e := result.RowsAffected()
	if e != nil {
		return e
	}
	if count != 1 {
		return fault("conflict", "操作状态已改变")
	}
	if e = n.firewallOperation(ctx, tx, *op); e != nil {
		return e
	}
	if e = n.appendTx(ctx, tx, "operation", op.ID, op, n.Now()); e != nil {
		return e
	}
	if request := requeststate.Current(ctx); request != nil {
		data, _ := json.Marshal(op)
		if e = requeststate.Finish(ctx, tx, requeststate.Receipt{Write: *request, ResourceID: op.ID, Result: data}); e != nil {
			return e
		}
	}
	if e = tx.Commit(); e == nil {
		n.notifyChange(Change{Resource: "operations", NodeID: n.ID})
		if op.Subject == "compose" {
			n.invalidateContainers()
			n.notifyChange(Change{Resource: "compose", NodeID: n.ID})
		}
		if op.Subject == "task_run" {
			n.notifyChange(Change{Resource: "tasks", NodeID: n.ID})
		}
		if op.Subject == "container" {
			n.invalidateContainers()
		}
		if op.Subject == "firewall_config" {
			n.notifyChange(Change{Resource: "firewall", NodeID: n.ID})
		}
	}
	return e
}
func (n *Node) queueLoop() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		n.advance()
		select {
		case <-n.ctx.Done():
			return
		case <-n.wake:
		case <-ticker.C:
		}
	}
}
func (n *Node) advance() {
	n.advanceMu.Lock()
	defer n.advanceMu.Unlock()
	rows, err := n.DB.QueryContext(n.ctx, "SELECT id,kind,payload,phase,body FROM queue WHERE terminal=0 AND kind<>'task_run' ORDER BY seq")
	if err != nil {
		return
	}
	type entry struct {
		id, kind, payload, phase string
		op                       Operation
	}
	entries := []entry{}
	for rows.Next() {
		var v entry
		var body string
		if err = rows.Scan(&v.id, &v.kind, &v.payload, &v.phase, &body); err != nil {
			break
		}
		if err = json.Unmarshal([]byte(body), &v.op); err != nil {
			break
		}
		entries = append(entries, v)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return
	}
	var prior []entry
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, v := range entries {
		if len(v.op.ResourceClaims) == 0 {
			var secret Secret
			if json.Unmarshal([]byte(v.payload), &secret) != nil {
				return
			}
			plain, e := unseal(secret, n.age)
			if e != nil {
				return
			}
			v.op.ResourceClaims = requestResources(Request{Kind: v.kind, Payload: plain})
		}
		blocker := ""
		for _, p := range prior {
			if protocol.ResourcesConflict(v.op.ResourceClaims, p.op.ResourceClaims) {
				blocker = p.id
				break
			}
		}
		prior = append(prior, v)
		if v.phase == "queued" && blocker != "" {
			if v.op.BlockingOperation != blocker {
				v.op.BlockingOperation = blocker
				v.op.WaitingReason = "resource_busy"
				v.op.Revision++
				_ = n.saveOperation(n.ctx, &v.op, v.phase)
			}
			continue
		}
		if v.op.WaitingReason == "resource_busy" {
			v.op.WaitingReason = ""
			v.op.BlockingOperation = ""
			v.op.Revision++
			if n.saveOperation(n.ctx, &v.op, v.phase) != nil {
				continue
			}
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-n.ctx.Done():
				return
			}
			defer func() { <-slots }()
			n.advanceFiltered("id=?", id)
		}(v.id)
	}
	wg.Wait()
}
func (n *Node) advanceFiltered(filter string, args ...any) {
	ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	defer cancel()
	var id, origin, kind, encrypted, phase string
	e := n.DB.QueryRowContext(ctx, "SELECT id,origin,kind,payload,phase FROM queue WHERE terminal=0 AND "+filter+" ORDER BY seq LIMIT 1", args...).Scan(&id, &origin, &kind, &encrypted, &phase)
	if e != nil {
		return
	}
	op, e := n.operation(ctx, id)
	if e != nil {
		return
	}
	if op.State == protocol.AttentionRequired && op.Error != nil && op.Error.Code == "restored_state" {
		return
	}
	if kind == "shared_initialize" && op.State == protocol.AttentionRequired {
		return
	}
	if phase == "queued" && kind != "shared_initialize" && kind != "database_step" {
		if n.waitingSharedRecovery(id) {
			if op.WaitingReason != "shared_recovery" {
				op.WaitingReason = "shared_recovery"
				op.Revision++
				_ = n.saveOperation(ctx, &op, phase)
			}
			return
		}
		if op.WaitingReason == "shared_recovery" {
			op.WaitingReason = ""
			op.Revision++
			if n.saveOperation(ctx, &op, phase) != nil {
				return
			}
		}
	}
	finish := func(state protocol.OperationState, e error) {
		op.State = state
		op.Revision++
		if e != nil {
			code := "conflict"
			if kind == "storage_root" {
				code = firewall.Code(e)
			}
			op.Error = &protocol.Error{Code: code, Message: e.Error()}
		}
		_ = n.saveOperation(ctx, &op, "finished")
	}
	if phase == "queued" && !strings.HasPrefix(origin, "token:") && !strings.HasPrefix(origin, "account:") && !strings.HasPrefix(origin, "system:") && !n.Active(ctx, origin) {
		finish(protocol.Rejected, fault("forbidden", "请求来源已撤销"))
		return
	}
	claimed := false
	if phase == "queued" {
		result, err := n.DB.ExecContext(ctx, "UPDATE queue SET phase='dispatching' WHERE id=? AND phase='queued' AND terminal=0", id)
		if err != nil {
			return
		}
		count, err := result.RowsAffected()
		if err != nil || count != 1 {
			return
		}
		claimed = true
		phase = "dispatching"
	}

	var secret Secret
	if e = json.Unmarshal([]byte(encrypted), &secret); e != nil {
		return
	}
	plain, e := unseal(secret, n.age)
	if e != nil {
		finish(protocol.Rejected, e)
		return
	}
	if kind == "database" {
		if n.sharedEnabled() && !n.sharedActive() {
			return
		}
		n.advanceDatabase(ctx, &op, plain)
		return
	}
	if kind == "storage_pool_create" {
		n.advancePool(ctx, &op, plain)
		return
	}
	if kind != "firewall" && kind != "component" && kind != "firewall_config" && kind != "container" && kind != "database_step" && kind != "task_run" && kind != "compose" && kind != "monitoring_deploy" {
		e = n.applyLocal(ctx, kind, plain, &op)
		if e != nil {
			if kind == "shared_initialize" && n.sharedEnabled() {
				op.State = protocol.AttentionRequired
				op.Error = &protocol.Error{Code: "dependency_unavailable", Message: e.Error()}
				op.Revision++
				_ = n.saveOperation(ctx, &op, "submitted")
			} else {
				finish(protocol.Rejected, e)
			}
		}
		return
	}
	if n.Executor == nil {
		return
	}
	var result protocol.Payload
	if claimed {
		// 先记下发送意图。进程中断后只查询/封存同一 ID，不重新发送未知结果的动作。
		action := protocol.OperationAction{Kind: kind}
		if kind == "monitoring_deploy" {
			action.Monitoring = &protocol.MonitoringDeployment{}
			e = json.Unmarshal(plain, action.Monitoring)
		} else if kind == "compose" {
			action.Compose = &protocol.ComposeAction{}
			e = json.Unmarshal(plain, action.Compose)
		} else if kind == "task_run" {
			action.Kind = "shell"
			action.Shell = &protocol.ShellAction{}
			e = json.Unmarshal(plain, action.Shell)
			if e == nil && action.Shell.ExpectedRevision > 0 {
				task, err := n.Task(ctx, action.Shell.TaskID)
				if err != nil {
					e = err
				} else if task.Revision != action.Shell.ExpectedRevision {
					e = fault("conflict", "任务定义已经改变，原执行请求已拒绝")
				}
			}
		} else if kind == "database_step" {
			action.Kind = "database"
			action.Database = &protocol.DatabaseAction{}
			e = json.Unmarshal(plain, action.Database)
		} else if kind == "container" {
			action.Container = &protocol.ContainerAction{}
			e = json.Unmarshal(plain, action.Container)
		} else if kind == "firewall_config" {
			action.FirewallConfig = &protocol.FirewallTarget{}
			e = json.Unmarshal(plain, action.FirewallConfig)
		} else if kind == "firewall" {
			action.Firewall = &protocol.ChangePlan{}
			e = json.Unmarshal(plain, action.Firewall)
		} else {
			action.Component = &protocol.ComponentAction{}
			e = json.Unmarshal(plain, action.Component)
			if e == nil && action.Component.ExpectedRevision != nil {
				state, err := n.FirewallConfig(ctx)
				if err != nil {
					e = err
				} else if state.Revision != *action.Component.ExpectedRevision {
					e = fault("conflict", "防火墙配置已经改变，原安装请求已拒绝")
				}
			}
		}
		if e != nil {
			finish(protocol.Rejected, e)
			return
		}
		result, e = n.Executor.Call(ctx, &protocol.OperationSubmit{OperationID: id, ContractVersion: protocol.ContractVersion, Action: action})
		var rejected *firewall.Fault
		if errors.As(e, &rejected) {
			if rejected.Code == "not_accepted_busy" {
				reset, err := n.DB.ExecContext(ctx, "UPDATE queue SET phase='queued' WHERE id=? AND phase='dispatching' AND terminal=0", id)
				if err != nil {
					return
				}
				if count, err := reset.RowsAffected(); err != nil || count != 1 {
					return
				}
				return
			}
			op.Error = &protocol.Error{Code: rejected.Code, Message: rejected.Message}
			finish(protocol.Rejected, nil)
			return
		}
	} else {
		result, e = n.Executor.Call(ctx, &protocol.OperationQuery{OperationID: id})
		if e == nil {
			if q, ok := result.(*protocol.OperationQueryResult); ok && !q.Found {
				result, e = n.Executor.Call(ctx, &protocol.OperationReconcile{OperationID: id})
			}
		}
	}
	if e != nil {
		return
	}
	var record *protocol.OperationRecord
	switch p := result.(type) {
	case *protocol.OperationUpdated:
		record = &p.Record
	case *protocol.OperationQueryResult:
		record = p.Record
	case *protocol.OperationReconcileResult:
		record = &p.Record
	}
	if record == nil || record.ID != id {
		return
	}
	if record.Revision+1 == op.Revision && record.State == op.State && phase == "submitted" && sameOperationError(record.Error, op.Error) {
		return
	}
	op.OperationRecord = *record
	op.Revision++
	op.ResultPendingSync = false
	if err := n.saveOperation(ctx, &op, "submitted"); err == nil && kind == "component" && record.State == protocol.Succeeded {
		n.checkFirewall(ctx)
	}
}

func sameOperationError(a, b *protocol.Error) bool {
	if a == nil || b == nil {
		return a == b
	}
	// 节点在保存时补充 RequestID。
	return a.Code == b.Code && a.Message == b.Message
}

func (n *Node) applyLocal(ctx context.Context, kind string, plain []byte, op *Operation) error {
	if kind == "storage_pool_ec" {
		return n.applyPoolECPolicy(ctx, plain, op)
	}
	if kind == "storage_root" {
		return n.applyStorageRoot(ctx, plain, op)
	}
	if kind == "monitoring_config" {
		return n.advanceArchive(ctx, op, plain)
	}
	if kind == "shared_initialize" {
		return n.advanceSharedInitialization(ctx, op, plain)
	}
	if kind == "compose_register" {
		return n.registerCompose(ctx, plain, op)
	}
	if kind == "task_save" {
		return n.applyTask(ctx, plain, op)
	}
	c, e := n.Config(ctx)
	if e != nil {
		return e
	}
	var credentials *Credentials
	var accountChange *AccountChange
	var passwordHash string
	var secretJSON []byte
	switch kind {
	case "name":
		if e = json.Unmarshal(plain, &c.Name); e != nil {
			var change nameChange
			if e = json.Unmarshal(plain, &change); e != nil {
				return e
			}
			if change.ExpectedRevision != c.Revision {
				return fault("conflict", "节点配置已改变，请重新读取")
			}
			c.Name = change.Name
		}
	case "config":
		var next Config
		if e = json.Unmarshal(plain, &next); e != nil {
			return e
		}
		if next.Revision != c.Revision {
			return fault("conflict", "节点配置已改变，请重新读取")
		}
		if next.Listen != c.Listen {
			return fault("restart_required", "节点通信监听地址需要通过 opsd network 修改后重启节点")
		}
		if e = networkConfigurationChangeError(c, next); e != nil {
			return e
		}
		if e = ValidateConfig(next); e != nil {
			return e
		}
		if next.Storage != c.Storage {
			if n.Executor == nil {
				return fault("dependency_unavailable", "本机执行器不可用")
			}
			value, err := n.Executor.Storage(ctx, next.Storage)
			if err != nil {
				return err
			}
			credentials = &value
		}
		c = next
		if c.Console {
			c.CoordinatorCandidate = true
		}
	case "account":
		accountChange = &AccountChange{}
		if e = json.Unmarshal(plain, accountChange); e != nil {
			return e
		}
		a, err := n.Account(ctx)
		if err != nil {
			return err
		}
		if accountChange.Username == "" {
			accountChange.Username = a.Username
		}
		if accountChange.Entrance == "" {
			accountChange.Entrance = a.Entrance
		}
		if e = account.Validate(accountChange.Username, accountChange.Entrance); e != nil {
			return e
		}
		if accountChange.Password == "" {
			b, err := unseal(a.Secret, n.age)
			if err != nil {
				return err
			}
			accountChange.Password = string(b)
		}
		passwordHash, e = account.Hash(accountChange.Password)
		if e != nil {
			return e
		}
		recipients, err := n.recipients(ctx)
		if err != nil {
			return err
		}
		secret, err := seal([]byte(accountChange.Password), recipients)
		if err != nil {
			return err
		}
		secretJSON, _ = json.Marshal(secret)
	default:
		return fault("invalid_request", "未知修改类型")
	}
	var complete func(bool)
	if accountChange == nil && n.Configure != nil {
		complete, e = n.Configure(ctx, c)
		if e != nil {
			return e
		}
	}
	committed := false
	if complete != nil {
		defer func() { complete(committed) }()
	}
	tx, e := n.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if accountChange != nil {
		query := "UPDATE account SET username=?,password_hash=?,entrance=?,secret=?,revision=revision+1 WHERE id=1"
		args := []any{accountChange.Username, passwordHash, accountChange.Entrance, string(secretJSON)}
		if accountChange.Revision > 0 {
			query += " AND revision=?"
			args = append(args, accountChange.Revision)
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return fault("conflict", "账号已改变，请重新读取")
		}
		if _, e = tx.ExecContext(ctx, "UPDATE sessions SET revoked_at=? WHERE revoked_at IS NULL", n.Now().Unix()); e != nil {
			return e
		}
		if e = n.publishAccountTx(ctx, tx); e != nil {
			return e
		}
		if e = n.publishMemberTx(ctx, tx, c); e != nil {
			return e
		}
	} else {
		c.Revision++
		b, _ := json.Marshal(c)
		if _, e = tx.ExecContext(ctx, "UPDATE node_identity SET config=? WHERE id=1", string(b)); e != nil {
			return e
		}
		if credentials != nil {
			b, _ = json.Marshal(credentials)
			encrypted, err := seal(b, []string{n.age.Recipient().String()})
			if err != nil {
				return err
			}
			b, _ = json.Marshal(encrypted)
			if _, e = tx.ExecContext(ctx, "INSERT INTO storage_credentials(id,secret) VALUES('admin',?) ON CONFLICT(id) DO UPDATE SET secret=excluded.secret", string(b)); e != nil {
				return e
			}
		}
		if e = n.publishMemberTx(ctx, tx, c); e != nil {
			return e
		}
		if e = n.appendTx(ctx, tx, "config", n.ID, c, n.Now()); e != nil {
			return e
		}
	}
	op.State = protocol.Succeeded
	op.Revision++
	op.UpdatedAt = n.Now().UTC()
	b, _ := json.Marshal(op)
	if _, e = tx.ExecContext(ctx, "UPDATE queue SET body=?,phase='finished',terminal=1 WHERE id=?", string(b), op.ID); e != nil {
		return e
	}
	if e = n.appendTx(ctx, tx, "operation", op.ID, op, n.Now()); e != nil {
		return e
	}
	if e = tx.Commit(); e == nil {
		committed = true
		n.notifyChange(Change{Resource: "nodes"})
		resource := "settings"
		if accountChange != nil {
			resource = "account"
		}
		n.notifyChange(Change{Resource: resource, NodeID: n.ID})
	}
	return e
}

type OperationDecision struct {
	ID               string `json:"id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	AcceptCurrent    bool   `json:"accept_current"`
}

func (n *Node) decide(ctx context.Context, method string, d OperationDecision) (Operation, error) {
	op, e := n.operation(ctx, d.ID)
	if e != nil {
		return op, e
	}
	if op.Error != nil && op.Error.Code == "restored_state" {
		if d.ExpectedRevision != op.Revision || method != "operation.resolve" || !d.AcceptCurrent {
			return op, fault("conflict", "请核对原操作后接受当前状态")
		}
		op.State, op.Error = protocol.ResolvedManually, nil
		op.Revision++
		return op, n.saveOperation(ctx, &op, "finished")
	}
	if op.Subject == "shared_initialize" && method == "operation.recover" {
		if d.ExpectedRevision != op.Revision || op.State != protocol.AttentionRequired {
			return op, fault("conflict", "共享迁移阶段已经变化")
		}
		op.State = protocol.Applying
		op.Error = nil
		op.Revision++
		return op, n.saveOperation(ctx, &op, "submitted")
	}
	if op.Subject == "database" {
		return n.decideDatabase(ctx, method, d, op)
	}
	if op.Subject == "monitoring_config" {
		return n.decideArchive(ctx, method, d, op)
	}
	if op.Subject == "storage_pool_create" {
		return n.decidePool(ctx, method, d, op)
	}
	var p protocol.Payload
	switch method {
	case "operation.confirm":
		p = &protocol.OperationConfirm{OperationID: d.ID, ExpectedRevision: d.ExpectedRevision - 1}
	case "operation.recover":
		p = &protocol.OperationRecover{OperationID: d.ID, ExpectedRevision: d.ExpectedRevision}
		if op.Subject == "container" || op.Subject == "database_step" || op.Subject == "monitoring_deploy" {
			p = &protocol.OperationRecover{OperationID: d.ID, ExpectedRevision: d.ExpectedRevision - 1}
		}
	case "operation.resolve":
		p = &protocol.OperationResolve{OperationID: d.ID, ExpectedRevision: d.ExpectedRevision - 1, AcceptCurrent: d.AcceptCurrent}
	}
	if op.State == protocol.Accepted {
		return op, fault("conflict", "请求尚未开始")
	}
	reply, e := n.executeRead(ctx, p)
	if e != nil {
		return op, e
	}
	if result, ok := reply.(*protocol.OperationUpdated); ok {
		op.OperationRecord = result.Record
		op.Revision++
		e = n.saveOperation(ctx, &op, "submitted")
	}
	return op, e
}
func (n *Node) Decide(ctx context.Context, method string, d OperationDecision) (Operation, error) {
	var op Operation
	e := n.Call(ctx, operationOwner(d.ID), method, d, &op)
	return op, e
}
func (n *Node) cancelQueued(ctx context.Context, id string) (Operation, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	tx, e := n.DB.BeginTx(ctx, nil)
	if e != nil {
		return Operation{}, e
	}
	defer tx.Rollback()
	var b, phase string
	e = tx.QueryRowContext(ctx, "SELECT body,phase FROM queue WHERE id=?", id).Scan(&b, &phase)
	var op Operation
	if e == nil {
		e = json.Unmarshal([]byte(b), &op)
	}
	if e != nil {
		return op, e
	}
	if phase != "queued" {
		return op, fault("conflict", "请求已经开始")
	}
	op.State = protocol.Rejected
	op.Revision++
	op.UpdatedAt = n.Now().UTC()
	op.Error = &protocol.Error{Code: "cancelled", Message: "请求已取消"}
	b2, _ := json.Marshal(op)
	result, e := tx.ExecContext(ctx, "UPDATE queue SET body=?,phase='finished',terminal=1 WHERE id=? AND phase='queued'", string(b2), id)
	if e != nil {
		return op, e
	}
	count, e := result.RowsAffected()
	if e != nil || count != 1 {
		return op, fault("conflict", "请求已经开始")
	}
	if e = n.firewallOperation(ctx, tx, op); e != nil {
		return op, e
	}
	if e = n.appendTx(ctx, tx, "operation", id, op, n.Now()); e != nil {
		return op, e
	}
	e = tx.Commit()
	n.notifyChange(Change{Resource: "operations", NodeID: n.ID})
	if op.Subject == "firewall_config" {
		n.notifyChange(Change{Resource: "firewall", NodeID: n.ID})
	}
	return op, e
}

type OperationPosition struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

// 历史 JSON 的 UTC 时间保留原样；分别比较秒和小数，兼容可变精度。
const operationCreatedOrder = "substr(json_extract(body,'$.created_at'),1,19),CAST('0'||substr(json_extract(body,'$.created_at'),20) AS REAL),id"
const operationCreatedOrderDesc = "substr(json_extract(body,'$.created_at'),1,19) DESC,CAST('0'||substr(json_extract(body,'$.created_at'),20) AS REAL) DESC,id DESC"

func operationBefore(a, b Operation) bool {
	if a.CreatedAt.Equal(b.CreatedAt) {
		return a.ID > b.ID
	}
	return a.CreatedAt.After(b.CreatedAt)
}

func (p OperationPosition) includes(op Operation) bool {
	return op.CreatedAt.Before(p.CreatedAt) || (op.CreatedAt.Equal(p.CreatedAt) && op.ID < p.ID)
}

type ListQuery struct {
	ResourceID    string         `json:"resource_id,omitempty"`
	Authorization *apiauth.Token `json:"authorization,omitempty"`
	Key           string         `json:"key,omitempty"`
	Actor         string         `json:"actor,omitempty"`
	// Origin 由调度层填入的是已认证来源，不来自载荷。
	Origin    string                       `json:"-"`
	Positions map[string]OperationPosition `json:"positions,omitempty"`
	Pending   bool                         `json:"pending"`
	State     string                       `json:"state"`
	Before    *OperationPosition           `json:"before,omitempty"`
	Limit     int                          `json:"limit"`
}
type OperationList struct {
	archived      map[string]Record
	NextPositions map[string]OperationPosition `json:"next_positions,omitempty"`
	Items         []Operation                  `json:"items"`
	Next          *OperationPosition           `json:"next,omitempty"`
	Unavailable   []string                     `json:"unavailable,omitempty"`
}

func (n *Node) localOperations(ctx context.Context, q ListQuery) (OperationList, error) {
	if q.Limit < 1 || q.Limit > 100 {
		q.Limit = 50
	}
	query := "SELECT body FROM queue WHERE kind<>'database_step'"
	args := []any{}
	if n.sharedActive() {
		query += " AND (kind<>'database' OR COALESCE(json_extract(body,'$.coordinator_epoch'),0)=0 OR json_extract(body,'$.node_id')=?)"
		args = append(args, n.ID)
	}
	if q.Origin != "" && q.Origin != n.ID {
		// 远端来源只看到自己有权推进的操作品种；过滤在分页与游标之前完成。
		kinds := n.Capabilities.Kinds(q.Origin)
		if len(kinds) == 0 {
			return OperationList{Items: []Operation{}}, nil
		}
		query += " AND kind IN (?" + strings.Repeat(",?", len(kinds)-1) + ")"
		for _, kind := range kinds {
			args = append(args, kind)
		}
	}
	if q.Authorization != nil {
		m, e := n.Member(ctx, n.ID)
		if e != nil {
			return OperationList{}, e
		}
		parts := []string{}
		for _, pair := range [][2]string{{"name", "nodes"}, {"container", "containers"}, {"firewall", "firewall"}, {"firewall_config", "firewall"}, {"component", "firewall"}, {"task_save", "tasks"}, {"task_run", "tasks"}, {"compose", "compose"}, {"compose_register", "compose"}} {
			if q.Authorization.Allows(pair[1], "read", n.ID, m.Region) {
				parts = append(parts, "kind=?")
				args = append(args, pair[0])
			}
		}
		for _, g := range q.Authorization.Grants {
			if g.Module == "databases" {
				if g.Scope == "all" {
					parts = append(parts, "kind='database'")
				} else {
					for _, id := range g.Resources {
						parts = append(parts, "(kind='database' AND json_extract(body,'$.resource_id')=?)")
						args = append(args, id)
					}
				}
			}
		}
		if len(parts) == 0 {
			return OperationList{Items: []Operation{}}, nil
		}
		query += " AND (" + strings.Join(parts, " OR ") + ")"
	}
	if q.ResourceID != "" {
		query += " AND json_extract(body,'$.resource_id')=?"
		args = append(args, q.ResourceID)
	}
	if q.Key != "" {
		query += " AND request_key=?"
		args = append(args, q.Key)
		if q.Origin != "" && q.Origin != n.ID {
			// 请求键属于写入它的来源，不能跨入口按别人的键检索。
			query += " AND origin=?"
			args = append(args, q.Origin)
		}
		if q.Actor != "" {
			query += " AND json_extract(body,'$.actor')=?"
			args = append(args, q.Actor)
		}
	}
	if q.Pending {
		query += " AND terminal=0"
	}
	if q.State != "" {
		query += " AND json_extract(body,'$.state')=?"
		args = append(args, q.State)
	}
	if q.Before != nil {
		query += " AND (" + operationCreatedOrder + ") < (?,?,?)"
		args = append(args, q.Before.CreatedAt.UTC().Format("2006-01-02T15:04:05"), float64(q.Before.CreatedAt.Nanosecond())/1e9, q.Before.ID)
	}
	query += " ORDER BY " + operationCreatedOrderDesc + " LIMIT ?"
	args = append(args, q.Limit+1)
	rows, e := n.DB.QueryContext(ctx, query, args...)
	out := OperationList{Items: []Operation{}}
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		var b string
		var op Operation
		if e = rows.Scan(&b); e != nil {
			return out, e
		}
		if e = json.Unmarshal([]byte(b), &op); e != nil {
			return out, e
		}
		out.Items = append(out.Items, op)
	}
	if len(out.Items) > q.Limit {
		out.Items = out.Items[:q.Limit]
		last := out.Items[len(out.Items)-1]
		out.Next = &OperationPosition{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return out, rows.Err()
}
func (n *Node) ListOperations(ctx context.Context, target string, q ListQuery) (OperationList, error) {
	if target != "" {
		shared := n.sharedActive()
		if q.Authorization != nil || shared {
			member, err := n.Member(ctx, target)
			if q.Authorization != nil {
				if err != nil {
					return OperationList{}, err
				}
				clusters, err := n.DatabaseClusters(ctx)
				if err != nil {
					return OperationList{}, err
				}
				if !operationTargetAllowed(*q.Authorization, member, clusters) {
					return OperationList{}, fault("forbidden", "节点超出操作授权范围")
				}
			}
			if shared && err == nil {
				sources := []operationSource{{member: member, query: q}}
				if err = n.readSharedOperationPages(ctx, sources); err == nil && sources[0].err == nil {
					page := n.mergeLocalOperationPage(ctx, sources[0])
					if err = n.verifyOperationPage(page, member); err == nil {
						return page, nil
					}
				}
			}
		}
		return n.operationPageFromPeer(ctx, target, q, true)
	}

	d, err := n.Directory(ctx)
	if err != nil {
		return OperationList{Items: []Operation{}, Unavailable: []string{}}, err
	}
	if q.Limit < 1 || q.Limit > 100 {
		q.Limit = 50
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	revoked := map[string]bool{}
	for _, r := range d.Revocations {
		revoked[r.ID] = true
	}
	var sources []operationSource
	for _, member := range d.Members {
		if revoked[member.ID] || q.Authorization != nil && !operationTargetAllowed(*q.Authorization, member, d.Databases) {
			continue
		}
		local := q
		if position, ok := q.Positions[member.ID]; ok {
			local.Before = &position
		}
		local.Positions = nil
		sources = append(sources, operationSource{member: member, query: local})
	}
	var missing []int
	if n.sharedActive() && n.readSharedOperationPages(ctx, sources) == nil {
		for i := range sources {
			if sources[i].err != nil {
				missing = append(missing, i)
			} else {
				sources[i].page = n.mergeLocalOperationPage(ctx, sources[i])
			}
		}
	} else {
		for i := range sources {
			missing = append(missing, i)
		}
	}
	n.readOperationPeerPages(ctx, sources, missing, true)

	for {
		out, invalid := n.mergeOperationPage(sources, q)
		if len(invalid) != 0 {
			n.readOperationPeerPages(ctx, sources, invalid, false)
			continue
		}
		if len(out.Items) == 0 && len(out.Unavailable) > 0 {
			return out, fault("dependency_unavailable", "操作所属节点暂不可用")
		}
		return out, nil
	}
}

func (n *Node) mergeLocalOperationPage(ctx context.Context, source operationSource) OperationList {
	if source.member.ID == n.ID {
		if local, err := n.localOperations(ctx, source.query); err == nil {
			return mergeOperationLists(local, source.page, source.query.Limit)
		}
	}
	return source.page
}

func (n *Node) operationPageFromPeer(ctx context.Context, target string, q ListQuery, allowArchive bool) (OperationList, error) {
	var out OperationList
	err := n.Call(ctx, target, "operation.list", q, &out)
	if err != nil && target != n.ID && q.Authorization == nil && allowArchive {
		return n.archivedOperations(ctx, target, q)
	}
	return out, err
}

func (n *Node) readOperationPeerPages(ctx context.Context, sources []operationSource, indexes []int, allowArchive bool) {
	slots := make(chan struct{}, 8)
	var workers sync.WaitGroup
	for _, index := range indexes {
		source := &sources[index]
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			source.page, source.err = OperationList{}, ctx.Err()
			continue
		}
		workers.Go(func() {
			defer func() { <-slots }()
			source.page, source.err = n.operationPageFromPeer(ctx, source.member.ID, source.query, allowArchive)
		})
	}
	workers.Wait()
}

func (n *Node) mergeOperationPage(sources []operationSource, q ListQuery) (OperationList, []int) {
	type candidate struct {
		op     Operation
		source int
	}
	var candidates []candidate
	out := OperationList{Items: []Operation{}, Unavailable: []string{}}
	more := false
	for i, source := range sources {
		if source.err != nil {
			out.Unavailable = append(out.Unavailable, source.member.ID)
			continue
		}
		more = more || source.page.Next != nil
		for _, op := range source.page.Items {
			candidates = append(candidates, candidate{op, i})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return operationBefore(candidates[i].op, candidates[j].op) })
	if len(candidates) > q.Limit {
		candidates = candidates[:q.Limit]
		more = true
	}
	var invalid []int
	for _, candidate := range candidates {
		source := &sources[candidate.source]
		if source.err != nil {
			continue
		}
		if err := n.verifyArchivedOperation(source.page, source.member, candidate.op.ID); err != nil {
			source.err = err
			invalid = append(invalid, candidate.source)
			continue
		}
		out.Items = append(out.Items, candidate.op)
	}
	if more || len(out.Unavailable) > 0 {
		out.NextPositions = make(map[string]OperationPosition, len(q.Positions))
		for id, cursor := range q.Positions {
			out.NextPositions[id] = cursor
		}
		for _, op := range out.Items {
			out.NextPositions[op.NodeID] = OperationPosition{CreatedAt: op.CreatedAt, ID: op.ID}
		}
	}
	return out, invalid
}

func operationError(e error) error {
	var f *firewall.Fault
	if errors.As(e, &f) {
		return &Fault{f.Code, f.Message}
	}
	return e
}

// logDenied 记录一次拒绝：只记来源、目标、方法与原因，
// 不记请求体、令牌或凭据。
func (n *Node) logDenied(origin, method, reason string) {
	if n.Log == nil {
		return
	}
	n.Log("远端请求被拒绝：来源=%s 目标=%s 方法=%s 原因=%s", origin, n.ID, method, reason)
}

// authorize 判定某个已认证来源能否执行某个方法。
// 本节点自身的本地调用不受来源授权限制。
func (n *Node) authorize(origin, method string) bool {
	if origin == n.ID {
		return true
	}
	return n.Capabilities.Allowed(origin, method)
}

var (
	errAdvanceDenied  = fault("forbidden", "来源节点无权推进此操作")
	errAdvanceRequest = fault("invalid_request", "操作推进请求无效")
)

func (n *Node) dispatchAdvance(ctx context.Context, origin, method string, body json.RawMessage) (any, error) {
	var request operationDecisionRequest
	var value any
	switch method {
	case "operation.get", "operation.cancel":
		value = &request.Decision.ID
	case "operation.confirm", "operation.recover", "operation.resolve":
		value = &request.Decision
	case "api.operation.decision":
		value = &request
	default:
		return nil, errAdvanceRequest
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(value) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errAdvanceRequest
	}
	id := request.Decision.ID
	owner := operationOwner(id)
	if owner == "" || !operations.ValidID(id) {
		return nil, errAdvanceDenied
	}
	if method == "api.operation.decision" {
		switch request.Method {
		case "operation.cancel", "operation.confirm", "operation.recover", "operation.resolve":
		default:
			return nil, errAdvanceRequest
		}
		// 回执归属取自已认证来源。
		request.Write.Origin = origin
		return n.apiOperationDecision(ctx, request)
	}
	if owner != n.ID {
		return nil, errAdvanceDenied
	}
	op, err := n.operation(ctx, id)
	if err != nil {
		if origin == n.ID || errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return nil, errAdvanceDenied
	}
	if (op.CoordinatorEpoch > 0 && method != "operation.get") || !n.authorizeAdvance(origin, op) {
		return nil, errAdvanceDenied
	}
	switch method {
	case "operation.get":
		return op, nil
	case "operation.cancel":
		if op.Subject == "task_run" {
			return n.cancelTask(ctx, id)
		}
		return n.cancelQueued(ctx, id)
	default:
		return n.decide(ctx, method, request.Decision)
	}
}

func (n *Node) authorizeAdvance(origin string, op Operation) bool {
	if origin == n.ID {
		return true
	}
	access, known := Access(op.Subject)
	return known && access.Capability != "" && n.Capabilities.Allowed(origin, op.Subject)
}

// authorizeSubmit 按载荷里的内层动作品种判定提交权限。
// 解析不出品种时一律拒绝。
func (n *Node) authorizeSubmit(ctx context.Context, origin string, body json.RawMessage) bool {
	if origin == n.ID {
		return true
	}
	var request struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(body, &request); err != nil || request.Kind == "" {
		return false
	}
	return n.Capabilities.Allowed(origin, request.Kind)
}

// databaseResourceKey 返回数据库资源的对账键（Galera 集群身份 + 库名）。
//
// 载荷是加密存放的，所以受理时就算好明文键并存进 resource_key 列。
// 建库与删库共用同一个键：删除在途时也占用资源，删除成功后才释放。
func databaseResourceKey(kind string, payload json.RawMessage) string {
	if kind != "database" {
		return ""
	}
	var submission struct {
		Change struct {
			Cluster  string `json:"cluster_id"`
			Kind     string `json:"kind"`
			Database string `json:"database"`
		} `json:"change"`
		Cluster struct {
			ClusterID string `json:"cluster_id"`
		} `json:"cluster"`
	}
	if json.Unmarshal(payload, &submission) != nil {
		return ""
	}
	return databaseChangeResourceKey(submission.Change.Kind, submission.Cluster.ClusterID, submission.Change.Cluster, submission.Change.Database)
}

func databaseChangeResourceKey(kind, cluster, id, database string) string {
	// Galera 集群身份才是跨节点稳定的资源标识，管理记录的 ID 不作键。
	if cluster == "" {
		cluster = id
	}
	if kind == "configure_proxy_routes" {
		return cluster + "\x1f\x1fproxy-routing"
	}
	if (kind == "create_database" || kind == "delete_database") && database != "" {
		return cluster + "\x1f" + database
	}
	return ""
}

// databaseChangeKind 取出数据库变更的动作名；非数据库载荷返回空串。
func databaseChangeKind(payload json.RawMessage) string {
	var submission struct {
		Change struct {
			Kind string `json:"kind"`
		} `json:"change"`
	}
	if json.Unmarshal(payload, &submission) != nil {
		return ""
	}
	return submission.Change.Kind
}

// databaseResourceInFlight 报告同一资源是否有未结束的操作。
// 建库与删库都受此约束：同一时刻只允许一个动作推进这个库。
func databaseResourceInFlight(ctx context.Context, tx *sql.Tx, key string) (bool, error) {
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM queue WHERE resource_key=? AND terminal=0", key).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// databaseResourceExists 报告同一资源最近一次成功的动作是否仍是建库。
// 建库成功后被成功删除的，允许重建。
func databaseResourceExists(ctx context.Context, tx *sql.Tx, key string) (bool, error) {
	var latest string
	err := tx.QueryRowContext(ctx, `SELECT json_extract(body,'$.action') FROM queue
		WHERE resource_key=? AND terminal=1 AND json_extract(body,'$.state')='succeeded'
		  AND json_extract(body,'$.action') IN ('create_database','delete_database')
		ORDER BY seq DESC LIMIT 1`, key).Scan(&latest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return latest == "create_database", nil
}
