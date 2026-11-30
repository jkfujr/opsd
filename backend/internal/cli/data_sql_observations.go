package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/jkfujr/opsd/internal/command"
	"github.com/jkfujr/opsd/internal/installation"
	"github.com/jkfujr/opsd/internal/sharedsql"
	"github.com/jkfujr/opsd/internal/storage"
)

func dataSQLObservations(args []string) error {
	set := command.Flags("data sql-observations")
	path := set.String("config", command.DefaultInstance, "")
	from := set.String("from", "", "")
	to := set.String("to", "", "")
	if err := command.Parse(set, args); err != nil {
		return err
	}
	first, firstErr := time.Parse(time.RFC3339, *from)
	last, lastErr := time.Parse(time.RFC3339, *to)
	if firstErr != nil || lastErr != nil || first.Nanosecond() != 0 || last.Nanosecond() != 0 || first.Unix() < 1 ||
		!last.After(first) || last.Sub(first) > storage.SharedSQLHistoryRetention {
		return fmt.Errorf("请用 --from 和 --to 指定最多 48 小时的整秒 RFC3339 时间范围")
	}
	f, err := installation.NodePaths(*path)
	if err != nil {
		return err
	}
	ctx, cancel := processContext()
	defer cancel()
	db, err := storage.ReadOnly(ctx, storage.SharedSQLHistoryPath(f.DataDir))
	if err != nil {
		return err
	}
	defer db.Close()
	var node string
	if err = db.QueryRowContext(ctx, "SELECT node_id FROM history_meta WHERE id=1").Scan(&node); err != nil {
		return err
	}
	writer := bufio.NewWriter(os.Stdout)
	encoder := json.NewEncoder(writer)
	phases, bounds := sharedsql.ObservationPhases()
	if err = encoder.Encode(map[string]any{"schema": 1, "node_id": node, "from": first.Unix(), "to": last.Unix(), "arrival_kinds": [2]string{"read", "write"}, "phases": phases, "phase_bucket_upper_us": bounds}); err != nil {
		return err
	}
	count := 0
	for cursor := first.Unix(); cursor < last.Unix(); {
		rows, err := storage.LocalHistoryPage(ctx, db, cursor, last.Unix(), storage.HistoryPage)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			var sample sharedsql.ObservationSecond
			if err := json.Unmarshal(row.Body, &sample); err != nil || row.At != sample.At {
				return fmt.Errorf("时间戳 %d 的共享 SQL 观测记录无效", row.At)
			}
			if err := encoder.Encode(sample); err != nil {
				return err
			}
			count++
			cursor = row.At + 1
		}
	}
	if err := encoder.Encode(map[string]int{"samples": count}); err != nil {
		return err
	}
	return writer.Flush()
}
