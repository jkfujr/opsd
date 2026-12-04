package cluster

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jkfujr/opsd/internal/protocol"
	"github.com/jkfujr/opsd/internal/requeststate"
	"github.com/jkfujr/opsd/internal/sharedsql"
)

type RequestRecovery struct {
	node *Node
	box  cipher.AEAD
	key  []byte
}

type RequestClaim struct {
	Cluster, Actor, Origin, Key, Kind, Target, Digest, Intent string
	Repeat, Reason, Session                                   string
	CreatedAt                                                 time.Time
	OperationID                                               string `json:"-"`
	replaces, replacesKey                                     string
}

type DuplicateRequest struct {
	Operation Operation
}

func (e *DuplicateRequest) Error() string { return "相同操作已有记录" }

func (n *Node) NewRequestRecovery(encryption, digest []byte) (*RequestRecovery, error) {
	if len(encryption) != 32 || len(digest) != 32 || subtle.ConstantTimeCompare(encryption, digest) == 1 {
		return nil, errors.New("请求恢复需要两枚不同的 32 字节密钥")
	}
	block, err := aes.NewCipher(encryption)
	if err != nil {
		return nil, err
	}
	box, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &RequestRecovery{node: n, box: box, key: append([]byte(nil), digest...)}, nil
}

func (r *RequestRecovery) Digest(purpose string, body []byte) string {
	mac := hmac.New(sha256.New, r.key)
	mac.Write([]byte(purpose + "\x00"))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

var credentialDomain = []byte("opsd/shared-request/v1")

func (r *RequestRecovery) decode(raw []byte, actor, key string) (RequestClaim, error) {
	var claim RequestClaim
	denied := fault("forbidden", "原请求凭证无效")
	size := r.box.NonceSize()
	if len(raw) < size || len(raw) > 4096 {
		return claim, denied
	}
	data, err := r.box.Open(nil, raw[:size], raw[size:], credentialDomain)
	if err != nil || json.Unmarshal(data, &claim) != nil || claim.Actor != actor || claim.Key != key || claim.Cluster != r.node.cluster {
		return RequestClaim{}, denied
	}
	return claim, nil
}

func (r *RequestRecovery) store(ctx context.Context) (*sharedsql.Store, error) {
	if !r.node.sharedActive() {
		return nil, sharedFault(sharedsql.ErrUnavailable)
	}
	store, err := r.node.sharedStore(ctx)
	return store, sharedFault(err)
}

func (r *RequestRecovery) Register(ctx context.Context, claim RequestClaim) (string, time.Time, error) {
	store, err := r.store(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	claim.Cluster, claim.Origin, claim.CreatedAt = r.node.cluster, r.node.ID, r.node.Now().UTC().Truncate(time.Microsecond)
	if _, e := store.RequestRegistration(ctx, claim.Actor, claim.Key); errors.Is(e, sql.ErrNoRows) && claim.Kind != "changeDatabase" {
		// 旧入口留下的队列键仍由目标按原身份和原摘要核对。
		var prior RequestReceipt
		err = r.node.Call(ctx, claim.Target, "api.request", requeststate.Write{Actor: claim.Actor, Key: claim.Key, Digest: claim.Digest}, &prior)
		if err != nil && !missingRequest(err) {
			return "", time.Time{}, err
		}
	} else if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return "", time.Time{}, sharedFault(e)
	}
	body, err := json.Marshal(claim)
	if err != nil {
		return "", time.Time{}, err
	}
	nonce := make([]byte, r.box.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", time.Time{}, err
	}
	raw := r.box.Seal(nonce, nonce, body, credentialDomain)
	repeat := ""
	if claim.Repeat != "" {
		repeat = claim.Intent
	}
	entry, err := store.RegisterRequest(ctx, r.node.ID, sharedsql.Receipt{Actor: claim.Actor, Key: claim.Key, Digest: claim.Digest, Kind: claim.Kind, ResourceID: claim.Target, Result: raw, CreatedAt: claim.CreatedAt}, repeat)
	if err != nil {
		return "", time.Time{}, sharedFault(err)
	}
	prior, err := r.decode(entry.Result, claim.Actor, claim.Key)
	if err != nil {
		return "", time.Time{}, err
	}
	if prior.Repeat != claim.Repeat || prior.Session != claim.Session || prior.Reason != claim.Reason {
		return "", time.Time{}, sharedFault(sharedsql.ErrConflict)
	}
	return base64.RawURLEncoding.EncodeToString(entry.Result), prior.ExpiresAt(), nil
}

func (c RequestClaim) ExpiresAt() time.Time {
	if c.Repeat != "" {
		return c.CreatedAt.Add(time.Minute)
	}
	return c.CreatedAt.Add(sharedsql.RequestCredentialTTL)
}

func (r *RequestRecovery) Lookup(ctx context.Context, actor, key, credential string, browser bool) (RequestClaim, error) {
	store, err := r.store(ctx)
	if err != nil {
		return RequestClaim{}, err
	}
	entry, err := store.RequestRegistration(ctx, actor, key)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RequestClaim{}, err
		}
		return RequestClaim{}, sharedFault(err)
	}
	if !browser || credential != "" {
		raw, err := base64.RawURLEncoding.DecodeString(credential)
		if err != nil || subtle.ConstantTimeCompare(raw, entry.Result) != 1 {
			return RequestClaim{}, fault("forbidden", "原请求凭证无效")
		}
	}
	return r.decode(entry.Result, actor, key)
}

func (r *RequestRecovery) Pending(ctx context.Context, actor string) ([]RequestClaim, error) {
	store, err := r.store(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := store.RequestRegistrations(ctx, actor)
	if err != nil {
		return nil, sharedFault(err)
	}
	var claims []RequestClaim
	for _, entry := range entries {
		claim, err := r.decode(entry.Result, actor, entry.Key)
		if err != nil {
			return nil, err
		}
		claims = append(claims, claim)
	}
	return claims, nil
}

func (r *RequestRecovery) MarkChecked(ctx context.Context, claim RequestClaim) error {
	if receipt, err := r.Receipt(ctx, claim); err != nil {
		return err
	} else if receipt.OperationID == "" {
		return fault("outcome_unknown", "尚未确认原请求结果")
	}
	store, err := r.store(ctx)
	if err != nil {
		return err
	}
	return sharedFault(store.MarkRegistrationChecked(ctx, r.node.ID, claim.Actor, claim.Key))
}

func (r *RequestRecovery) Receipt(ctx context.Context, claim RequestClaim) (RequestReceipt, error) {
	if claim.Kind == "changeDatabase" {
		return r.node.RequestReceipt(context.WithValue(ctx, requestClaimKey{}, claim), claim.Target, requeststate.Write{Actor: claim.Actor, Key: claim.Key})
	}
	// 目标可能仍运行 dev.3，读取既有队列 ID，无需添加 RPC 或冒用原入口签名。
	id := stepID(claim.Target, claim.Origin+"\x00"+claim.Actor+"\x00"+claim.Key)
	op, err := r.node.GetOperation(ctx, id)
	if err != nil {
		return RequestReceipt{}, err
	}
	subject := "config"
	if claim.Kind == "renameNode" {
		subject = "name"
	}
	if op.Actor != claim.Actor || op.Key != claim.Key || op.Origin != claim.Origin || op.NodeID != claim.Target || op.Subject != subject {
		return RequestReceipt{}, fault("forbidden", "原请求结果归属不匹配")
	}
	return RequestReceipt{Key: claim.Key, Owner: claim.Origin, Actor: claim.Actor, Kind: "operation", ResourceID: op.ResourceID, State: "accepted", OperationID: op.ID, CreatedAt: op.CreatedAt, Operation: &op}, nil
}

type requestClaimKey struct{}

func requestClaimFrom(ctx context.Context) RequestClaim {
	claim, _ := ctx.Value(requestClaimKey{}).(RequestClaim)
	return claim
}

func Stage2WriteIdentity(ctx context.Context, actor, digest string) (string, string) {
	if claim := requestClaimFrom(ctx); claim.Key != "" {
		return claim.Actor, claim.Digest
	}
	return actor, digest
}

func (r *RequestRecovery) duplicate(ctx context.Context, store *sharedsql.Store, claim RequestClaim) (Operation, string, error) {
	entry, err := store.RequestIntent(ctx, claim.Actor, claim.Intent)
	if errors.Is(err, sql.ErrNoRows) || err == nil && string(entry.Result) == claim.Key {
		return Operation{}, "", nil
	}
	if err != nil {
		return Operation{}, "", sharedFault(err)
	}
	op, err := r.node.GetOperation(ctx, entry.ResourceID)
	if err != nil {
		if !missingRequest(err) {
			return Operation{}, "", fault("dependency_unavailable", "暂时无法核对相同操作")
		}
		op.ID = entry.ResourceID
		return op, "", &DuplicateRequest{Operation: op}
	}
	if op.ResultPendingSync {
		return Operation{}, "", fault("dependency_unavailable", "暂时无法核对相同操作")
	}
	switch op.State {
	case protocol.Succeeded:
		if claim.Repeat == op.ID || !r.node.Now().Before(op.UpdatedAt.Add(5*time.Minute)) {
			return op, op.ID, nil
		}
	case protocol.Rejected, protocol.Cancelled:
		if claim.Repeat == "" && len(op.Steps) == 0 {
			return op, op.ID, nil
		}
	}
	return op, "", &DuplicateRequest{Operation: op}
}

func (r *RequestRecovery) CheckRepeat(ctx context.Context, claim RequestClaim) error {
	store, err := r.store(ctx)
	if err != nil {
		return err
	}
	op, replaces, err := r.duplicate(ctx, store, claim)
	if err != nil || replaces != claim.Repeat || op.State != protocol.Succeeded {
		return fault("intent_unresolved", "原操作尚未确认成功")
	}
	return nil
}

func (r *RequestRecovery) PrepareWrite(ctx context.Context, claim RequestClaim, session string) (context.Context, *Operation, error) {
	prior, err := r.Receipt(ctx, claim)
	if err == nil && prior.Operation != nil {
		return ctx, prior.Operation, nil
	}
	if err != nil && !missingRequest(err) {
		return ctx, nil, err
	}
	if !r.node.Now().Before(claim.ExpiresAt()) {
		if claim.Repeat != "" {
			return ctx, nil, fault("repeat_confirmation_expired", "重复执行确认已过期")
		}
		return ctx, nil, sharedFault(sharedsql.ErrRequestCredentialExpired)
	}
	if claim.Repeat != "" && (claim.Origin != r.node.ID || session != claim.Session) {
		return ctx, nil, fault("forbidden", "重复确认与当前会话不匹配")
	}
	store, err := r.store(ctx)
	if err != nil {
		return ctx, nil, err
	}
	var priorIntent Operation
	priorIntent, claim.replaces, err = r.duplicate(ctx, store, claim)
	claim.replacesKey = priorIntent.Key
	if err != nil {
		return ctx, nil, err
	}
	if claim.Kind != "changeDatabase" && claim.Origin != r.node.ID {
		return ctx, nil, fault("outcome_unknown", "请在原入口提交，当前入口可核对原请求")
	}
	return context.WithValue(ctx, requestClaimKey{}, claim), nil, nil
}

func (c RequestClaim) claimIntent(ctx context.Context, tx *sharedsql.Tx, id string) error {
	err := tx.ClaimRequestIntent(ctx, c.Actor, c.Intent, c.Key, id, c.replaces, c.Repeat != "")
	if errors.Is(err, sharedsql.ErrConflict) {
		prior, err := tx.RequestIntent(ctx, c.Actor, c.Intent)
		out := &DuplicateRequest{}
		if err == nil {
			out.Operation.ID = prior.ResourceID
		}
		return out
	}
	if errors.Is(err, sharedsql.ErrRequestAlreadyDispatched) {
		return fault("outcome_unknown", "已向目标提交，请查询原请求")
	}
	if errors.Is(err, sharedsql.ErrRequestCredentialExpired) && c.Repeat != "" {
		return fault("repeat_confirmation_expired", "重复执行确认已过期")
	}
	return err
}

func (r *RequestRecovery) SubmitNode(ctx context.Context, target string, input Request) (Operation, error) {
	claim := requestClaimFrom(ctx)
	if claim.Key == "" {
		return r.node.Submit(ctx, target, input)
	}
	config, err := r.node.ReadConfig(ctx, target)
	if err != nil {
		return Operation{}, err
	}
	if config.Cached {
		return Operation{}, fault("dependency_unavailable", "目标节点配置暂无法核对")
	}
	if input.ExpectedRevision == nil || config.Revision != *input.ExpectedRevision {
		return Operation{}, fault("precondition_failed", "目标配置已更新")
	}
	if claim.Repeat != "" {
		switch input.Kind {
		case "name":
			var name string
			if json.Unmarshal(input.Payload, &name) != nil || name == config.Name {
				return Operation{}, fault("invalid_request", "名称未变化")
			}
		case "config":
			var requested Config
			if json.Unmarshal(input.Payload, &requested) != nil {
				return Operation{}, fault("invalid_request", "配置无效")
			}
			config.LastSyncedAt, config.NetworkError = nil, nil
			before, _ := json.Marshal(config)
			after, _ := json.Marshal(requested)
			if hmac.Equal(before, after) {
				return Operation{}, fault("invalid_request", "配置未变化")
			}
		}
	}
	store, err := r.store(ctx)
	if err != nil {
		return Operation{}, err
	}
	claim.OperationID = stepID(target, claim.Origin+"\x00"+claim.Actor+"\x00"+claim.Key)
	err = store.Transact(ctx, r.node.ID, false, func(tx *sharedsql.Tx) error {
		return claim.claimIntent(ctx, tx, claim.OperationID)
	})
	if err != nil {
		return Operation{}, sharedFault(err)
	}
	if claim.Repeat != "" && r.node.Log != nil {
		r.node.Log("重复操作已确认 actor=%s origin=%s original=%s operation=%s target=%s reason=%q", claim.Actor, claim.Origin, claim.Repeat, claim.OperationID, target, claim.Reason)
	}
	op, err := r.node.Submit(ctx, target, input)
	// 一个键只向目标派发一次。只有目标明确拒绝的请求可以释放意图。
	var f *Fault
	if errors.As(err, &f) {
		switch f.Code {
		case "invalid_request", "precondition_failed", "forbidden":
			_ = store.Transact(ctx, r.node.ID, false, func(tx *sharedsql.Tx) error {
				return tx.ReleaseIntent(ctx, claim.Actor, claim.Intent, claim.OperationID, claim.replaces, claim.replacesKey)
			})
		}
	}
	return op, err
}
