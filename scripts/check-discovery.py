"""Exercise automatic CRI route discovery offline, including a process restart."""

import argparse
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import subprocess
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


def exercise(binary):
    # Retry with fresh history only if the real clock crossed a window boundary.
    for _ in range(2):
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
            for changed in (True, False):
                result = subprocess.run(cmd, cwd=root, env={"LANG": "C"},
                                        capture_output=True, timeout=10)
                if closed_window_end() != end:
                    break
                require(result.returncode == 0, f"monitor failed: {result.stderr!r}")
                for data in (result.stdout, result.stderr, db.read_bytes()):
                    for marker in (b"/orders/", b"/catalog/", b"/returns/", b"/pay/", b"/review/", b"/lookup/", b"fixture-secret"):
                        require(marker not in data, "private path or query leaked")
                verify(json.loads(result.stdout), changed)
            else:
                print("PASS  CRI discovery, baselines, privacy and restart deduplication")
                return
    raise RuntimeError("clock crossed a five-minute boundary on both attempts")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    exercise(parser.parse_args().binary.resolve())
