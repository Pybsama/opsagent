"""Offline v0.6.0 → v0.7.0 CRI history upgrade and rollback smoke test."""

import argparse
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import subprocess
import tempfile
import time


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def exercise(old, new, root):
    log = root / "requests.log"
    history = root / "monitor.db"
    separate = root / "routes.db"
    # Finish well before a minute boundary. A closed minute is needed for
    # the first verdict, and the same minute must still be current on replay.
    now = time.time()
    if now % 60 > 40:
        time.sleep(61 - now % 60)
    stamp = datetime.now(timezone.utc).replace(second=0, microsecond=0) - timedelta(seconds=20)

    def append(path, count, duration):
        record = dict(message="request.done", method="POST", path=path,
                      status=200, duration=duration)
        with log.open("a", encoding="utf-8") as out:
            for _ in range(count):
                print(stamp.isoformat(), "stdout F", json.dumps(record), file=out)

    def run(binary, db, selectors, *, reject=False):
        cmd = [binary, "monitor", "--once", "--live", "--cri-follow",
               "--cri-file", log, "--archive-prefix", "archive-",
               "--service", "orders-api", "--history", db,
               "--cri-request-message", "request.done", "--window", "5m",
               "--api-p95-ms", "1500", *selectors]
        result = subprocess.run(cmd, cwd=root, env={"LANG": "C"}, capture_output=True,
                                encoding="utf-8", timeout=10)
        if reject:
            require(result.returncode == 1 and not result.stdout and "监控历史库" in result.stderr,
                    "changed scope should reject the existing history before reporting")
            return
        require(result.returncode == 0, "monitor failed: " + result.stderr)
        return json.loads(result.stdout)

    def verify_single(report, count, changed):
        stream = report["stream"]
        require(report["status"] == "alert" and report["changed"] is changed and
                stream["matched"] == count and stream["p95_ms"] == 1600 and
                stream["backlog_bytes"] == 0 and stream["history_gap"] is False,
                f"expected {count} requests, active alert, changed={changed}")

    append("/checkout", 20, 1600)
    append("/pay", 4, 120)
    single = ["--method", "POST", "--route", "/checkout"]
    routes = ["--cri-routes", "checkout=POST /checkout,pay=POST /pay"]
    verify_single(run(old, history, single), 20, True)
    backup = history.read_bytes()  # The previous one-shot process has exited.
    verify_single(run(new, history, single + ["--cri-min-requests", "1"]), 20, False)
    append("/checkout", 2, 1600)
    verify_single(run(new, history, single), 22, False)
    print("PASS  Upgrade preserves 20 requests and resumes at the next 2")

    run(new, history, routes, reject=True)
    run(new, history, single + ["--cri-min-requests", "2"], reject=True)
    verify_single(run(new, history, single), 22, False)
    print("PASS  Invalid scope changes leave the original history usable")

    history.write_bytes(backup)
    verify_single(run(old, history, single), 22, False)
    print("PASS  The old binary resumes from its own backup")

    first = run(new, separate, routes)
    second = run(new, separate, ["--cri-routes", "pay=POST /pay,checkout=POST /checkout"])
    for report, changed in ((first, True), (second, False)):
        counts = {r["route_label"]: r["stream"]["matched"] for r in report["cri_routes"]}
        require(report["changed"] is changed and counts == {"checkout": 22, "pay": 4},
                "reordering routes changed counts or repeated a transition")
    print("PASS  Reordering preserves both counts and avoids a repeated transition")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("previous", type=Path, help="verified v0.6.0 executable")
    parser.add_argument("current", type=Path, help="verified v0.7.0 executable")
    args = parser.parse_args()
    if args.previous.samefile(args.current) or args.previous.read_bytes() == args.current.read_bytes():
        parser.error("provide two different release binaries")
    with tempfile.TemporaryDirectory() as directory:
        exercise(args.previous.resolve(), args.current.resolve(), Path(directory))
