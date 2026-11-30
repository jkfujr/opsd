"""由 opsd_remote.py 通过 SSH 标准输入执行，不保存凭据。"""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time

SERVICES = ("opsd-executor.service", "opsd.service")
MIN_ROOT_FREE = 2 * 1024**3
NODE_ID = re.compile(r"[0-9a-f]{32}")
STARTUP_GRANT = re.compile(r"Origin:([0-9a-f]{32}) Explicit:\[([^\]]*)\] Effective:\[([^\]]*)\]")
DEFAULT_BUDGET = {"stop": 45, "replace": 2, "start": 8, "readback": 5, "forward": 60,
                  "rollback": 30, "interruption": 90, "acceptance": 300, "staging": 260,
                  "transport": 15, "receipt": 15}


def run(args, *, timeout=None):
    result = subprocess.run(args, capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=timeout)
    if result.returncode:
        raise RuntimeError("执行失败：" + args[0] + " " + result.stderr.strip())
    return result.stdout.strip()


def load_config(path):
    config = json.loads(Path(path).read_text(encoding="utf-8"))
    for key in ("binary", "data_dir", "executor_dir"):
        value = config.get(key, "")
        if not value or not Path(value).is_absolute():
            raise ValueError("实例配置缺少绝对路径：" + key)
    return config


def database(config, key, name):
    path = Path(config[key]) / name
    return sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=3)


def pending(config):
    counts = {}
    for key, name, table in (("data_dir", "node.db", "queue"), ("executor_dir", "executor.db", "operations")):
        with closing(database(config, key, name)) as db:
            counts[table] = db.execute("SELECT count(*) FROM " + table + " WHERE terminal=0").fetchone()[0]
    return counts


def require_idle(config):
    if any(pending(config).values()):
        raise RuntimeError("存在未结束操作，未替换程序")


def require_root_space():
    root = os.statvfs("/")
    available = root.f_bavail * root.f_frsize
    if available < MIN_ROOT_FREE:
        raise RuntimeError(f"根分区可用空间为 {available / 1024**3:.2f} GiB，至少需要 2 GiB，未停服")


def inspect(config):
    with closing(database(config, "data_dir", "node.db")) as db:
        node = json.loads(db.execute("SELECT config FROM node_identity WHERE id=1").fetchone()[0])
    return {"paths": {key: config[key] for key in ("binary", "data_dir", "executor_dir")},
            "node": {key: node.get(key) for key in ("name", "address", "region", "console", "revision")},
            "unfinished": pending(config), "version": run([config["binary"], "version"]),
            "services": run(["systemctl", "show", *SERVICES, "-p", "Id", "-p", "ActiveState", "-p", "SubState", "-p", "MainPID", "-p", "ExecMainStartTimestamp"])}


def release_checks(plan, node):
    checks = plan.get("checks") if isinstance(plan, dict) else None
    if not isinstance(checks, list) or not checks:
        raise ValueError("发布清单须包含跨节点 checks")
    seen = set()
    selected = []
    for item in checks:
        if not isinstance(item, dict):
            raise ValueError("授权检查须为对象")
        source, target, operation, capability = (item.get(key) for key in ("source", "target", "operation", "capability"))
        if (not all(isinstance(value, str) and NODE_ID.fullmatch(value) for value in (source, target))
                or source == target or not isinstance(operation, str) or not operation.strip()
                or not isinstance(capability, str) or not re.fullmatch(r"[a-z_]+", capability)
                or any(type(item.get(version)) is not bool for version in ("candidate", "rollback"))):
            raise ValueError("授权检查需包含来源、目标、操作、能力及两工件的允许或拒绝预期")
        key = (source, target, operation)
        if key in seen:
            raise ValueError(f"重复的授权检查：{source} → {target} {operation}")
        seen.add(key)
        if target == node:
            selected.append(item)
    if not selected:
        raise ValueError(f"发布清单缺少目标 {node} 的授权检查")
    return selected


def capability_table(output):
    lines = output.splitlines()
    header = "来源\t显式\t有效"
    if header not in lines:
        raise RuntimeError("工件未输出来源授权表")
    table = {}
    for line in lines[lines.index(header) + 1:]:
        origin, *values = line.split("\t")
        if not NODE_ID.fullmatch(origin) or origin in table or len(values) > 2:
            raise RuntimeError("工件输出的来源授权表无效")
        explicit, effective = (values + ["", ""])[:2]
        table[origin] = (set(filter(None, explicit.split(","))), set(filter(None, effective.split(","))))
    return table


def expect_capabilities(checks, version, table):
    for item in checks:
        source, target, operation, capability = (item[key] for key in ("source", "target", "operation", "capability"))
        allowed = capability in table.get(source, (set(), set()))[1]
        if allowed != item[version]:
            expected = "允许" if item[version] else "拒绝"
            raise RuntimeError(f"{version} {source} → {target} {operation} 预期{expected}：{capability} 不符")


def loaded_capabilities(pid):
    output = run(["journalctl", "-b", "-u", "opsd.service", f"_PID={pid}", "--no-pager", "-o", "cat",
                  "-g", "已加载来源节点授权|缺少 source_capabilities", "-n", "1"])
    count = re.search(r"\bsources=(\d+)\b", output)
    matches = STARTUP_GRANT.findall(output)
    if count and int(count[1]) == len(matches) == len({row[0] for row in matches}):
        return {key: (set(explicit.split()), set(effective.split())) for key, explicit, effective in matches}
    if not matches and "缺少 source_capabilities" in output:
        return {}
    raise RuntimeError(f"未读到节点进程 {pid} 的完整启动授权")


def read_release_plan(required):
    path = Path(required or "")
    if not path.is_absolute():
        raise ValueError("发布需要绝对路径的授权与预算清单")
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as file:
        info = os.fstat(file.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o022:
            raise ValueError("发布清单须为当前用户持有的普通文件，组和其他用户须为只读")
        plan = json.load(file)
    if not isinstance(plan, dict):
        raise ValueError("发布清单须为对象")
    return plan


def release_budget(raw):
    if not isinstance(raw, dict) or raw.keys() - (DEFAULT_BUDGET.keys() | {"steps"}):
        raise ValueError("发布预算缺失或含未知字段")
    values = DEFAULT_BUDGET | {key: raw[key] for key in raw.keys() & DEFAULT_BUDGET.keys()}
    if any(type(value) is not int or value <= 0 for value in values.values()):
        raise ValueError("发布时限须为正整数秒")
    groups = raw.get("steps", [])
    if not isinstance(groups, list):
        raise ValueError("验收步骤须按串行组排列")
    planned, names = [], set()
    for group in groups:
        if not isinstance(group, list) or not group:
            raise ValueError("验收步骤组须含一个或多个并行步骤")
        row = {}
        for step in group:
            if not isinstance(step, dict):
                raise ValueError("验收步骤须为对象")
            name, seconds, command = (step.get(key) for key in ("name", "seconds", "command"))
            if not isinstance(name, str) or not name.strip() or name in names or type(seconds) is not int or seconds <= 0:
                raise ValueError("验收步骤名称须唯一，时限须为正整数秒")
            if (not isinstance(command, list) or not command or not all(isinstance(arg, str) and "\0" not in arg for arg in command)
                    or not command[0].startswith("/")):
                raise ValueError(f"{name} 需要绝对路径的验收命令及参数数组")
            names.add(name)
            row[name] = seconds
        planned.append(row)
    forward = sum(values[name] for name in ("stop", "replace", "start", "readback"))
    required = values["forward"] + sum(max(group.values()) for group in planned)
    if forward > values["forward"] or values["forward"] + values["rollback"] > values["interruption"]:
        raise ValueError("正向步骤或正向与回退之和超过中断预算")
    if required > values["acceptance"]:
        raise ValueError(f"停服后验收需要 {required} 秒，计划仅 {values['acceptance']} 秒")
    return {**values, "required": required, "remaining": values["acceptance"] - required, "steps": planned}


def release_preflight(config, config_path, candidate, rollback, plan):
    target = Path(config["binary"])
    source = Path(candidate)
    previous = Path(rollback)
    artifacts = (source, previous, target)
    if any(not p.is_absolute() or not p.is_file() or p.is_symlink() or not os.access(p, os.X_OK) for p in artifacts):
        raise ValueError("候选、回退和当前程序须为绝对路径的可执行普通文件")
    if len({p.resolve() for p in artifacts}) != len(artifacts):
        raise ValueError("候选、回退和当前程序路径须独立")
    budget = release_budget(plan.get("budget"))
    with closing(database(config, "data_dir", "node.db")) as db:
        public, = db.execute("SELECT public_key FROM node_identity WHERE id=1").fetchone()
    node = hashlib.sha256(public).hexdigest()[:32]
    checks = release_checks(plan, node)
    run(["systemctl", "is-active", *SERVICES])
    pid = int(run(["systemctl", "show", "--property=MainPID", "--value", "opsd.service"]))
    if pid <= 0:
        raise RuntimeError("节点服务缺少主进程")
    installed = capability_table(run([str(target), "capability", "check", "--config", str(config_path)]))
    observed = loaded_capabilities(pid)
    if int(run(["systemctl", "show", "--property=MainPID", "--value", "opsd.service"])) != pid:
        raise RuntimeError("核对授权时节点进程已变化")
    for origin in sorted(installed.keys() | observed.keys()):
        disk_grants, live_grants = installed.get(origin), observed.get(origin)
        if disk_grants != live_grants:
            disk_explicit, disk_effective = disk_grants or (set(), set())
            live_explicit, live_effective = live_grants or (set(), set())
            names = sorted((disk_explicit ^ live_explicit) | (disk_effective ^ live_effective))
            detail = ("：" + "、".join(names)) if names else ""
            raise RuntimeError(f"{origin} → {node} 当前进程加载的授权与实例配置不一致{detail}")
    with tempfile.TemporaryDirectory(prefix="opsd-release-") as folder:
        manifest = Path(folder) / "require.json"
        validating = Path(folder) / "config.json"
        vocabulary = {}
        for item in checks:
            vocabulary.setdefault(item["source"], set()).add(item["capability"])
        validating.write_text(json.dumps({**config, "source_capabilities": {k: sorted(v) for k, v in vocabulary.items()}}), encoding="utf-8")
        versions = {}
        for version, binary in (("candidate", source), ("rollback", previous)):
            versions[version] = run([str(binary), "version"])
            run([str(binary), "capability", "check", "--config", str(validating)])
            table = capability_table(run([str(binary), "capability", "check", "--config", str(config_path)]))
            expect_capabilities(checks, version, table)
            allowed = {}
            for item in checks:
                if item[version]:
                    allowed.setdefault(item["source"], set()).add(item["capability"])
            manifest.write_text(json.dumps({key: sorted(values) for key, values in allowed.items()}), encoding="utf-8")
            capability_check(binary, config_path, str(manifest), report=False)
    return {"node_id": node, "loaded_pid": pid, "checks": len(checks), "versions": versions, "budget": budget}


def remaining(deadline):
    seconds = deadline - time.monotonic()
    if seconds <= 0:
        raise TimeoutError("已到阶段截止时间")
    return seconds


class ReleaseServices:
    def __init__(self):
        self.original = None

    def drain(self, deadline):
        if self.original is not None:
            self.original.wait(timeout=remaining(deadline))
        while True:
            jobs = run(["systemctl", "list-jobs", "--no-legend", "--plain", "--no-pager", *SERVICES],
                       timeout=min(2, remaining(deadline)))
            if jobs in {"", "No jobs running.", "No jobs running"}:
                return
            time.sleep(min(0.1, remaining(deadline)))

    def change(self, action, deadline):
        remaining(deadline)
        self.original = subprocess.Popen(["systemctl", action, *SERVICES], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        code = self.original.wait(timeout=remaining(deadline))
        self.drain(deadline)
        if code:
            raise RuntimeError(f"systemctl {action} 退出 {code}")

    def active_states(self, deadline):
        values = run(["systemctl", "show", "--property=ActiveState", "--value", *SERVICES],
                     timeout=min(2, remaining(deadline))).split()
        if len(values) != len(SERVICES):
            raise RuntimeError("未完整读回两个服务的状态")
        return values


def active_release(config, deadline):
    run(["systemctl", "is-active", *SERVICES], timeout=min(2, remaining(deadline)))
    pids = run(["systemctl", "show", "--property=MainPID", "--value", *SERVICES],
               timeout=min(2, remaining(deadline))).split()
    target = Path(config["binary"]).stat()
    if len(pids) != len(SERVICES) or any(not pid.isdecimal() or int(pid) <= 0
            or not os.path.samestat(target, Path(f"/proc/{pid}/exe").stat()) for pid in pids):
        raise RuntimeError("当前程序与两个运行进程的工件不一致")
    require_idle(config)
    return [int(pid) for pid in pids]


def receipt_path(config_path, request):
    if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]{7,63}", request or ""):
        raise ValueError("发布请求 ID 须为 8 到 64 位字母、数字、下划线或连字符")
    return Path(config_path).parent / "release-receipts" / request / "status.json"


def save_receipt(path, body):
    stage = path.with_suffix(".tmp")
    with stage.open("w", encoding="utf-8") as file:
        json.dump(body, file, ensure_ascii=False)
        file.write("\n")
        file.flush()
        os.fsync(file.fileno())
    os.replace(stage, path)


def release_status(config_path, request):
    path = receipt_path(config_path, request)
    if path.is_file():
        return json.loads(path.read_bytes())
    return {"request_id": request, "state": "unknown", "recorded": path.parent.exists()}


def binary_sha(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def release_step(path, receipt, name, seconds, deadline, action):
    start = time.monotonic()
    until = min(deadline, start + seconds)
    timing = {"limit_seconds": seconds, "allowed_seconds": round(max(0, until - start), 3), "state": "running"}
    receipt["phase"] = name
    receipt["steps"][name] = timing
    save_receipt(path, receipt)
    try:
        remaining(until)
        value = action(until)
        remaining(until)
    except Exception:
        timing["state"] = "failed"
        raise
    else:
        timing["state"] = "succeeded"
        return value
    finally:
        timing["elapsed_seconds"] = round(time.monotonic() - start, 3)
        save_receipt(path, receipt)


def run_validation(group, deadline, request):
    def validate(step):
        start = time.monotonic()
        try:
            limit = min(step["seconds"], remaining(deadline))
            result = subprocess.run(step["command"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=limit,
                                    env={**os.environ, "OPSD_RELEASE_REQUEST": request})
            status = result.returncode
        except (TimeoutError, subprocess.TimeoutExpired):
            status = "timeout"
        return {"limit_seconds": step["seconds"], "elapsed_seconds": round(time.monotonic() - start, 3), "status": status}

    with ThreadPoolExecutor(max_workers=len(group)) as workers:
        futures = [workers.submit(validate, step) for step in group]
    return {step["name"]: future.result() for step, future in zip(group, futures)}


def update(config, config_path, candidate, rollback, plan, request):
    import fcntl

    path = receipt_path(config_path, request)
    path.parent.parent.mkdir(mode=0o700, exist_ok=True)
    with (path.parent.parent / ".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if path.parent.exists():
            raise RuntimeError(f"发布请求 {request} 已登记，请读取原回执")
        return perform_update(config, config_path, Path(candidate), Path(rollback), plan, request, path)


def perform_update(config, config_path, source, previous, plan, request, path):
    beginning = time.monotonic()
    target = Path(config["binary"])
    original = Path(config_path).read_bytes()
    auth = release_preflight(config, config_path, str(source), str(previous), plan)
    budget = auth["budget"]
    require_root_space()
    require_idle(config)
    old_sha, new_sha = binary_sha(previous), binary_sha(source)
    if binary_sha(target) != old_sha:
        raise RuntimeError("回退工件与当前程序的摘要不一致")
    with tempfile.TemporaryDirectory(dir=target.parent, prefix=".opsd-release-") as folder:
        stage, restore = (Path(folder) / name for name in ("candidate", "rollback"))
        for origin, destination, sha in ((source, stage, new_sha), (previous, restore, old_sha)):
            shutil.copyfile(origin, destination)
            destination.chmod(0o755)
            with destination.open("rb") as file:
                os.fsync(file.fileno())
            if binary_sha(destination) != sha:
                raise RuntimeError("预置工件摘要变化")
        try:
            run([str(stage), "install", "--fix-config-permissions", "--config", str(config_path)], timeout=10)
        except RuntimeError as error:
            if not str(error).endswith("命令参数无效：flag provided but not defined: -fix-config-permissions"):
                raise
        if Path(config_path).read_bytes() != original or binary_sha(target) != old_sha:
            raise RuntimeError("停服前实例配置或工件发生变化")
        if auth["loaded_pid"] not in active_release(config, time.monotonic() + budget["readback"]):
            raise RuntimeError("停服前加载授权的节点进程已变化")
        require_idle(config)
        services = ReleaseServices()
        services.drain(min(beginning + budget["staging"], time.monotonic() + budget["readback"]))
        remaining(beginning + budget["staging"])
        path.parent.mkdir(mode=0o700)
        receipt = {"request_id": request, "node_id": auth["node_id"], "state": "running", "steps": {}, "budget": budget,
                   "candidate_sha256": new_sha, "rollback_sha256": old_sha, "pid": os.getpid(),
                   "staging_seconds": round(time.monotonic() - beginning, 3)}
        started = time.monotonic()
        receipt["stop_started_at"] = time.time()
        forward = started + budget["forward"]
        installed = False
        try:
            release_step(path, receipt, "stop", budget["stop"], forward, lambda end: services.change("stop", end))
            def replace(end):
                nonlocal installed
                require_idle(config)
                if services.active_states(end) != ["inactive"] * len(SERVICES) or Path(config_path).read_bytes() != original:
                    raise RuntimeError("停服后服务状态或实例配置变化")
                remaining(end)
                os.replace(stage, target)
                installed = True

            release_step(path, receipt, "replace", budget["replace"], forward, replace)
            release_step(path, receipt, "start", budget["start"], forward, lambda end: services.change("start", end))
            receipt["processes"] = release_step(path, receipt, "readback", budget["readback"], forward,
                                                  lambda end: active_release(config, end))
            receipt["outage_seconds"] = round(time.monotonic() - started, 3)
            validations = receipt["validations"] = {}
            for number, group in enumerate(plan["budget"].get("steps", []), start=1):
                result = release_step(path, receipt, f"acceptance-{number}", max(step["seconds"] for step in group),
                                      started + budget["acceptance"], lambda end: run_validation(group, end, request))
                validations.update(result)
                if any(step["status"] != 0 for step in result.values()):
                    raise RuntimeError("功能验收失败：" + "、".join(name for name, item in result.items() if item["status"] != 0))
            receipt["state"] = "succeeded"
        except Exception as error:
            receipt["error"] = str(error)
            recovery_at = time.monotonic()
            new_outage = "outage_seconds" in receipt
            recovery_end = recovery_at + budget["interruption"] if new_outage else min(
                started + budget["interruption"], recovery_at + budget["rollback"])
            def recover(end):
                services.drain(end)
                states = services.active_states(end)
                if installed:
                    if any(state not in {"inactive", "failed"} for state in states):
                        services.change("stop", min(end, time.monotonic() + budget["stop"]))
                    require_idle(config)
                    remaining(end)
                    os.replace(restore, target)
                if services.active_states(end) != ["active"] * len(SERVICES):
                    services.change("start", min(end, time.monotonic() + budget["start"]))
                return active_release(config, min(end, time.monotonic() + budget["readback"]))

            try:
                receipt["processes"] = release_step(path, receipt, "rollback", budget["interruption"] if new_outage else budget["rollback"],
                                                     recovery_end, recover)
                receipt["state"] = "rolled_back"
            except Exception as failure:
                receipt["state"], receipt["rollback_error"] = "recovery_required", str(failure)
            receipt["rollback_outage_seconds"] = round(time.monotonic() - (recovery_at if new_outage else started), 3)
        save_receipt(path, receipt)
        return receipt


def capability_check(binary, path, required, *, report=True):
    if not required or not Path(required).is_absolute():
        raise ValueError("更新需要绝对路径的授权清单")
    result = run([str(binary), "capability", "check", "--config", str(path), "--require", required])
    if report:
        print(result, flush=True)


def config_candidate(path, body, metadata):
    with tempfile.NamedTemporaryFile(prefix=".instance-", dir=path.parent, delete=False) as staged:
        try:
            os.fchown(staged.fileno(), metadata.st_uid, metadata.st_gid)
            os.fchmod(staged.fileno(), metadata.st_mode & 0o777)
            staged.write(body)
            staged.flush()
            os.fsync(staged.fileno())
        except Exception:
            Path(staged.name).unlink(missing_ok=True)
            raise
    return Path(staged.name)


def grants(config, config_path, candidate, required, backup):
    path = Path(config_path)
    source = Path(candidate)
    if not backup or not all(p.is_absolute() for p in (path, source, Path(backup))) or path.is_symlink() or not path.is_file():
        raise ValueError("授权更新需要普通实例配置、候选授权表和备份目录的绝对路径")
    before = path.read_bytes()
    if json.loads(before) != config:
        raise RuntimeError("实例配置已变化，请重新读取")
    next_config = {**config, "source_capabilities": json.loads(source.read_bytes())}
    next_body = (json.dumps(next_config, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
    metadata = path.stat()
    staged = config_candidate(path, next_body, metadata)
    try:
        capability_check(config["binary"], staged, required)
        require_idle(config)
        keep = Path(backup)
        keep.mkdir(mode=0o700)
        (keep / "instance.before.json").write_bytes(before)
        (keep / "instance.before.json").chmod(0o600)
        replaced = False
        since = int(time.time())
        try:
            run(["systemctl", "stop", "opsd.service"])
            require_idle(config)
            if path.read_bytes() != before:
                raise RuntimeError("实例配置已变化，请重新读取")
            os.replace(staged, path)
            replaced = True
            run(["systemctl", "start", "opsd.service"])
            run(["systemctl", "is-active", *SERVICES])
            observed = inspect(next_config)
            (keep / "instance.after.json").write_bytes(path.read_bytes())
            (keep / "instance.after.json").chmod(0o600)
        except Exception:
            if replaced:
                run(["systemctl", "stop", "opsd.service"])
                os.replace(config_candidate(path, before, metadata), path)
            run(["systemctl", "start", "opsd.service"])
            run(["systemctl", "is-active", *SERVICES])
            raise
        return {"backup": str(keep), "observe_since": since, **observed}
    finally:
        staged.unlink(missing_ok=True)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--action", choices=("inspect", "preflight", "update", "status", "grants"), default="inspect")
    parser.add_argument("--config", required=True)
    parser.add_argument("--candidate")
    parser.add_argument("--rollback")
    parser.add_argument("--require")
    parser.add_argument("--request")
    parser.add_argument("--backup")
    args = parser.parse_args(argv)
    try:
        config = load_config(args.config)
        if args.action == "status":
            result = release_status(args.config, args.request)
        elif args.action == "grants":
            result = grants(config, args.config, args.candidate or "", args.require, args.backup)
        elif args.action == "preflight":
            result = release_preflight(config, args.config, args.candidate or "", args.rollback or "", read_release_plan(args.require))
        elif args.action == "update":
            signal.signal(signal.SIGHUP, signal.SIG_IGN)
            result = update(config, args.config, args.candidate or "", args.rollback or "", read_release_plan(args.require), args.request)
        else:
            result = inspect(config)
        print(json.dumps(result, ensure_ascii=False, indent=2), flush=True)
        return 1 if args.action == "update" and result["state"] != "succeeded" else 0
    except (OSError, ValueError, RuntimeError, sqlite3.Error, subprocess.TimeoutExpired, TypeError) as error:
        print("操作未完成：" + str(error), file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
