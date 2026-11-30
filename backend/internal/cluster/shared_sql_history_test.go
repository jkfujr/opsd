package cluster

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jkfujr/opsd/internal/sharedsql"
	"github.com/jkfujr/opsd/internal/storage"
)

func TestSharedSQLSecondsSurviveClose(t *testing.T) {
	path := storage.SharedSQLHistoryPath(t.TempDir())
	n := &Node{ID: "node", sharedSQLHistoryPath: path}
	now := time.Now().Unix()
	rows := make(chan storage.HistoryRow, 2)
	for _, at := range []int64{now - 3, now - 1} {
		body, err := json.Marshal(sharedsql.ObservationSecond{At: at, MaxOpen: 8, PoolReady: true, Waits: 1})
		if err != nil {
			t.Fatal(err)
		}
		rows <- storage.HistoryRow{At: at, Body: body}
	}
	close(rows)
	n.saveSharedSQLSeconds(rows)
	read, err := storage.ReadOnly(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	observed, err := storage.LocalHistoryPage(t.Context(), read, now-3, now, storage.HistoryPage)
	if err != nil || len(observed) != 2 || observed[1].At-observed[0].At != 2 {
		t.Fatalf("落盘的两个观测秒或中间缺秒不符：%v", err)
	}
	var sample sharedsql.ObservationSecond
	if err = json.Unmarshal(observed[1].Body, &sample); err != nil || sample.MaxOpen != 8 || sample.Waits != 1 || !sample.PoolReady {
		t.Fatalf("重开后的原始记录不符：%+v %v", sample, err)
	}
}
