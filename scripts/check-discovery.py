"""Exercise automatic CRI route discovery offline, including a process restart."""

import argparse
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import resource
import subprocess
import sys
import tempfile


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def closed_window_end():
    now = datetime.now(timezone.utc)
    return now.replace(minute=now.minute // 5 * 5, second=0, microsecond=0)


def write_log(log, end):
    stamp = end - timedelta(minutes=2)
    with log.open("w", encoding="utf-8") as out:
        def batch(at, route, count, duration, status=200):
            for i in range(count):
                path = f"/{route}/{73000000 + i}?private=fixture-secret-{i}"
                record = dict(message="request.done", method="POST", path=path,
                              duration=duration, status=status,
                              response=json.dumps({"code": 42 if route == "pay" else 0}))
                print(at.isoformat(), "stdout F", json.dumps(record), file=out)

        for days, ms in [(3, 100), (2, 150), (1, 120)]:
            batch(stamp - timedelta(days=days), "orders", 20, ms)
        for minutes in (15, 10, 5):
            batch(stamp - timedelta(minutes=minutes), "catalog", 20, 90)
        batch(stamp, "catalog", 40, 90)
        batch(stamp, "orders", 20, 360)
        batch(stamp, "returns", 4, 2500, 503)
        batch(stamp, "review", 19, 2500, 503)
        batch(stamp, "pay", 3, 300)
        batch(stamp, "lookup", 1, 6000)


def verify(report, changed):
    require(report["status"] == "alert" and report["changed"] is changed,
            f"expected an active alert with changed={changed}")
    discovery = report["discovery"]
    require(discovery["state"] == "ready" and discovery["source"] == "cri",
            "expected ready CRI discovery")
    rows = discovery["routes"]
    require(len(rows) == 6 and len({r["id"] for r in rows}) == 6,
            "expected six distinct routes after folding IDs and queries")
    medium, alert, business, watch = rows[:4]
    require(discovery["alert_count"] == 3 and discovery["watch_count"] == 1,
            "expected separate alerts and watch list")
    require(medium["confidence"] == "medium" and medium["slow_requests"] == 19
            and medium["reasons"] == ["slow_fraction"], "expected sparse slow traffic")
    require(watch["status"] == "watch" and watch["max_ms"] == 6000
            and watch["reasons"] == ["extreme_latency"], "expected one extreme request")
    require(business["business_known"] == business["business_failed_200"] == 3
            and business["policy"]["custom"] and business["reasons"] == ["business_failure"],
            "expected HTTP 200 business failures")
    require(alert["id"] == "r-08915d47ee882c5a" and alert["method"] == "POST" and
            alert["requests"] == 20 and alert["p95_ms"] == 360 and
            alert["baseline_source"] == "same_time" and alert["baseline_windows"] == 3 and
            alert["baseline_ms"] == 120 and alert["ratio"] == 3 and
            alert["status"] == "alert" and alert["reasons"] == ["relative_p95"],
            f"expected POST /orders/:id with a 3x slowdown, got {alert}")
    low, normal = sorted(rows[4:], key=lambda r: r["requests"])
    require(normal["requests"] == 40 and normal["status"] == "ok" and
            normal["baseline_source"] == "recent" and normal["baseline_windows"] == 3 and
            normal["baseline_ms"] == 90, f"unexpected recent baseline: {normal}")
    require(low["requests"] == low["errors_5xx"] == 4 and
            low["status"] == "low_volume" and low["reasons"] == [],
            f"expected low-volume suppression, got {low}")


def verify_diagnosis(report, enabled):
    require(report["ai_status"] == "disabled", "unexpected model use")
    for row in report["discovery"]["routes"]:
        rca = row.get("rca")
        if not enabled or row["status"] not in ("alert", "watch"):
            require("rca" not in row, "unexpected diagnosis")
            continue
        require(rca and rca["root_cause"] == "unknown" and rca["missing"] and "review" not in rca,
                "unsupported root cause or review")
        require(1 <= len(rca["samples"]) <= 3 and rca["findings"], "missing or unbounded evidence")
        for sample in rca["samples"]:
            require(set(sample) == {"duration_ms", "status", "business"}, "unexpected sample fields")
        for finding in rca["findings"]:
            require(finding["next_check"] and finding["observation"], "missing read-only next step")
            if "sample_index" in finding:
                require(0 <= finding["sample_index"] < len(rca["samples"]), "invalid sample reference")


def exercise(binary, rca=False, previous=None):
    # Retry with fresh history only if the real clock crossed a window boundary.
    for attempt in range(2):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            log, db = root / "requests.log", root / "monitor.db"
            end = closed_window_end()
            write_log(log, end)
            policy = root / "policy.json"
            policy.write_text(json.dumps({"business_result": {"field": "response.code", "success_codes": [0]},
                                          "routes": [{"method": "POST", "route": "/pay/:id", "min_requests": 3}]}))
            cmd = [binary, "monitor", "--discovery-policy", policy, "--live", "--once", "--service", "orders-api",
                   "--cri-follow", "--cri-file", log, "--archive-prefix", "rotated-",
                   "--history", db, "--cri-discover", "--window", "5m",
                   "--cri-request-message", "request.done"]
            if rca:
                cmd.append("--discovery-rca")
            sizes = []
            # The old process creates the DB, the candidate reuses it without
            # RCA, and the old binary must still be able to open it afterwards.
            steps = [previous, binary, previous] if previous else [binary, binary]
            for index, exe in enumerate(steps):
                result = subprocess.run([exe, *cmd[1:]], cwd=root, env={"LANG": "C"},
                                        capture_output=True, timeout=10)
                if closed_window_end() != end:
                    break
                require(result.returncode == 0, f"monitor failed: {result.stderr!r}")
                for data in (result.stdout, result.stderr, db.read_bytes()):
                    for marker in (b"/orders/", b"/catalog/", b"/returns/", b"/pay/", b"/review/", b"/lookup/", b"fixture-secret"):
                        require(marker not in data, "private path or query leaked")
                report = json.loads(result.stdout)
                verify(report, index == 0)
                verify_diagnosis(report, rca)
                sizes.append(db.stat().st_size)
                if previous and index == 1:
                    # Switching sampling mode requires a separate database.
                    mismatch = subprocess.run([binary, *cmd[1:], "--discovery-rca"], cwd=root,
                                              env={"LANG": "C"}, capture_output=True, timeout=10)
                    require(mismatch.returncode != 0 and not mismatch.stdout, "mixed history scopes")
            else:
                if previous:
                    print("PASS  legacy history, upgrade, RCA scope isolation and rollback")
                    return
                if attempt:
                    print("PASS  restart after window boundary; rerun for clean resource measurements")
                    return
                usage = resource.getrusage(resource.RUSAGE_CHILDREN)
                # ru_maxrss is bytes on Darwin and KiB on Linux. This is a
                # high-water mark, not a sum or the RSS of the Python runner.
                peak = usage.ru_maxrss if sys.platform == "darwin" else usage.ru_maxrss * 1024
                print(json.dumps(dict(rca=rca, runs=len(steps), history_bytes=sizes,
                                      history_delta_bytes=sizes[-1] - sizes[0],
                                      child_cpu_ms=round((usage.ru_utime + usage.ru_stime) * 1000, 3),
                                      peak_child_rss_bytes=peak)))
                print("PASS  CRI discovery, baselines, privacy and restart deduplication")
                return
    raise RuntimeError("clock crossed a five-minute boundary on both attempts")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--rca", action="store_true", help="verify local RCA with a fresh database")
    modes.add_argument("--previous", type=Path, help="exercise an upgrade from a trusted v0.8.0 binary")
    args = parser.parse_args()
    exercise(args.binary.resolve(), args.rca, args.previous.resolve() if args.previous else None)
