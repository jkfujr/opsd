package cluster

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/jkfujr/opsd/internal/protocol"
)

func (n *Node) latestShared(ctx context.Context, owner, kind, object string) (Record, error) {
	s, err := n.sharedStore(ctx)
	if err != nil {
		return Record{}, err
	}
	body, err := s.Latest(ctx, owner, kind, object)
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err = json.Unmarshal(body, &r); err != nil {
		return r, err
	}
	if err = n.verifyStoredRecord(ctx, r); err != nil {
		return r, err
	}
	return r, n.observe(ctx, owner+"~"+kind+"~"+object, r.Sequence)
}
func (n *Node) readSharedHistory(ctx context.Context, targets []string, q HistoryQuery, visit func(string, protocol.Metrics)) []string {
	s, err := n.sharedStore(ctx)
	if err != nil {
		return targets
	}
	failed := map[string]bool{}
	for _, owner := range targets {
		readCtx, finish := s.ObserveRead(ctx)
		rows, e := s.DB.QueryContext(readCtx, "SELECT body FROM shared_records WHERE owner=? AND kind='metrics' AND created_at>=? AND created_at<=? ORDER BY created_at", owner, q.From.UTC(), q.To.UTC())
		if e != nil {
			finish(e)
			failed[owner] = true
			continue
		}
		for rows.Next() {
			var body []byte
			var r Record
			var m protocol.Metrics
			if e = rows.Scan(&body); e != nil {
				break
			}
			if e = json.Unmarshal(body, &r); e != nil {
				break
			}
			if e = n.verifyStoredRecord(ctx, r); e != nil {
				break
			}
			if e = json.Unmarshal(r.Data, &m); e != nil {
				break
			}
			visit(owner, m)
		}
		if e == nil {
			e = rows.Err()
		}
		rows.Close()
		finish(e)
		if e != nil {
			failed[owner] = true
		}
	}
	return historyFailures(failed)
}

type operationSource struct {
	member Member
	query  ListQuery
	page   OperationList
	err    error
}

func (n *Node) archivedSharedOperations(ctx context.Context, owner string, q ListQuery) (OperationList, error) {
	member, err := n.Member(ctx, owner)
	if err != nil {
		return OperationList{}, err
	}
	sources := []operationSource{{member: member, query: q}}
	if err = n.readSharedOperationPages(ctx, sources); err != nil {
		return OperationList{}, err
	}
	source := sources[0]
	if source.err != nil {
		return OperationList{}, source.err
	}
	if err = n.verifyOperationPage(source.page, member); err != nil {
		return OperationList{}, err
	}
	source.page.archived = nil
	return source.page, nil
}

func (n *Node) readSharedOperationPages(ctx context.Context, sources []operationSource) (err error) {
	if len(sources) == 0 {
		return nil
	}
	store, err := n.sharedStore(ctx)
	if err != nil {
		return err
	}
	byOwner := make(map[string]int, len(sources))
	owners := make([]any, 0, len(sources)*2)
	candidates := make([]map[string]Operation, len(sources))
	records := make([]map[string]Record, len(sources))
	for i, source := range sources {
		byOwner[source.member.ID] = i
		owners = append(owners, source.member.ID)
		candidates[i] = map[string]Operation{}
		records[i] = map[string]Record{}
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(owners)), ",")
	owners = append(owners, owners...)
	const flowOwner = "JSON_UNQUOTE(JSON_EXTRACT(CONVERT(f.body USING utf8mb4),'$.operation.node_id'))"
	query := "SELECT r.owner,r.object_id,r.sequence,r.body,NULL,0 FROM shared_records r WHERE r.owner IN (" + placeholders + ") AND r.kind='operation'" +
		" AND NOT EXISTS(SELECT 1 FROM shared_records newer WHERE newer.owner=r.owner AND newer.kind=r.kind AND newer.object_id=r.object_id AND newer.sequence>r.sequence)" +
		" UNION ALL SELECT " + flowOwner + ",f.id,0,f.body,f.coordinator,f.epoch FROM shared_flows f WHERE " + flowOwner + " IN (" + placeholders + ")"
	readCtx, finish := store.ObserveRead(ctx)
	rows, err := store.DB.QueryContext(readCtx, query, owners...)
	if err != nil {
		finish(err)
		return err
	}
	defer func() {
		if rows != nil {
			rows.Close()
			finish(err)
		}
	}()
	for rows.Next() {
		var owner, object string
		var sequence uint64
		var body []byte
		var coordinator *string
		var epoch uint64
		if err = rows.Scan(&owner, &object, &sequence, &body, &coordinator, &epoch); err != nil {
			return err
		}
		i, ok := byOwner[owner]
		if !ok {
			return fault("conflict", "操作来源不匹配")
		}
		source := &sources[i]
		if source.err != nil {
			continue
		}
		if coordinator != nil {
			var flow sharedFlowPayload
			if source.err = json.Unmarshal(body, &flow); source.err != nil {
				continue
			}
			op := flow.Operation
			if op.NodeID != owner || op.ID != object || op.ID == "" {
				source.err = fault("conflict", "操作流程来源不匹配")
				continue
			}
			op.Coordinator, op.CoordinatorEpoch = *coordinator, epoch
			candidates[i][op.ID] = op
			delete(records[i], op.ID)
			continue
		}
		var record Record
		var op Operation
		if source.err = json.Unmarshal(body, &record); source.err != nil {
			continue
		}
		if source.err = json.Unmarshal(record.Data, &op); source.err != nil {
			continue
		}
		if record.Owner != owner || record.Kind != "operation" || record.Object != object || record.Sequence != sequence || op.NodeID != owner || op.ID == "" || op.ID != object {
			source.err = fault("conflict", "操作归档来源不匹配")
			continue
		}
		if _, exists := candidates[i][op.ID]; exists {
			// 同一操作的共享流程优先于归档记录，不依赖 UNION 的返回顺序。
			continue
		}
		candidates[i][op.ID] = op
		records[i][op.ID] = record
	}
	if err = rows.Err(); err != nil {
		return err
	}
	err = rows.Close()
	rows = nil
	finish(err)
	if err != nil {
		return err
	}
	for i := range sources {
		source := &sources[i]
		if source.err == nil {
			source.page = filterSharedOperationPage(candidates[i], records[i], source.member, source.query)
		}
	}
	return nil
}

func filterSharedOperationPage(candidates map[string]Operation, records map[string]Record, member Member, q ListQuery) OperationList {
	if q.Limit < 1 || q.Limit > 100 {
		q.Limit = 50
	}
	out := OperationList{Items: []Operation{}}
	for _, op := range candidates {
		if q.Authorization != nil {
			module, id, region := protocol.OperationModule(op.Subject), member.ID, member.Region
			if module == "databases" {
				id, region = op.ResourceID, ""
			}
			if module == "" || !q.Authorization.Allows(module, "read", id, region) {
				continue
			}
		}
		if q.Key != "" && (op.Key != q.Key || q.Actor != "" && op.Actor != q.Actor) || q.ResourceID != "" && op.ResourceID != q.ResourceID || q.Before != nil && !q.Before.includes(op) || q.Pending && terminalState(op.State) || q.State != "" && string(op.State) != q.State {
			continue
		}
		out.Items = append(out.Items, op)
	}
	sort.Slice(out.Items, func(i, j int) bool { return operationBefore(out.Items[i], out.Items[j]) })
	if len(out.Items) > q.Limit {
		out.Items = out.Items[:q.Limit]
		last := out.Items[len(out.Items)-1]
		out.Next = &OperationPosition{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	for _, op := range out.Items {
		if record, ok := records[op.ID]; ok {
			if out.archived == nil {
				out.archived = map[string]Record{}
			}
			out.archived[op.ID] = record
		}
	}
	return out
}

func (n *Node) verifyOperationPage(page OperationList, member Member) error {
	for _, op := range page.Items {
		if err := n.verifyArchivedOperation(page, member, op.ID); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) verifyArchivedOperation(page OperationList, member Member, id string) error {
	record, ok := page.archived[id]
	if !ok {
		return nil
	}
	return n.verifyRecordWithKey(record, n.operationRecordKey(member))
}

func mergeOperationLists(a, b OperationList, limit int) OperationList {
	if limit < 1 || limit > 100 {
		limit = 50
	}
	items := map[string]Operation{}
	archived := map[string]Record{}
	for _, list := range []OperationList{a, b} {
		for _, op := range list.Items {
			old, exists := items[op.ID]
			if !exists || op.CoordinatorEpoch > old.CoordinatorEpoch || op.CoordinatorEpoch == old.CoordinatorEpoch && op.Revision >= old.Revision {
				items[op.ID] = op
				if record, ok := list.archived[op.ID]; ok {
					archived[op.ID] = record
				} else {
					delete(archived, op.ID)
				}
			}
		}
	}
	out := OperationList{Items: []Operation{}, archived: archived}
	for _, op := range items {
		out.Items = append(out.Items, op)
	}
	sort.Slice(out.Items, func(i, j int) bool { return operationBefore(out.Items[i], out.Items[j]) })
	more := len(out.Items) > limit || a.Next != nil || b.Next != nil
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
	}
	if more && len(out.Items) > 0 {
		last := out.Items[len(out.Items)-1]
		out.Next = &OperationPosition{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return out
}
