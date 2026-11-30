package installation

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSharedSQLMaxOpenConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance.json")
	for _, tc := range []struct {
		field string
		want  int
	}{
		{"", 2},
		{",\"shared_sql_max_open\":8", 8},
		{",\"shared_sql_max_open\":0", 0},
		{",\"shared_sql_max_open\":21", 0},
	} {
		body := `{"data_dir":"/node","executor_dir":"/executor","socket":"/run/executor.sock"` + tc.field + "}"
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		file, err := NodePaths(path)
		if tc.want == 0 {
			if err == nil {
				t.Fatal("接受了无效的连接上限", tc.field)
			}
		} else if err != nil || file.SharedSQLConnectionLimit() != tc.want {
			t.Fatalf("启动配置读回不符：%d，%v", file.SharedSQLConnectionLimit(), err)
		}
	}
}
