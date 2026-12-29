"""Offline casebook acceptance for Linux and macOS. Only temporary synthetic inputs."""

import argparse
from collections import Counter
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import statistics
import subprocess
import sys
import tempfile
import time

DATA = Path(__file__).resolve().parents[1] / "examples/casebook/eval"
BOOK = DATA / "cases.json"


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def score(query, hits, scopes):
    """Compare to independently specified, ordered ID@revision labels."""
    expected = query["expected"]
    actual = [f"{hit['id']}@{hit['revision']}" for hit in hits]
    overlap = set(expected).intersection(actual[:3])
    scope = (query["env"], query["service"])
    leaks = sum(hit["id"] in scopes and scopes[hit["id"]] != scope for hit in hits)
    return Counter(
        queries=1, positives=int(bool(expected)), negatives=int(not expected),
        hit_at_3=int(bool(overlap)), missed_queries=int(bool(expected) and not overlap),
        abstained=int(not expected and not actual), expected=len(expected),
        returned=len(actual), wrong=len(actual) - len(overlap),
        missed=len(expected) - len(overlap), scope_leaks=leaks,
        exact=int(expected == actual),
    )


def evaluate(binary):
    cases = json.loads(BOOK.read_text())["cases"]
    scopes = {r["id"]: (r["environment"], r["service"]) for r in cases}
    revisions = {f"{r['id']}@{r['revision']}" for r in cases}
    queries = json.loads((DATA / "queries.json").read_text())
    require(len(queries) == len({q["name"] for q in queries}) == 16, "incomplete query set")
    totals, failures = Counter(), []
    for q in queries:
        expected = q["expected"]
        require(len(expected) <= 3 and len(set(expected)) == len(expected)
                and set(expected) <= revisions, "invalid labels: " + q["name"])
        result = subprocess.run(
            [binary, "casebook", "search", "--file", BOOK, "--env", q["env"],
             "--service", q["service"], "--as-of", q["at"], "--signals", q["signals"]],
            env={"LANG": "C"}, capture_output=True, check=True, timeout=10)
        report = json.loads(result.stdout)
        hits = report["historical_cases"]
        require(report["root_cause"] == "unknown" and isinstance(hits, list), q["name"])
        counts = score(q, hits, scopes)
        totals.update(counts)
        if not counts["exact"] or counts["scope_leaks"]:
            failures.append(q["name"])
    require(totals["positives"] and totals["negatives"], "both label classes required")
    print(json.dumps({"retrieval": totals, "failures": failures}, sort_keys=True), flush=True)
    require(not failures, "unexpected retrieval results")


def run(cmd, directory, reject=False):
    # wait4 reports just this process. RUSAGE_CHILDREN would mix both modes
    # and all earlier searches into the peak resident set size.
    with tempfile.TemporaryFile() as out, tempfile.TemporaryFile() as err:
        with subprocess.Popen(cmd, cwd=directory, env={"LANG": "C"}, stdout=out, stderr=err) as child:
            deadline = time.monotonic() + 10
            while True:
                pid, status, usage = os.wait4(child.pid, os.WNOHANG)
                if pid:
                    child.returncode = os.waitstatus_to_exitcode(status)
                    break
                if time.monotonic() >= deadline:
                    child.kill()
                    raise RuntimeError("monitor timed out")
                time.sleep(0.002)
        out.seek(0)
        err.seek(0)
        if reject:
            require(child.returncode == 1 and not out.read() and "监控历史库" in err.read().decode(),
                    "mixed journal scope was not rejected")
            return
        require(child.returncode == 0, "monitor failed: " + err.read().decode())
        report = json.load(out)
    cpu_ms = (usage.ru_utime + usage.ru_stime) * 1000
    rss = usage.ru_maxrss * (1 if sys.platform == "darwin" else 1024)
    return report, cpu_ms, rss


def end_time():
    now = datetime.now(timezone.utc)
    return now.replace(minute=now.minute // 5 * 5, second=0, microsecond=0)


def write_fixture(log, end):
    stamp = (end - timedelta(minutes=1)).isoformat()
    with log.open("w") as out:
        for route, ms, status in [("checkout", 1800, 503), ("browse", 1200, 200), ("fast", 90, 200)]:
            for i in range(20):
                item = dict(message="request.done", method="GET", path=f"/{route}/{i}",
                            duration=ms, status=status)
                print(stamp, "stdout F", json.dumps(item), file=out)


def check_window(report, mode, changed):
    require(report["status"] == "alert" and report["changed"] is changed and
            report["ai_status"] == "disabled" and report["notify_status"] == "disabled",
            "unexpected alert transition or external integration")
    d = report["discovery"]
    require(d["state"] == "ready" and d["alert_count"] == 2 and len(d["routes"]) == 3 and
            d.pop("casebook_status", None) == mode, "unexpected discovery state")
    for row in d["routes"]:
        require(row["requests"] == 20, "sample count changed across restart")
        if row["status"] == "learning":
            require(row["p95_ms"] == 90 and "rca" not in row, "unexpected learning diagnosis")
            continue
        rca = row["rca"]
        require(rca["root_cause"] == "unknown" and "review" not in rca, "unverified diagnosis")
        recall = rca.pop("case_recall", None)
        if mode != "enabled":
            require(recall is None, "unexpected history")
        elif row["errors_5xx"]:
            refs = recall["references"]
            require(recall["status"] == "matched" and len(refs) == 1 and
                    refs[0]["id"] == "KB-1011" and refs[0]["revision"] == 1 and
                    not refs[0].get("cited"), "unexpected citation")
        else:
            require(recall == {"status": "no_match"}, "partial evidence matched")
    return report["signals"], d


def compare(binary, previous, directory, end, trial):
    log = directory / "requests.log"
    write_fixture(log, end)
    common = ["monitor", "--live", "--once", "--service", "edge", "--cri-follow",
              "--cri-file", log, "--archive-prefix", "rotated-", "--cri-discover",
              "--window", "5m", "--cri-request-message", "request.done",
              "--api-p95-ms", "1000", "--discovery-rca"]
    flags = ["--casebook", BOOK, "--casebook-env", "bench"]
    metrics = {}
    baseline = None
    modes = [("disabled", []), ("enabled", flags)]
    if trial % 2:
        modes.reverse()
    for mode, extra in modes:
        db = directory / (mode + ".db")
        args = [*common, "--history", db]
        cpu, peak, sizes = 0, 0, []
        for changed in (True, False):
            report, ms, rss = run([binary, *args, *extra], directory)
            facts = check_window(report, mode, changed)
            if baseline is None:
                baseline = facts
            require(facts == baseline, "alerts or evidence differ across modes or restart")
            cpu += ms
            peak = max(peak, rss)
            sizes.append(db.stat().st_size)
        metrics[mode] = dict(runs=2, cpu_ms=round(cpu, 3), peak_rss_bytes=peak, history_bytes=sizes)
        if trial:
            continue
        bad = [flags] if not extra else [[], [*flags[:-1], "stage"]]
        for mixed in bad:
            run([binary, *args, *mixed], directory, reject=True)
        report, _, _ = run([binary, *args, *extra], directory)
        require(check_window(report, mode, False) == baseline, "scope rejection damaged history")
    if previous and not trial:
        args = [*common, "--history", directory / "legacy.db"]
        old, _, _ = run([previous, *args], directory)
        new, _, _ = run([binary, *args], directory)
        require(check_window(old, None, True) == check_window(new, "disabled", False) == baseline,
                "legacy history changed or repeated an alert")
    return metrics


def sample(binary, previous, trial):
    for _ in range(2):
        end = end_time()
        with tempfile.TemporaryDirectory() as root:
            try:
                metrics = compare(binary, previous, Path(root), end, trial)
            except (RuntimeError, KeyError):
                if end_time() != end:
                    continue
                raise
            if end_time() == end:
                return metrics
    raise RuntimeError("crossed a five-minute window twice")


def exercise(binary, previous):
    evaluate(binary)
    trials = [sample(binary, previous, i) for i in range(6)]
    summary = {}
    for mode in ("disabled", "enabled"):
        rows = [t[mode] for t in trials]
        summary[mode] = dict(
            runs=sum(r["runs"] for r in rows),
            median_pair_cpu_ms=round(statistics.median(r["cpu_ms"] for r in rows), 3),
            peak_rss_bytes=max(r["peak_rss_bytes"] for r in rows),
            max_history_bytes=[max(r["history_bytes"][i] for r in rows) for i in (0, 1)])
    print(json.dumps({"monitor": summary, "pairs_per_mode": len(trials), "scope_rejections": 3,
                      "legacy_reuse": "passed" if previous else "skipped"}))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--previous", type=Path, help="trusted v0.9.0 binary for forward history reuse")
    args = parser.parse_args()
    exercise(args.binary.resolve(), args.previous.resolve() if args.previous else None)
