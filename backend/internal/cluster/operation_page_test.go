package cluster

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/jkfujr/opsd/internal/identity"
	"github.com/jkfujr/opsd/internal/protocol"
)

func TestOperationPageVerifiesOnlySelectedRecords(t *testing.T) {
	n := &Node{cluster: "test"}
	at := time.Unix(100, 0).UTC()
	high := Operation{OperationRecord: protocol.OperationRecord{ID: "high"}, NodeID: "a", CreatedAt: at}
	low := Operation{OperationRecord: protocol.OperationRecord{ID: "low"}, NodeID: "b", CreatedAt: at.Add(-time.Second)}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	record := Record{ID: "a~operation~high~00000000000000000001", Cluster: "test", Owner: "a", Kind: "operation", Object: high.ID, Sequence: 1, Data: payload(high)}
	record.Signature = ed25519.Sign(key, recordBytes(record))
	sources := []operationSource{
		{member: Member{ID: "a", Version: 1, Signing: identity.Encode(pub)}, page: OperationList{Items: []Operation{high}, archived: map[string]Record{high.ID: record}}},
		{member: Member{ID: "b", Version: 1, Signing: identity.Encode(pub)}, page: OperationList{Items: []Operation{low}, archived: map[string]Record{low.ID: {ID: "损坏记录"}}}},
	}
	page, invalid := n.mergeOperationPage(sources, ListQuery{Limit: 1})
	if len(invalid) != 0 || len(page.Items) != 1 || page.Items[0].ID != high.ID || page.NextPositions[high.NodeID].ID != high.ID {
		t.Fatalf("页外签名影响首屏：%+v %v", page, invalid)
	}
	if len(n.operationKeys) != 1 {
		t.Fatalf("不应为页外节点加载验签公钥：%v", n.operationKeys)
	}
	page, invalid = n.mergeOperationPage(sources, ListQuery{Limit: 2})
	if len(invalid) != 1 || invalid[0] != 1 || len(page.Items) != 1 || page.Items[0].ID != high.ID {
		t.Fatalf("签名无效记录进入了结果：%+v %v", page, invalid)
	}
	local := high
	local.Revision = high.Revision + 1
	page = mergeOperationLists(OperationList{Items: []Operation{local}}, sources[0].page, 1)
	if len(page.archived) != 0 || page.Items[0].Revision != local.Revision {
		t.Fatal("已被本机新版本取代的归档仍待验签")
	}
}

func TestOperationSigningKeyFollowsMemberRevision(t *testing.T) {
	n := &Node{}
	_, firstKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	old := Member{ID: "a", Version: 8, Signing: identity.Encode(firstKey.Public().(ed25519.PublicKey))}
	next := Member{ID: "a", Version: 9, Signing: identity.Encode(nextPub)}
	if key := n.operationRecordKey(old); identity.Encode(key) != old.Signing {
		t.Fatal("未使用原成员公钥")
	}
	if key := n.operationRecordKey(next); identity.Encode(key) != next.Signing {
		t.Fatal("成员版本变化后仍使用旧公钥")
	}
	n.operationRecordKey(old)
	if got := n.operationKeys[old.ID]; got.version != next.Version || got.signing != next.Signing {
		t.Fatal("旧请求覆盖了新成员版本的公钥缓存")
	}
}
