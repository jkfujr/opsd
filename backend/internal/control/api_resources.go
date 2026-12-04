package control

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jkfujr/opsd/internal/account"
	"github.com/jkfujr/opsd/internal/cluster"
	"github.com/jkfujr/opsd/internal/httpapi"
	"github.com/jkfujr/opsd/internal/protocol"
	"github.com/jkfujr/opsd/internal/requeststate"
)

type registrationInput struct {
	Operation string          `json:"operation"`
	Target    string          `json:"target"`
	IfMatch   string          `json:"if_match,omitempty"`
	Body      json.RawMessage `json:"body"`
	Repeat    string          `json:"repeat_operation_id,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Password  string          `json:"password,omitempty"`
}

func stage2Target(r *http.Request, operation string) string {
	switch operation {
	case "renameNode", "changeNodeSettings":
		return r.PathValue("node_id")
	case "changeDatabase":
		if stage2DatabaseChange(apiRequestOf(r.Context()).body) {
			return r.PathValue("id")
		}
	}
	return ""
}

func stage2DatabaseChange(raw []byte) bool {
	var change struct {
		Kind string `json:"kind"`
	}
	return json.Unmarshal(raw, &change) == nil && change.Kind == "create_database"
}

func (s *Server) stage2Authorize(r *http.Request, kind, target, level string) error {
	if target == "" || len(target) > 128 {
		return &cluster.Fault{Code: "invalid_request", Message: "目标无效"}
	}
	module, region := "nodes", ""
	switch kind {
	case "renameNode", "changeNodeSettings":
		member, err := s.node.Member(r.Context(), target)
		if err != nil {
			return err
		}
		if s.node.Revoked(r.Context(), target) {
			return &cluster.Fault{Code: "forbidden", Message: "目标节点已撤销"}
		}
		region = member.Region
	case "changeDatabase":
		module = "databases"
	default:
		return &cluster.Fault{Code: "invalid_request", Message: "操作不支持原键恢复"}
	}
	if kind == "changeNodeSettings" && access(r.Context()) != nil {
		return &cluster.Fault{Code: "forbidden", Message: "节点配置需要管理员会话"}
	}
	if a := access(r.Context()); a != nil && !a.Token.Allows(module, level, target, region) {
		return &cluster.Fault{Code: "forbidden", Message: "请求超出当前授权范围"}
	}
	return nil
}

func (s *Server) reauthenticateRepeat(w http.ResponseWriter, r *http.Request, password string) bool {
	session := current(r).session
	if session.Id == "" || password == "" || len(password) > 1024 {
		s.fail(w, r, 403, "forbidden", "重复执行须使用管理员会话重新认证")
		return false
	}
	ip := remoteIP(r)
	s.mu.Lock()
	cutoff := s.now().Add(-time.Minute)
	failures := s.failures[ip][:0]
	for _, failure := range s.failures[ip] {
		if failure.After(cutoff) {
			failures = append(failures, failure)
		}
	}
	s.failures[ip] = failures
	blocked := len(failures)+s.inFlight[ip] >= 5
	if !blocked {
		select {
		case s.passwordSlots <- struct{}{}:
		default:
			blocked = true
		}
	}
	if blocked {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "60")
		s.fail(w, r, 429, "rate_limited", "请稍后再认证")
		return false
	}
	s.inFlight[ip]++
	s.mu.Unlock()
	var hash string
	err := s.db.QueryRowContext(r.Context(), "SELECT password_hash FROM account WHERE id=1 AND username=?", session.Username).Scan(&hash)
	valid := err == nil && account.Verify(hash, password)
	s.mu.Lock()
	s.inFlight[ip]--
	if s.inFlight[ip] == 0 {
		delete(s.inFlight, ip)
	}
	if !valid {
		s.failures[ip] = append(s.failures[ip], s.now())
	}
	<-s.passwordSlots
	s.mu.Unlock()
	if !valid {
		s.fail(w, r, 403, "forbidden", "重新认证失败")
	}
	return valid
}

func (s *Server) RegisterRequest(w http.ResponseWriter, r *http.Request, _ httpapi.RegisterRequestParams) {
	if s.recovery == nil {
		write(w, 200, httpapi.RequestRegistration{Enabled: false})
		return
	}
	var input registrationInput
	if !s.body(w, r, &input) {
		return
	}
	if input.Operation == "changeDatabase" && !stage2DatabaseChange(input.Body) {
		s.fail(w, r, 422, "invalid_request", "此数据库操作未启用原键登记")
		return
	}
	if err := s.stage2Authorize(r, input.Operation, input.Target, "manage"); err != nil {
		s.operationError(w, r, err)
		return
	}
	digest, intent, err := s.stage2Digests(input.Operation, input.Target, input.IfMatch, input.Body)
	if err != nil {
		s.operationError(w, r, err)
		return
	}
	claim := cluster.RequestClaim{Actor: actor(r), Kind: input.Operation, Target: input.Target, Key: r.Header.Get("Idempotency-Key"), Digest: digest, Intent: intent}
	if input.Repeat != "" {
		reason := strings.TrimSpace(input.Reason)
		if access(r.Context()) != nil || input.Operation == "changeDatabase" || input.IfMatch == "" || reason == "" || len(reason) > 256 {
			s.fail(w, r, 403, "forbidden", "此请求不符合重复执行要求")
			return
		}
		if !s.reauthenticateRepeat(w, r, input.Password) {
			return
		}
		claim.Repeat, claim.Reason, claim.Session = input.Repeat, reason, current(r).session.Id
		if err := s.recovery.CheckRepeat(r.Context(), claim); err != nil {
			s.stage2Error(w, r, err)
			return
		}
	}
	credential, expiry, err := s.recovery.Register(r.Context(), claim)
	if err != nil {
		s.stage2Error(w, r, err)
		return
	}
	out := httpapi.RequestRegistration{Enabled: true, ExpiresAt: &expiry}
	if access(r.Context()) != nil {
		out.Credential = &credential
	}
	write(w, 200, out)
}

func (s *Server) ListRequestRegistrations(w http.ResponseWriter, r *http.Request) {
	out := httpapi.RequestRegistrationList{Enabled: s.recovery != nil, Items: []httpapi.PendingRegistration{}}
	if s.recovery == nil {
		write(w, 200, out)
		return
	}
	claims, err := s.recovery.Pending(r.Context(), actor(r))
	if err != nil {
		s.stage2Error(w, r, err)
		return
	}
	for _, claim := range claims {
		if s.stage2Authorize(r, claim.Kind, claim.Target, "read") != nil {
			continue
		}
		out.Items = append(out.Items, httpapi.PendingRegistration{Key: claim.Key, Target: claim.Target, Operation: httpapi.PendingRegistrationOperation(claim.Kind), CreatedAt: claim.CreatedAt, ExpiresAt: claim.ExpiresAt()})
	}
	write(w, 200, out)
}

func (s *Server) AcknowledgeRequestRegistration(w http.ResponseWriter, r *http.Request, key string, _ httpapi.AcknowledgeRequestRegistrationParams) {
	if s.recovery == nil {
		s.fail(w, r, 503, "dependency_unavailable", "此入口未启用请求恢复")
		return
	}
	claim, err := s.recovery.Lookup(r.Context(), actor(r), key, "", true)
	if err == nil {
		err = s.stage2Authorize(r, claim.Kind, claim.Target, "read")
	}
	if err == nil {
		err = s.recovery.MarkChecked(r.Context(), claim)
	}
	if err != nil {
		s.stage2Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) stage2Write(w http.ResponseWriter, r *http.Request, kind string) (*http.Request, bool) {
	key := r.Header.Get("Idempotency-Key")
	target := stage2Target(r, kind)
	if err := s.stage2Authorize(r, kind, target, "manage"); err != nil {
		s.operationError(w, r, err)
		return r, true
	}
	browser, credential := access(r.Context()) == nil, r.Header.Values("Idempotency-Credential")
	if len(credential) > 1 || !browser && len(credential) != 1 {
		s.fail(w, r, 428, "precondition_required", "请先登记原请求凭证")
		return r, true
	}
	claim, err := s.recovery.Lookup(r.Context(), actor(r), key, r.Header.Get("Idempotency-Credential"), browser)
	if errors.Is(err, sql.ErrNoRows) {
		s.fail(w, r, 428, "precondition_required", "请先登记原请求凭证")
		return r, true
	}
	if err != nil {
		s.stage2Error(w, r, err)
		return r, true
	}
	digest, _, err := s.stage2Digests(kind, target, r.Header.Get("If-Match"), apiRequestOf(r.Context()).body)
	if err != nil {
		s.operationError(w, r, err)
		return r, true
	}
	if claim.Kind != kind || claim.Target != target || claim.Digest != digest {
		s.fail(w, r, 409, "conflict", "同一请求键不能用于不同参数")
		return r, true
	}
	ctx, prior, err := s.recovery.PrepareWrite(r.Context(), claim, current(r).session.Id)
	if err != nil {
		s.stage2Error(w, r, err)
		return r, true
	}
	if prior != nil {
		w.Header().Set("Location", httpapi.APIBasePath+"/operations/"+prior.ID)
		write(w, 202, prior)
		return r, true
	}
	return r.WithContext(ctx), false
}

func (s *Server) stage2Error(w http.ResponseWriter, r *http.Request, err error) {
	var duplicate *cluster.DuplicateRequest
	var event *cluster.Fault
	if errors.As(err, &duplicate) {
		outcome := httpapi.ProblemOutcomeNotAccepted
		p := newProblem(r, 409, "duplicate_intent", duplicate.Error())
		p.Outcome = &outcome
		if id := duplicate.Operation.ID; id != "" {
			url := httpapi.APIBasePath + "/operations/" + id
			p.OperationId, p.ResourceUrl = &id, &url
		}
		writeProblem(w, p)
		return
	}
	if errors.As(err, &event) {
		switch event.Code {
		case "intent_unresolved", "repeat_confirmation_expired":
			s.fail(w, r, 409, event.Code, event.Message)
			return
		case "outcome_unknown":
			w.Header().Set("Idempotency-Key", r.Header.Get("Idempotency-Key"))
		}
	}
	s.operationError(w, r, err)
}

func (s *Server) GetNodeStatus(w http.ResponseWriter, r *http.Request, id string) {
	value, e := s.findNode(r.Context(), id)
	if e == nil && value.Connected {
		var status cluster.SharedStatus
		if err := s.node.Call(r.Context(), id, "shared.status", nil, &status); err == nil {
			converted := convertHTTP[httpapi.SharedStorageStatus](status)
			value.SharedProxy = &converted
		}
		var capabilities struct {
			AuthorizationVersion int `json:"authorization_version"`
		}
		if err := s.node.Call(r.Context(), id, "api.capabilities", nil, &capabilities); err == nil {
			value.ApiAuthorizationVersion = &capabilities.AuthorizationVersion
		}
	}
	s.result(w, r, 200, value, e)
}
func (s *Server) GetFirewallStatus(w http.ResponseWriter, r *http.Request, id string) {
	var value protocol.ManagedFirewallState
	e := s.node.Call(r.Context(), id, "firewall.config.read", nil, &value)
	s.resultError(w, r, 200, convertHTTP[httpapi.ManagedFirewallState](value), e)
}
func (s *Server) FirewallAction(w http.ResponseWriter, r *http.Request, id string, _ httpapi.FirewallActionParams) {
	var input httpapi.FirewallAction
	if !s.body(w, r, &input) {
		return
	}
	switch input.Action {
	case "install":
		if input.Backend == nil {
			s.fail(w, r, 422, "validation_failed", "请选择防火墙后端")
			return
		}
		enable := input.Enable != nil && *input.Enable
		if enable && *input.Backend != "nftables" {
			s.fail(w, r, 422, "validation_failed", "此后端需要在节点上启用")
			return
		}
		revision := uint64(input.ExpectedRevision)
		s.submit(w, r, id, "component", protocol.ComponentAction{Component: "firewall", Action: "install", Backend: protocol.Backend(*input.Backend), ExpectedRevision: &revision, Enable: enable}, r.Header.Get("Idempotency-Key"), "")
	case "sync":
		if input.ExpectedRevision < 1 {
			s.fail(w, r, 422, "validation_failed", "缺少配置版本")
			return
		}
		s.writeFirewallConfig(w, r, id, cluster.FirewallWrite{ExpectedRevision: uint64(input.ExpectedRevision), Key: r.Header.Get("Idempotency-Key")})
	case "adopt_current":
		if input.Fingerprint == nil || len(*input.Fingerprint) != 64 || input.ExpectedRevision < 1 {
			s.fail(w, r, 422, "invalid_request", "请先读取当前防火墙配置")
			return
		}
		s.writeFirewallConfig(w, r, id, cluster.FirewallWrite{ExpectedRevision: uint64(input.ExpectedRevision), AdoptFingerprint: *input.Fingerprint, Key: r.Header.Get("Idempotency-Key")})
	}
}

func (s *Server) PreviewFirewallAdoption(w http.ResponseWriter, r *http.Request, id string) {
	var preview cluster.FirewallAdoption
	err := s.node.Call(r.Context(), id, "firewall.config.preview_adoption", nil, &preview)
	s.resultError(w, r, 200, convertHTTP[httpapi.FirewallAdoption](preview), err)
}
func (s *Server) DecideOperation(w http.ResponseWriter, r *http.Request, id string, _ httpapi.DecideOperationParams) {
	var input httpapi.OperationAction
	if !s.body(w, r, &input) {
		return
	}
	var op cluster.Operation
	var e error
	if input.Action == "cancel" {
		op, e = s.node.CallOperationDecision(r.Context(), id, "operation.cancel", cluster.OperationDecision{ID: id, ExpectedRevision: uint64(input.ExpectedRevision)}, s.writeIdentity(r))
	} else {
		decision := cluster.OperationDecision{ID: id, ExpectedRevision: uint64(input.ExpectedRevision)}
		if input.AcceptCurrent != nil {
			decision.AcceptCurrent = *input.AcceptCurrent
		}
		op, e = s.node.CallOperationDecision(r.Context(), id, "operation."+string(input.Action), decision, s.writeIdentity(r))
	}
	s.resultError(w, r, 200, convertHTTP[httpapi.Operation](op), e)
}
func (s *Server) GetDatabaseDefinition(w http.ResponseWriter, r *http.Request, id string) {
	c, e := s.node.DatabaseCluster(r.Context(), id)
	if e == nil {
		e = s.node.Call(r.Context(), c.Coordinator, "database.cluster.get", cluster.DatabaseRPC{ResourceID: id}, &c)
	}
	if e == nil {
		s.setETag(w, r, c.Revision)
	}
	s.resultError(w, r, 200, convertHTTP[httpapi.ManagedDatabaseCluster](c), e)
}
func (s *Server) GetDatabaseInstance(w http.ResponseWriter, r *http.Request, node, id string) {
	var item cluster.DatabaseInstance
	e := s.node.Call(r.Context(), node, "database.instance.get", cluster.DatabaseRPC{InstanceID: id}, &item)
	if e == nil {
		s.setETag(w, r, item.Revision)
	}
	s.resultError(w, r, 200, convertHTTP[httpapi.DatabaseInstance](item), e)
}
func (s *Server) GetScheduledTask(w http.ResponseWriter, r *http.Request, node, id string) {
	var item cluster.ScheduledTask
	e := s.node.Call(r.Context(), node, "task.get", id, &item)
	s.resultError(w, r, 200, convertHTTP[httpapi.ScheduledTaskMetadata](item), e)
}
func (s *Server) GetScheduledTaskDefinition(w http.ResponseWriter, r *http.Request, node, id string) {
	var item cluster.ScheduledTask
	e := s.node.Call(r.Context(), node, "task.get", id, &item)
	if e == nil {
		s.setETag(w, r, item.Revision)
	}
	s.resultError(w, r, 200, convertHTTP[httpapi.ScheduledTaskDefinition](item), e)
}
func (s *Server) GetComposeProject(w http.ResponseWriter, r *http.Request, node, engine, id string) {
	var projects []protocol.ComposeProject
	e := s.node.Call(r.Context(), node, "compose.list", nil, &projects)
	if e != nil {
		s.operationError(w, r, e)
		return
	}
	for _, project := range projects {
		if project.ID == id && project.EngineID == engine {
			item := convertHTTP[httpapi.ComposeProjectItem](project)
			item.NodeId = node
			write(w, 200, item)
			return
		}
	}
	s.fail(w, r, 404, "not_found", "Compose 项目不存在")
}
func (s *Server) GetThemeInstallation(w http.ResponseWriter, r *http.Request, id string) {
	if !s.themeReady(w, r) {
		return
	}
	list, e := s.themes.List(r.Context())
	if e != nil {
		s.themeError(w, r, e)
		return
	}
	for _, item := range list.Items {
		if item.InstallationID == id {
			s.setETag(w, r, uint64(item.InstalledAt.Unix()))
			write(w, 200, convertHTTP[httpapi.ThemeInstallation](item))
			return
		}
	}
	s.fail(w, r, 404, "not_found", "主题版本不存在")
}
func (s *Server) GetThemeSelection(w http.ResponseWriter, r *http.Request) {
	var id sql.NullString
	var revision uint64
	if e := s.db.QueryRowContext(r.Context(), "SELECT installation_id,revision FROM console_theme_selection WHERE id=1").Scan(&id, &revision); e != nil {
		s.operationError(w, r, e)
		return
	}
	selection := "builtin"
	if id.Valid {
		selection = id.String
	}
	effective := "builtin"
	if s.themes != nil {
		list, e := s.themes.List(r.Context())
		if e != nil {
			s.themeError(w, r, e)
			return
		}
		if list.EffectiveInstallationID != "" {
			effective = list.EffectiveInstallationID
		}
	}
	s.setETag(w, r, revision)
	write(w, 200, httpapi.ThemeSelectionState{InstallationId: selection, EffectiveInstallationId: effective, Revision: int64(revision), BuiltinUrl: "/__opsd/builtin/"})
}

// writeIdentity 组装这次写入的幂等身份。
//
// Origin 必须填**已认证来源**：本地入口就是本节点 ID。回执按
// (origin, actor, key) 归属，缺了它查询与保存会落到不同桶——
// 查不到自己的回执，还可能命中迁移前来源为空的旧行。
func (s *Server) writeIdentity(r *http.Request) *requeststate.Write {
	return &requeststate.Write{Origin: s.node.ID, Actor: actor(r), Key: r.Header.Get("Idempotency-Key"), Digest: requestFingerprint(r)}
}
func (s *Server) GetRequestReceipt(w http.ResponseWriter, r *http.Request, key string, p httpapi.GetRequestReceiptParams) {
	var value cluster.RequestReceipt
	var e error
	portable := p.Recovery != nil && *p.Recovery || p.IdempotencyCredential != nil
	if portable {
		if s.recovery == nil {
			s.fail(w, r, 503, "dependency_unavailable", "此入口未启用请求恢复")
			return
		}
		claim, err := s.recovery.Lookup(r.Context(), actor(r), key, r.Header.Get("Idempotency-Credential"), access(r.Context()) == nil)
		if err != nil {
			s.stage2Error(w, r, err)
			return
		}
		if claim.Target != p.NodeId {
			s.fail(w, r, 403, "forbidden", "原请求目标不匹配")
			return
		}
		if err = s.stage2Authorize(r, claim.Kind, claim.Target, "read"); err != nil {
			s.operationError(w, r, err)
			return
		}
		value, e = s.recovery.Receipt(r.Context(), claim)
	} else {
		value, e = s.node.RequestReceipt(r.Context(), p.NodeId, requeststate.Write{Actor: actor(r), Key: key})
	}
	if e != nil {
		s.operationError(w, r, e)
		return
	}
	if a := access(r.Context()); a != nil && !portable {
		module := ""
		node := p.NodeId
		if value.Operation != nil {
			module = operationModule(*value.Operation)
			if module == "databases" {
				node = value.Operation.ResourceID
			}
		}
		region := ""
		if module != "databases" {
			member, err := s.node.Member(r.Context(), p.NodeId)
			if err != nil {
				s.operationError(w, r, err)
				return
			}
			region = member.Region
		}
		if module == "" || !a.Token.Allows(module, "read", node, region) {
			s.fail(w, r, 403, "forbidden", "请求超出当前授权范围")
			return
		}
	}
	out := httpapi.RequestReceipt{Key: key, Owner: value.Owner, Actor: value.Actor, State: httpapi.RequestReceiptState(value.State), CreatedAt: value.CreatedAt}
	if value.OperationID != "" {
		out.OperationId = &value.OperationID
	}
	if url := receiptResourceURL(value); url != "" {
		out.ResourceUrl = &url
	}
	if value.Secret {
		available := false
		out.SecretAvailable = &available
		missing := true
		out.SecretUnavailable = &missing
	}
	write(w, 200, out)
}
func receiptResourceURL(value cluster.RequestReceipt) string {
	if value.OperationID != "" {
		return httpapi.APIBasePath + "/operations/" + value.OperationID
	}
	switch value.Kind {
	case "storage_target", "storage_check", "storage_probe":
		return httpapi.APIBasePath + "/storage/targets/" + value.ResourceID
	case "api-token":
		return httpapi.APIBasePath + "/nodes/" + value.Owner + "/api-tokens/" + value.ResourceID
	case "theme":
		return httpapi.APIBasePath + "/console/theme-installations/" + value.ResourceID
	case "enrollment":
		return httpapi.APIBasePath + "/enrollment-tokens/" + value.ResourceID
	case "database":
		return httpapi.APIBasePath + "/database-clusters/" + value.ResourceID
	case "consoles":
		return httpapi.APIBasePath + "/shared-storage/consoles"
	}
	return ""
}
