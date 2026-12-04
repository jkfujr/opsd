package installation

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jkfujr/opsd/internal/buildinfo"
	"github.com/jkfujr/opsd/internal/cluster"
	"github.com/jkfujr/opsd/internal/localstate"
	"github.com/jkfujr/opsd/internal/protocol"
	"github.com/jkfujr/opsd/internal/storage"
)

type NodeFile struct {
	DataDir       string `json:"data_dir"`
	ExecutorDir   string `json:"executor_dir"`
	Socket        string `json:"socket"`
	ControlSocket string `json:"control_socket"`
	Binary        string `json:"binary"`
	GroupID       int    `json:"group_id"`
	// UserID 是执行器允许的本机调用方 UID（节点服务账号）。
	// 用指针区分旧配置缺字段（需要按账号名推导）与显式写 0（非法配置）。
	UserID *int `json:"user_id,omitempty"`
	// OperationPolicy 是本机能力策略的原始 JSON；由执行器启动时严格解析，
	// 未知字段或非法值拒绝启动。缺省表示旧配置升级，按兼容模式处理。
	OperationPolicy json.RawMessage `json:"operation_policy,omitempty"`
	// SourceCapabilities 是"来源节点 ID → 能力集合"的授权表原始 JSON；
	// 由节点启动时严格解析，格式或能力名非法即拒绝启动。
	SourceCapabilities    json.RawMessage `json:"source_capabilities,omitempty"`
	StorageMountUUID      string          `json:"storage_mount_uuid,omitempty"`
	SharedSQLMaxOpen      *int            `json:"shared_sql_max_open,omitempty"`
	Stage2RequestRecovery bool            `json:"stage2_request_recovery,omitempty"`
}

func (f NodeFile) SharedSQLConnectionLimit() int {
	if f.SharedSQLMaxOpen == nil {
		return protocol.DefaultSharedSQLConnections
	}
	return *f.SharedSQLMaxOpen
}

type NodeInstall struct {
	Account                                               *cluster.AccountChange
	Directory                                             string
	ConfigPath                                            string
	Config                                                cluster.Config
	Username, Password, Entrance, Seed, SeedPublic, Token string
	// AllowArbitraryCode 决定新装实例是否允许可执行任意代码的动作；
	// 默认关闭，只有显式开启才写入 true。
	AllowArbitraryCode bool
}

func InstallNode(ctx context.Context, o NodeInstall) (bool, error) {
	if e := RequireLinuxRoot(); e != nil {
		return false, e
	}
	if _, e := os.Stat(o.ConfigPath); e == nil {
		f, err := NodePaths(o.ConfigPath)
		if err != nil {
			return false, err
		}
		if buildinfo.Version != "dev" {
			installed, e := exec.CommandContext(ctx, f.Binary, "version", "--plain").Output()
			if e != nil || strings.TrimSpace(string(installed)) != buildinfo.Version {
				return false, fmt.Errorf("已安装其他版本，请通过明确的程序更新流程升级")
			}
		}
		if err := prepareNodeConfigDir(o.ConfigPath, false); err != nil {
			return false, err
		}
		return false, activateNode(ctx, f, o.ConfigPath, false)
	} else if !os.IsNotExist(e) {
		return false, e
	}
	address, e := NodeAddress(ctx, o.Config, o.Seed)
	if e != nil {
		return false, e
	}
	if o.Config.Address == "" {
		o.Config.AddressMode = "auto"
	} else {
		o.Config.AddressMode = "manual"
	}
	o.Config.Address = address
	if e := RefuseUnclaimedServices(o.ConfigPath, "opsd.service", "opsd-executor.service", "opsd-operation@.service", "opsd-recover.service", "opsd-storage-check.service"); e != nil {
		return false, e
	}
	mountUUID, e := checkStorage(ctx, "discover", "", "")
	if e != nil {
		return false, e
	}
	if mountUUID != "" && !storageMountUUID.MatchString(mountUUID) {
		return false, fmt.Errorf("存储根 UUID 格式无效")
	}
	if _, e := user.Lookup("opsd"); e != nil {
		if e = Command(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", storage.NodeDir, "--shell", "/usr/sbin/nologin", "opsd"); e != nil {
			return false, e
		}
	}
	u, e := user.Lookup("opsd")
	if e != nil {
		return false, e
	}
	uid, e := strconv.Atoi(u.Uid)
	if e != nil {
		return false, e
	}
	gid, e := nodeGroupID()
	if e != nil {
		return false, e
	}
	f := NodeFile{DataDir: storage.NodeDir, ExecutorDir: storage.ExecutorDir, Socket: "/run/opsd/executor.sock", ControlSocket: "/run/opsd-node/control.sock", Binary: filepath.Join(o.Directory, "bin", "opsd"), GroupID: gid, UserID: &uid, OperationPolicy: policyJSON(o.AllowArbitraryCode), SourceCapabilities: json.RawMessage("{}"), StorageMountUUID: mountUUID}
	for _, dir := range []string{filepath.Dir(storage.DefaultDatasetDir), storage.DefaultDatasetDir} {
		if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
			return false, fmt.Errorf("默认数据根包含非目录：%s", dir)
		} else if err != nil && !os.IsNotExist(err) {
			return false, err
		}
	}
	if e = prepareNodeConfigDir(o.ConfigPath, true); e != nil {
		return false, e
	}
	for _, dir := range []string{filepath.Dir(f.Binary), storage.MetadataRoot, f.DataDir, f.ExecutorDir, storage.DefaultDatasetDir} {
		if e = os.MkdirAll(dir, 0755); e != nil {
			return false, e
		}
	}
	for _, dir := range []string{storage.MetadataRoot, filepath.Dir(storage.DefaultDatasetDir), storage.DefaultDatasetDir} {
		if e = os.Chown(dir, 0, 0); e != nil {
			return false, e
		}
		if e = os.Chmod(dir, 0755); e != nil {
			return false, e
		}
	}
	if e = os.Chown(f.ExecutorDir, 0, 0); e != nil {
		return false, e
	}
	if e = os.Chmod(f.ExecutorDir, 0700); e != nil {
		return false, e
	}
	if e = os.Chmod(f.DataDir, 0700); e != nil {
		return false, e
	}
	if e = os.Chown(f.DataDir, uid, gid); e != nil {
		return false, e
	}
	if e = f.CheckStorage(ctx); e != nil {
		return false, e
	}
	source, e := os.Executable()
	if e != nil {
		return false, e
	}
	if e = copyBinary(source, f.Binary); e != nil {
		return false, e
	}
	n, e := cluster.Open(ctx, filepath.Join(f.DataDir, "node.db"), cluster.Options{Config: o.Config, Username: o.Username, Password: o.Password, Entrance: o.Entrance})
	if e != nil {
		return false, e
	}
	if o.Seed != "" {
		e = n.Join(ctx, o.Seed, o.SeedPublic, o.Token)
	}
	if e == nil && o.Account != nil {
		*o.Account, e = n.Password(ctx, n.ID)
	}
	closeErr := n.Close()
	if e != nil {
		return false, e
	}
	if closeErr != nil {
		return false, closeErr
	}
	files, e := os.ReadDir(f.DataDir)
	if e != nil {
		return false, e
	}
	for _, file := range files {
		if e = os.Lchown(filepath.Join(f.DataDir, file.Name()), uid, gid); e != nil {
			return false, e
		}
	}
	db, e := storage.Open(ctx, filepath.Join(f.ExecutorDir, "executor.db"), storage.Executor)
	if e != nil {
		return false, e
	}
	if e = db.Close(); e != nil {
		return false, e
	}
	for _, path := range []string{filepath.Join(f.DataDir, "node.db"), filepath.Join(f.ExecutorDir, "executor.db")} {
		if e = os.Chmod(path, 0600); e != nil {
			return false, e
		}
	}
	if e = localstate.Write(o.ConfigPath, f, 0640); e != nil {
		return false, e
	}
	if e = os.Chown(o.ConfigPath, 0, gid); e != nil {
		return false, e
	}
	if e = os.Chmod(o.ConfigPath, 0640); e != nil {
		return false, e
	}
	return true, activateNode(ctx, f, o.ConfigPath, true)
}

func FixNodeConfigPermissions(configPath string) error {
	if err := RequireLinuxRoot(); err != nil {
		return err
	}
	if _, err := NodePaths(configPath); err != nil {
		return err
	}
	return prepareNodeConfigDir(configPath, false)
}

func nodeGroupID() (int, error) {
	group, err := user.LookupGroup("opsd")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(group.Gid)
}

func activateNode(ctx context.Context, f NodeFile, configPath string, first bool) error {
	var e error
	if f.usesMetadataRoot() {
		if e = f.CheckStorage(ctx); e != nil {
			return e
		}
		if e = f.installStorageCheck(); e != nil {
			return e
		}
	}
	if filepath.Dir(f.DataDir) == "/var/lib/opsd" {
		// 代理先准备目录时，父目录可能只有 root 能进入。
		if e = os.Chmod("/var/lib/opsd", 0755); e != nil {
			return e
		}
	}
	units := Units(f, configPath)
	for name, body := range units {
		if e = os.WriteFile(filepath.Join("/etc/systemd/system", name), []byte(body), 0644); e != nil {
			return e
		}
	}
	if e = Command(ctx, "systemctl", "daemon-reload"); e != nil {
		return e
	}
	if e = Command(ctx, "systemctl", "enable", "opsd.service", "opsd-executor.service", "opsd-recover.service"); e != nil {
		return e
	}
	// 恢复单元不再由执行器 Wants 拉起（日常重启执行器不能打断运行中的任务），
	// 因此只在首次安装时显式跑一次；重复安装不能借这里中止运行中的任务。
	if first {
		if e = Command(ctx, "systemctl", "start", "opsd-recover.service"); e != nil {
			return e
		}
	}
	if e = Command(ctx, "systemctl", "start", "opsd-executor.service", "opsd.service"); e != nil {
		return e
	}
	return nil
}
func Units(f NodeFile, configPath string) map[string]string {
	command := quote(f.Binary)
	config := " --config " + quote(configPath)
	units := make(map[string]string)
	var nodeMounts, executorMounts string
	if f.usesMetadataRoot() {
		checkMounts := ""
		dependency := "Requires=opsd-storage-check.service\nAfter=opsd-storage-check.service\n"
		if f.StorageMountUUID != "" {
			dependency += "BindsTo=opsd.mount\nAfter=opsd.mount\n"
			checkMounts = "Wants=opsd.mount\nAfter=opsd.mount\n"
		}
		nodeMounts = dependency + "RequiresMountsFor=" + quote(f.DataDir) + "\n"
		executorMounts = dependency + "RequiresMountsFor=" + quote(f.ExecutorDir) + "\n"
		units["opsd-storage-check.service"] = "[Unit]\nDescription=OPSD 元数据盘自检\n" + checkMounts + "\n[Service]\nType=oneshot\nExecStart=" + quote(f.storageCheckPath()) + " check " + quote(f.StorageMountUUID) + " " + quote(f.storageCheckUID()) + "\n"
	}
	units["opsd.service"] = "[Unit]\nDescription=OPSD 对等节点\nAfter=network-online.target opsd-executor.service\nWants=network-online.target opsd-executor.service\n" + nodeMounts + "\n[Service]\nUser=opsd\nType=notify\nNotifyAccess=main\nTimeoutStartSec=45\nGroup=opsd\nRuntimeDirectory=opsd-node\nRuntimeDirectoryMode=0700\nUMask=0077\nExecStart=" + command + " node" + config + "\nRestart=on-failure\nRestartSec=3\nEnvironment=GOMEMLIMIT=64MiB\nNoNewPrivileges=true\nProtectSystem=strict\nReadWritePaths=" + quote(f.DataDir) + "\n\n[Install]\nWantedBy=multi-user.target\n"
	units["opsd-executor.service"] = "[Unit]\nDescription=OPSD 本机执行器\nAfter=network.target opsd-recover.service\n" + executorMounts + "\n[Service]\nUser=root\nType=notify\nNotifyAccess=main\nTimeoutStartSec=45\nGroup=opsd\nUMask=0007\nRuntimeDirectory=opsd\nRuntimeDirectoryMode=0750\nExecStart=" + command + " executor" + config + "\nRestart=on-failure\nRestartSec=3\n\n[Install]\nWantedBy=multi-user.target\n"
	units["opsd-operation@.service"] = "[Unit]\nDescription=OPSD 本机操作 %i\nAfter=network.target\n" + executorMounts + "\n[Service]\nType=oneshot\nUser=root\nUMask=0077\nExecStart=" + command + " operation" + config + " --id %i\nTimeoutStartSec=infinity\nTimeoutStopSec=30\nKillMode=control-group\nRestart=on-failure\nRestartSec=3\n"
	units["opsd-recover.service"] = "[Unit]\nDescription=OPSD 本机操作恢复\nAfter=ufw.service firewalld.service nftables.service\nBefore=opsd-executor.service\n" + executorMounts + "\n[Service]\nType=oneshot\nUser=root\nUMask=0077\nExecStart=" + command + " recover" + config + "\nTimeoutStartSec=infinity\nTimeoutStopSec=30\nKillMode=control-group\n\n[Install]\nWantedBy=multi-user.target\n"
	return units
}
func NodePaths(configPath string) (NodeFile, error) {
	var f NodeFile
	e := localstate.Read(configPath, &f)
	if e == nil && (f.DataDir == "" || f.ExecutorDir == "" || f.Socket == "") {
		e = fmt.Errorf("节点安装配置不完整")
	}
	if e == nil && f.StorageMountUUID != "" && (!f.usesMetadataRoot() || !storageMountUUID.MatchString(f.StorageMountUUID)) {
		e = fmt.Errorf("存储根 UUID 配置无效")
	}
	if limit := f.SharedSQLConnectionLimit(); e == nil && (limit < 1 || limit > protocol.MaxSharedSQLConnections) {
		e = fmt.Errorf("shared_sql_max_open 须为 1 至 %d 的整数", protocol.MaxSharedSQLConnections)
	}
	return f, e
}

// policyJSON 按开关生成新装实例的策略；默认关闭可执行代码能力。
func policyJSON(allow bool) json.RawMessage {
	if allow {
		return json.RawMessage(`{"arbitrary_code":true}`)
	}
	return json.RawMessage(`{"arbitrary_code":false}`)
}
