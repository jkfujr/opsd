package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jkfujr/opsd/internal/buildinfo"
	"github.com/jkfujr/opsd/internal/cluster"
	"github.com/jkfujr/opsd/internal/command"
	"github.com/jkfujr/opsd/internal/control"
	"github.com/jkfujr/opsd/internal/executor"
	"github.com/jkfujr/opsd/internal/firewall"
	"github.com/jkfujr/opsd/internal/identity"
	"github.com/jkfujr/opsd/internal/installation"
	"github.com/jkfujr/opsd/internal/localstate"
	"github.com/jkfujr/opsd/internal/operations"
	"github.com/jkfujr/opsd/internal/protocol"
	"github.com/jkfujr/opsd/internal/storage"
	"github.com/jkfujr/opsd/internal/webassets"
	"golang.org/x/term"
)

func Run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法：opsd version | install | node | network | console | api | account | data | storage-root | capability | executor | operation | recover")
	}
	switch args[0] {
	case "version", "--version":
		if len(args) == 2 && args[1] == "--plain" {
			fmt.Println(buildinfo.Version)
			return nil
		}
		fmt.Printf("opsd %s（界面 %s）\n", buildinfo.Version, webassets.Version())
		return nil
	case "install":
		return install(args[1:])
	case "node":
		return serveNode(args[1:])
	case "network":
		return network(args[1:])
	case "data":
		return dataCommand(args[1:])
	case "storage-root":
		return storageRootCommand(args[1:])
	case "capability":
		return capabilityCommand(args[1:], os.Stdout)
	case "executor":
		return serveExecutor(args[1:])
	case "operation":
		return operation(args[1:], false)
	case "recover":
		return operation(args[1:], true)
	case "console", "api", "account":
		return localChange(args[0], args[1:])
	default:
		return fmt.Errorf("未知命令")
	}
}
func processContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
func fileFlags(name string, args []string) (installation.NodeFile, string, error) {
	set := command.Flags(name)
	path := set.String("config", command.DefaultInstance, "")
	if e := command.Parse(set, args); e != nil {
		return installation.NodeFile{}, "", e
	}
	f, err := installation.NodePaths(*path)
	return f, *path, err
}
func serveNode(args []string) error {
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		return fmt.Errorf("节点服务须以普通用户运行")
	}
	f, _, e := fileFlags("node", args)
	if e != nil {
		return e
	}
	capabilities, e := cluster.ParseSourceCapabilities(f.SourceCapabilities)
	if e != nil {
		return e
	}
	ctx, cancel := processContext()
	defer cancel()
	unlock, e := localstate.Lock(filepath.Join(f.DataDir, "node.lock"))
	if e != nil {
		return e
	}
	defer unlock()
	n, e := cluster.Open(ctx, filepath.Join(f.DataDir, "node.db"), cluster.Options{Executor: executor.NewClient(f.Socket), ExecutorDir: f.ExecutorDir, SharedSQLMaxOpen: f.SharedSQLConnectionLimit()})
	if e != nil {
		return e
	}
	defer n.Close()
	n.Capabilities = capabilities
	if len(f.SourceCapabilities) == 0 {
		slog.Warn("缺少 source_capabilities，成员仅可使用默认权限", "effective", capabilities.Grants())
	} else {
		slog.Info("已加载来源节点授权", "sources", len(capabilities), "effective", capabilities.Grants())
	}
	n.Log = func(format string, args ...any) {
		slog.Info(fmt.Sprintf(format, args...), "component", "cluster")
	}
	slog.Info("已加载共享 SQL 池配置", "max_open", f.SharedSQLConnectionLimit())
	var trustedProxy netip.Addr
	if value := os.Getenv("OPSD_TRUSTED_PROXY_IP"); value != "" {
		trustedProxy, e = netip.ParseAddr(value)
		if e != nil || trustedProxy.IsUnspecified() || trustedProxy.IsMulticast() || trustedProxy.Zone() != "" {
			return fmt.Errorf("OPSD_TRUSTED_PROXY_IP 须为反向代理的明确 IP 地址")
		}
	}
	s, e := control.New(ctx, n.DB, control.Options{EnforceListenerState: true, Stage2RequestRecovery: f.Stage2RequestRecovery, Stage2CredentialDirectory: os.Getenv("CREDENTIALS_DIRECTORY"), TrustedProxyIP: trustedProxy, Node: n, Assets: webassets.Assets(), NodeVersion: buildinfo.Version, FrontendVersion: webassets.Version(), ThemeDir: filepath.Join(f.DataDir, "themes")})
	if e != nil {
		return e
	}
	defer s.Close()
	c, e := n.Config(ctx)
	if e != nil {
		return e
	}
	listener, e := net.Listen("tcp", c.Listen)
	if e != nil {
		return e
	}
	defer listener.Close()
	peerDone := make(chan error, 1)
	go func() { peerDone <- n.ServePeers(listener, c.PeerTransport == "tcp") }()
	var web *http.Server
	var listen string
	var webMu sync.Mutex
	defer func() {
		webMu.Lock()
		defer webMu.Unlock()
		if web != nil {
			web.Close()
		}
	}()
	n.Configure = func(ctx context.Context, next cluster.Config) (func(bool), error) {
		webMu.Lock()
		var candidate net.Listener
		if (next.Console || next.API) && (web == nil || listen != next.ConsoleListen) {
			var err error
			candidate, err = net.Listen("tcp", next.ConsoleListen)
			if err != nil {
				webMu.Unlock()
				return nil, &cluster.Fault{Code: "conflict", Message: "Web 监听地址不可用"}
			}
		}
		return func(commit bool) {
			defer webMu.Unlock()
			if !commit {
				if candidate != nil {
					candidate.Close()
				}
				return
			}
			if web != nil && (!(next.Console || next.API) || candidate != nil) {
				web.Close()
				web = nil
			}
			if candidate != nil {
				web = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
				listen = next.ConsoleListen
				go web.Serve(candidate)
			}
		}, nil
	}
	ready, e := n.Configure(ctx, c)
	if e != nil {
		return e
	}
	ready(true)
	local, e := executor.Listen(f.ControlSocket)
	if e != nil {
		return e
	}
	defer local.Close()
	if e = os.Chmod(f.ControlSocket, 0600); e != nil {
		return e
	}
	localServer := &http.Server{Handler: n.LocalHandler(), ReadHeaderTimeout: 5 * time.Second}
	go localServer.Serve(local)
	defer localServer.Close()
	n.Start()
	if e = installation.NotifyReady(); e != nil {
		return e
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-peerDone:
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
}
func serveExecutor(args []string) error {
	if e := installation.RequireLinuxRoot(); e != nil {
		return e
	}
	f, config, e := fileFlags("executor", args)
	if e != nil {
		return e
	}
	// A1：先解析允许的调用方 UID。任何失败都在打开数据库、启动维护任务和监听之前返回，
	// 避免"服务已起但准入值非法"的中间态。
	// 服务账号固定为 opsd：安装单元也是 User=opsd，两边必须同一个身份，
	// 否则执行器会放行一个根本不存在的"节点账号"。
	allowed, e := executor.ResolveCallerUID(f.UserID, "opsd")
	if e != nil {
		return e
	}
	// A2：本机能力策略。配置存在但不可用就拒绝启动；缺省按兼容模式允许，
	// 因为升级不能悄悄关掉现网正在使用的功能。
	policy, explicit, e := executor.ParseOperationPolicy(f.OperationPolicy)
	if e != nil {
		return e
	}
	if !explicit {
		slog.Warn("配置缺少 operation_policy，按兼容模式允许可执行代码能力；请显式设置", "component", "executor")
	}
	ctx, cancel := processContext()
	defer cancel()
	db, e := storage.Open(ctx, filepath.Join(f.ExecutorDir, "executor.db"), storage.Executor)
	if e != nil {
		return e
	}
	defer db.Close()
	service := executor.NewServices(db)
	configureStorageRoots(service, config, f)
	service.Engine.LogDirectory = filepath.Join(f.ExecutorDir, "logs")
	service.Engine.NativeLock = operations.NativeLock(f.ExecutorDir)
	defer service.Terminals.Close()
	service.TaskLock = func(id string) (func(), error) {
		if !operations.ValidID(id) {
			return nil, fmt.Errorf("任务标识无效")
		}
		return localstate.Lock(filepath.Join(f.ExecutorDir, "task-"+id+".lock"))
	}
	service.OperationLock = func() (func(), error) { return localstate.Lock(filepath.Join(f.ExecutorDir, "operation.lock")) }
	service.ResourceLock = func(action protocol.OperationAction) (func(), error) {
		return operations.LockResources(f.ExecutorDir, action)
	}
	trustDone := make(chan struct{})
	go func() { defer close(trustDone); service.MaintainTrust(ctx) }()
	defer func() { cancel(); <-trustDone }()
	operationsDone := make(chan struct{})
	go func() { defer close(operationsDone); service.MaintainOperations(ctx) }()
	defer func() { cancel(); <-operationsDone }()
	l, e := executor.Listen(f.Socket)
	if e != nil {
		return e
	}
	defer l.Close()
	if e = os.Chown(f.Socket, 0, f.GroupID); e != nil {
		return e
	}
	// A1：在目录与 Socket 权限之上，只放行节点服务账号（UID 已在启动前解析）。
	l = &executor.CallerGuard{Listener: l, Allowed: allowed, Logf: func(format string, args ...any) {
		slog.Warn(fmt.Sprintf(format, args...), "component", "executor")
	}}
	// 执行期复核：已受理的操作绕过不了运行中生效的策略变更。
	service.Engine.SetDenyAction(policy.DenyAction)
	handler := (&executor.Server{Services: service, Directory: f.ExecutorDir, Policy: policy}).Handler()
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); server.Close() }()
	if e = installation.NotifyReady(); e != nil {
		return e
	}
	e = server.Serve(l)
	if errors.Is(e, http.ErrServerClosed) {
		return nil
	}
	return e
}
func operation(args []string, recoverAll bool) error {
	if e := installation.RequireLinuxRoot(); e != nil {
		return e
	}
	set := command.Flags("operation")
	config := set.String("config", command.DefaultInstance, "")
	id := set.String("id", "", "")
	if e := command.Parse(set, args); e != nil {
		return e
	}
	f, e := installation.NodePaths(*config)
	if e != nil {
		return e
	}
	if !recoverAll && !operations.ValidID(*id) {
		return fmt.Errorf("操作标识无效")
	}
	ctx, cancel := processContext()
	defer cancel()
	cgroup, e := os.ReadFile("/proc/self/cgroup")
	if e != nil {
		return e
	}
	unit := "opsd-operation@" + *id + ".service"
	if recoverAll {
		unit = "opsd-recover.service"
	}
	if os.Getenv("INVOCATION_ID") == "" || !strings.Contains(string(cgroup), "/"+unit) {
		return fmt.Errorf("此入口须由对应 systemd 操作服务调用")
	}
	db, e := storage.Open(ctx, filepath.Join(f.ExecutorDir, "executor.db"), storage.Executor)
	if e != nil {
		return e
	}
	defer db.Close()
	service := executor.NewServices(db)
	configureStorageRoots(service, *config, f)
	service.Engine.LogDirectory = filepath.Join(f.ExecutorDir, "logs")
	ids := []string{*id}
	service.Engine.NativeLock = operations.NativeLock(f.ExecutorDir)
	service.Engine.StartupRecovery = recoverAll
	// 独立操作进程与启动恢复也要装配同一份策略：只在执行器进程装配的话，
	// 关闭策略后后台调度仍能把已受理的 R2 任务跑起来。
	policy, _, e := executor.ParseOperationPolicy(f.OperationPolicy)
	if e != nil {
		return e
	}
	service.Engine.SetDenyAction(policy.DenyAction)
	if recoverAll {
		ids, e = service.Engine.Store.Pending(ctx)
		if e != nil {
			return e
		}
	}
	if recoverAll {
		host := firewall.NativeHost{}
		for _, value := range ids {
			if !operations.ValidID(value) {
				return fmt.Errorf("操作标识无效")
			}
			unit := "opsd-operation@" + value + ".service"
			if _, e = host.Run(ctx, "systemctl", "stop", unit); e != nil {
				return e
			}
			group, err := host.Run(ctx, "systemctl", "show", unit, "--property=ControlGroup", "--value")
			if err != nil {
				return err
			}
			if path := strings.TrimSpace(string(group)); path != "" {
				path = filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(path, "/"))
				events, err := os.ReadFile(filepath.Join(path, "cgroup.events"))
				if err == nil {
					if strings.Contains(string(events), "populated 1") {
						return fmt.Errorf("旧操作仍有执行中的命令")
					}
				} else if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					return fmt.Errorf("无法确认旧操作已经停止")
				}
			}
		}
	}
	for _, value := range ids {
		state, err := service.Engine.Store.Get(ctx, value)
		if err != nil {
			return err
		}
		if state.Action == nil {
			return fmt.Errorf("未决操作缺少动作：%s", value)
		}
		if recoverAll && state.Action.Firewall == nil && state.Action.FirewallConfig == nil {
			continue
		}
		if recoverAll && state.Record.State == protocol.Prepared {
			continue
		}
		unlock, err := operations.LockResources(f.ExecutorDir, *state.Action)
		if err != nil {
			return err
		}
		e = service.Engine.Run(ctx, value)
		unlock()
		if e != nil {
			return e
		}
	}
	return nil
}
func install(args []string) error {
	set := command.Flags("install")
	expectedVersion := set.String("expected-version", "", "")
	directory := set.String("install-dir", "/opt/opsd", "")
	config := set.String("config", command.DefaultInstance, "")
	username := set.String("username", "admin", "")
	password := set.String("password", os.Getenv("OPSD_PASSWORD"), "")
	entrance := set.String("entrance", "", "")
	address := set.String("address", "", "")
	name := set.String("name", "", "")
	region := set.String("region", "", "")
	listen := set.String("listen", ":8444", "")
	consoleListen := set.String("console-listen", ":65533", "")
	seed := set.String("peer-address", "", "")
	public := set.String("peer-public-key", "", "")
	token := set.String("enrollment-token", os.Getenv("OPSD_ENROLLMENT_TOKEN"), "")
	set.StringVar(seed, "e", "", "")
	set.StringVar(public, "k", "", "")
	set.StringVar(token, "t", *token, "")
	set.StringVar(name, "n", "", "")
	set.StringVar(region, "r", "", "")
	nonInteractive := set.Bool("non-interactive", false, "")
	allowArbitraryCode := set.Bool("allow-arbitrary-code", false, "")
	fixConfigPermissions := set.Bool("fix-config-permissions", false, "")
	if e := command.Parse(set, args); e != nil {
		return e
	}
	if *expectedVersion != "" && *expectedVersion != buildinfo.Version {
		return fmt.Errorf("安装程序版本与接入命令不匹配")
	}
	if *fixConfigPermissions {
		return installation.FixNodeConfigPermissions(*config)
	}
	generatedPassword := *password == ""
	if generatedPassword {
		*password = identity.Random()
	}
	if *entrance == "" {
		*entrance = "/s_" + identity.Random()
	}
	if !filepath.IsAbs(*directory) || filepath.Clean(*directory) == string(filepath.Separator) {
		return fmt.Errorf("安装目录须为明确的绝对目录")
	}
	ctx, cancel := processContext()
	defer cancel()
	var actual cluster.AccountChange
	created, e := installation.InstallNode(ctx, installation.NodeInstall{Account: &actual, Directory: *directory, ConfigPath: *config, Config: cluster.Config{Name: strings.TrimSpace(*name), Address: *address, Region: *region, Listen: *listen, ConsoleListen: *consoleListen}, Username: *username, Password: *password, Entrance: *entrance, Seed: *seed, SeedPublic: *public, Token: *token, AllowArbitraryCode: *allowArbitraryCode})
	if e != nil {
		return e
	}
	if !created {
		fmt.Println("节点已安装")
		return nil
	}
	printInitialAccount(os.Stdout, actual, generatedPassword, !*nonInteractive && term.IsTerminal(int(os.Stdout.Fd())))
	return nil
}

func printInitialAccount(out io.Writer, account cluster.AccountChange, generated, terminal bool) {
	fmt.Fprintf(out, "节点已安装\n账号：%s\n登录入口：%s\n", account.Username, account.Entrance)
	switch {
	case generated && terminal:
		fmt.Fprintf(out, "密码：%s\n", account.Password)
	case generated:
		fmt.Fprintln(out, "请使用 opsd account 设置登录密码")
	}
}
func localChange(kind string, args []string) error {
	set := command.Flags(kind)
	path := set.String("config", command.DefaultInstance, "")
	enabled := set.Bool("enabled", true, "")
	password := set.String("password", os.Getenv("OPSD_PASSWORD"), "")
	entrance := set.String("entrance", "", "")
	if e := command.Parse(set, args); e != nil {
		return e
	}
	f, e := installation.NodePaths(*path)
	if e != nil {
		return e
	}
	ctx, cancel := processContext()
	defer cancel()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", f.ControlSocket)
	}}, Timeout: 10 * time.Second}
	call := func(method, path string, body, out any) error {
		var reader io.Reader
		if body != nil {
			b, e := json.Marshal(body)
			if e != nil {
				return e
			}
			reader = bytes.NewReader(b)
		}
		r, e := http.NewRequestWithContext(ctx, method, "http://node"+path, reader)
		if e != nil {
			return e
		}
		response, e := client.Do(r)
		if e != nil {
			return e
		}
		defer response.Body.Close()
		if response.StatusCode != 200 {
			return fmt.Errorf("本机请求未完成（%d）", response.StatusCode)
		}
		return json.NewDecoder(response.Body).Decode(out)
	}
	var self struct{ ID string }
	if e = call("GET", "/self", nil, &self); e != nil {
		return e
	}
	request := cluster.Request{ID: cluster.NewOperationID(self.ID), Kind: kind}
	if kind == "console" || kind == "api" {
		request.Payload, _ = json.Marshal(map[string]bool{"enabled": *enabled})
	} else {
		if *password == "" && *entrance == "" {
			return fmt.Errorf("请提供新密码或登录入口")
		}
		request.Payload, _ = json.Marshal(cluster.AccountChange{Password: *password, Entrance: *entrance})
	}
	var op cluster.Operation
	if e = call("POST", "/command", request, &op); e != nil {
		if queryErr := call("GET", "/operations/"+request.ID, nil, &op); queryErr != nil {
			return fmt.Errorf("受理结果未知，操作 %s", request.ID)
		}
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if operations.Terminal(op.State) {
			if op.State != protocol.Succeeded {
				return fmt.Errorf("本机修改未完成：%s", op.ID)
			}
			fmt.Println("已保存")
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if e = call("GET", "/operations/"+op.ID, nil, &op); e != nil {
				return e
			}
		}
	}
}
