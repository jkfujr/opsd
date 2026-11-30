import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import opsd_remote
import remote_instance as release


def step(name, seconds):
    return {"name": name, "seconds": seconds, "command": ["/bin/true"]}


class ReleaseBudgetTest(unittest.TestCase):
    @unittest.skipUnless(os.name == "posix", "发布清单由 Linux 目标机读取")
    def test_release_plan_uses_owned_file_and_rejects_writable_group(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "release.json"
            path.write_text('{"budget":{}}')
            path.chmod(0o640)
            self.assertEqual(release.read_release_plan(str(path)), {"budget": {}})
            path.chmod(0o660)
            with self.assertRaisesRegex(ValueError, "组和其他用户"):
                release.read_release_plan(str(path))

    def test_c041_historical_input_and_parallel_wait(self):
        times = [3, 28, 45, 65 + 8, 65 + 8, 45 + 8, 30 + 8, 45 + 8, 30]
        groups = [[step(f"历史阶段 {index}", seconds)] for index, seconds in enumerate(times)]
        with self.assertRaisesRegex(ValueError, "需要 456 秒.*300 秒"):
            release.release_budget({"steps": groups})
        budget = release.release_budget({"acceptance": 480, "steps": groups})
        self.assertEqual((budget["required"], budget["remaining"]), (456, 24))
        parallel = [[step("传输", 20), step("等待回执", 30)], [step("最终读回", 10)]]
        self.assertEqual(release.release_budget({"steps": parallel})["required"], 100)
        with self.assertRaisesRegex(ValueError, "超过中断预算"):
            release.release_budget({"rollback": 31})

    def test_step_uses_parent_and_reports_elapsed(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "result.json"
            clock = Mock()
            clock.monotonic.side_effect = [10, 10, 14, 14]
            receipt = {"steps": {}}
            with patch.object(release, "time", clock):
                with self.assertRaises(TimeoutError):
                    release.release_step(path, receipt, "原回执", 19, 13, lambda end: self.assertEqual(end, 13))
            self.assertEqual(json.loads(path.read_text())["steps"]["原回执"],
                             {"limit_seconds": 19, "allowed_seconds": 3, "state": "failed", "elapsed_seconds": 4})

    def test_replayed_stop_and_restart_fit_their_budgets(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "result.json"
            receipt = {"steps": {}}
            clock = Mock()
            clock.monotonic.side_effect = [0, 0, 26.040, 26.040, 60, 60, 79, 79]
            with patch.object(release, "time", clock):
                release.release_step(path, receipt, "停服", 45, 60, lambda end: self.assertEqual(end, 45))
                release.release_step(path, receipt, "Docker 重启及原回执", 73, 480, lambda end: self.assertEqual(end, 133))
            self.assertEqual([step["elapsed_seconds"] for step in receipt["steps"].values()], [26.04, 19])

    def test_late_systemd_result_is_drained_without_resubmission(self):
        process = Mock()
        process.wait.side_effect = [subprocess.TimeoutExpired("systemctl stop", 45), 0]
        services = release.ReleaseServices()
        with patch.object(release.subprocess, "Popen", return_value=process) as start, patch.object(release, "run", return_value=""):
            with self.assertRaises(subprocess.TimeoutExpired):
                services.change("stop", time.monotonic() + 45)
            services.drain(time.monotonic() + 30)
        self.assertEqual(process.wait.call_count, 2)
        start.assert_called_once()

    def test_systemd_separates_service_values_with_blank_lines(self):
        with patch.object(release, "run", return_value="active\n\nactive"):
            states = release.ReleaseServices().active_states(time.monotonic() + 5)
        self.assertEqual(states, ["active", "active"])

    def test_disconnect_reads_original_release_without_repeating_update(self):
        budget = release.release_budget({})
        options = SimpleNamespace(request="release-try-1")
        with patch.object(opsd_remote, "remote_action") as remote, contextlib.redirect_stdout(io.StringIO()):
            remote.side_effect = [SimpleNamespace(returncode=0, stdout=json.dumps({"budget": budget})),
                                  subprocess.TimeoutExpired("ssh", 1),
                                  SimpleNamespace(stdout='{"request_id":"release-try-1","state":"running"}')]
            self.assertEqual(opsd_remote.release_update(options, ["--require", "/release.json"], b"test"), 1)
        self.assertEqual([call.args[1] for call in remote.call_args_list], ["preflight", "update", "status"])
        self.assertEqual(remote.call_args_list[-1].args[2], ["--request", options.request])

    def test_functional_failure_rolls_back_and_skips_later_steps(self):
        with tempfile.TemporaryDirectory() as folder:
            directory = Path(folder)
            target, candidate, previous = [directory / name for name in ("active", "candidate", "previous")]
            target.write_bytes(b"previous")
            candidate.write_bytes(b"new")
            previous.write_bytes(b"previous")
            config_path = directory / "instance.json"
            config_path.write_text("{}")
            plan = {"budget": {"steps": [[step("应用验证", 5)], [step("后续验证", 5)]]}}
            budget = release.release_budget(plan["budget"])
            services = Mock()
            services.active_states.side_effect = [["inactive"] * 2, ["active"] * 2, ["inactive"] * 2]
            path = release.receipt_path(config_path, "release-try-2")
            path.parent.parent.mkdir()
            with (patch.object(release, "release_preflight", return_value={"budget": budget, "node_id": "node", "loaded_pid": 101}),
                  patch.object(release, "ReleaseServices", return_value=services),
                  patch.object(release, "run_validation", return_value={"应用验证": {"status": 2}}) as validate,
                  patch.object(release, "require_root_space"), patch.object(release, "require_idle"),
                  patch.object(release, "run"), patch.object(release, "active_release", return_value=[101, 102])):
                result = release.perform_update({"binary": str(target)}, config_path, candidate, previous, plan, "release-try-2", path)
            self.assertEqual(result["state"], "rolled_back")
            self.assertEqual([call.args[0] for call in services.change.call_args_list], ["stop", "start", "stop", "start"])
            self.assertEqual(target.read_bytes(), previous.read_bytes())
            self.assertEqual(candidate.read_bytes(), b"new")
            self.assertIn("rollback_outage_seconds", result)
            self.assertEqual(release.release_status(config_path, "release-try-2"), result)
            validate.assert_called_once()


@unittest.skipUnless(os.environ.get("OPSD_RELEASE_TEST_CANDIDATE") and os.environ.get("OPSD_RELEASE_TEST_ROLLBACK"), "需要两个已发布的 Linux 工件")
class ReleaseAuthorizationTest(unittest.TestCase):
    def test_real_binaries_and_loaded_authorization(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            candidate = root / "candidate"
            previous = root / "previous"
            target = root / "installed"
            shutil.copyfile(os.environ["OPSD_RELEASE_TEST_CANDIDATE"], candidate)
            shutil.copyfile(os.environ["OPSD_RELEASE_TEST_ROLLBACK"], previous)
            shutil.copyfile(previous, target)
            for path in (candidate, previous, target):
                path.chmod(0o755)
            public = b"release-target-fixture"
            origin = "1" * 32
            node = hashlib.sha256(public).hexdigest()[:32]
            with contextlib.closing(sqlite3.connect(root / "node.db")) as db:
                db.execute("CREATE TABLE node_identity(id INTEGER PRIMARY KEY,public_key BLOB NOT NULL)")
                db.execute("INSERT INTO node_identity VALUES(1,?)", (public,))
                db.commit()
            path = root / "instance.json"
            config = {"binary": str(target), "data_dir": str(root), "executor_dir": str(root), "socket": str(root / "executor.sock")}
            policy = lambda name, capability, allow: {"source": origin, "target": node, "operation": name, "capability": capability,
                                                       "candidate": allow, "rollback": allow}
            plan = {"checks": [policy("删除容器", "manage_container", True), policy("运行计划任务", "run_task", False)], "budget": {}}
            original_run = release.run
            installed = "manage_container"
            live = "manage_container"

            def probe(args, **kwargs):
                if args[0] == "systemctl":
                    return "101"
                if args[0] == "journalctl":
                    readers = " read_containers" if live == "manage_container" else ""
                    return f'msg="已加载来源节点授权" sources=1 effective="[{{Origin:{origin} Explicit:[{live}] Effective:[{live}{readers}]}}]"'
                return original_run(args, **kwargs)

            def preflight():
                config["source_capabilities"] = {origin: [installed]}
                path.write_text(json.dumps(config))
                return release.release_preflight(config, path, candidate, previous, plan)

            with patch.object(release, "run", side_effect=probe):
                self.assertEqual(preflight()["checks"], 2)
                installed = live = "manage_tokens"
                with self.assertRaisesRegex(RuntimeError, "删除容器.*manage_container"):
                    preflight()
                installed = "manage_container"
                with self.assertRaisesRegex(RuntimeError, "加载的授权与实例配置不一致.*manage_container"):
                    preflight()


if __name__ == "__main__":
    unittest.main()
