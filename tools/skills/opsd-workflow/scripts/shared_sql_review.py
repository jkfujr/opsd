"""汇总 opsd data sql-observations 的逐节点导出。"""

import argparse
from collections import deque
from datetime import datetime, timezone
import json
from pathlib import Path


def utc(second):
    return datetime.fromtimestamp(second, timezone.utc).isoformat()


def summarize(path):
    with path.open(encoding="utf-8") as stream:
        header = json.loads(next(stream, "{}"))
        if header.get("schema") != 1:
            raise ValueError("缺少版本为 1 的导出头")
        start, end = header["from"], header["to"]
        limits, processes = set(), set()
        batches = [0, 0]
        timeouts = dict.fromkeys(header["phases"], 0)
        durations = dict.fromkeys(header["phases"], 0)
        bounds = header["phase_bucket_upper_us"]
        histogram = {phase: [0] * (len(bounds) + 1) for phase in header["phases"]}
        observed = ready = waits = wait_us = 0
        previous = start - 1
        missing = []
        peak = peak_minute = in_flight = pool_used = None
        recent = deque()
        recent_reads = recent_writes = 0
        footer = None
        for line in stream:
            sample = json.loads(line)
            if "samples" in sample:
                footer = sample["samples"]
                if stream.read(1):
                    raise ValueError("完成记录后还有数据")
                break
            at = sample["at"]
            if at <= previous or at >= end:
                raise ValueError("采样时间越界、重复或乱序")
            if at != previous + 1:
                missing.append([utc(previous + 1), utc(at)])
                recent.clear()
                recent_reads = recent_writes = 0
            previous = at
            observed += 1
            ready += int(sample["pool_ready"])
            limit = sample["max_open"]
            limits.add(limit)
            processes.add(sample["process_at_ms"])
            reads, writes = sample["arrivals"]
            batches[0] += reads
            batches[1] += writes
            if peak is None or reads + writes > peak["total"]:
                peak = {"at": utc(at), "read": reads, "write": writes, "total": reads + writes}
            if in_flight is None or sample["in_flight_peak"] > in_flight["value"]:
                in_flight = {"at": utc(at), "value": sample["in_flight_peak"]}
            if sample["pool_ready"] and (pool_used is None or sample["pool_used_peak"] > pool_used["value"]):
                pool_used = {"at": utc(at), "value": sample["pool_used_peak"]}
            waits += sample["waits"]
            wait_us += sample["wait_us"]
            for phase, timing, expired in zip(header["phases"], sample["phases"], sample["timeouts"], strict=True):
                for i, count in enumerate(timing["buckets"]):
                    histogram[phase][i] += count
                durations[phase] += timing["sum_us"]
                timeouts[phase] += expired
            recent.append((reads, writes))
            recent_reads += reads
            recent_writes += writes
            if len(recent) > 60:
                old_reads, old_writes = recent.popleft()
                recent_reads -= old_reads
                recent_writes -= old_writes
            total = recent_reads + recent_writes
            if len(recent) == 60 and (peak_minute is None or total > peak_minute["total"]):
                peak_minute = {"from": utc(at - 59), "to": utc(at + 1), "read": recent_reads, "write": recent_writes, "total": total}
        if footer != observed:
            raise ValueError("导出未完成或样本数不符")
        if previous + 1 < end:
            missing.append([utc(previous + 1), utc(end)])
        phase_summary = {}
        for phase, buckets in histogram.items():
            count = sum(buckets)
            threshold = (count * 95 + 99) // 100
            subtotal = 0
            p95 = None
            for bucket, upper in zip(buckets, bounds):
                subtotal += bucket
                if count and subtotal >= threshold:
                    p95 = upper
                    break
            phase_summary[phase] = {"samples": count, "sum_us": durations[phase], "p95_upper_us": p95, "timeouts": timeouts[phase]}
        return {
            "file": path.name, "node_id": header["node_id"], "from": utc(start), "to": utc(end),
            "expected_seconds": end - start, "observed_seconds": observed, "pool_ready_seconds": ready,
            "missing_windows": missing, "process_starts_ms": sorted(processes), "max_open_values": sorted(limits),
            "read_starts": batches[0], "write_starts": batches[1], "peak_1s": peak, "peak_60s": peak_minute,
            "peak_in_flight": in_flight, "peak_pool_used": pool_used, "pool_wait_count_delta": waits,
            "pool_wait_duration_us_delta": wait_us, "phase": phase_summary,
        }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("files", type=Path, nargs="+")
    args = parser.parse_args()
    nodes = []
    for path in args.files:
        try:
            nodes.append(summarize(path))
        except (OSError, ValueError, KeyError, TypeError, IndexError) as error:
            parser.error(f"{path.name}：{error}")
    if len({node["node_id"] for node in nodes}) != len(nodes):
        parser.error("同一份汇总中节点 ID 重复")
    if len({(node["from"], node["to"]) for node in nodes}) != 1:
        parser.error("逐节点导出须使用同一个时间窗")
    print(json.dumps({"nodes": nodes}, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
