"""Linux integration and endurance runs with a local, synthetic CRI stream."""

import argparse
from contextlib import ExitStack
from datetime import datetime
import http.client
import json
import math
import os
from pathlib import Path
import shutil
import signal
import socket
import statistics
import subprocess
import tempfile
from time import monotonic, sleep, time

from monitor_fixture import ROUTES, WIDTH, block
from monitor_oracle import LATENCY, check_round, check_trend, expected_events, expected_minute
from tail_soak import ENV, SAMPLE, complete_lines, metrics, require, stop

TICKS = 20
ROWS = 100


def command(binary, root):
    return [binary, "monitor", "--live", "--service", "orders-api",
            "--cri-follow", "--cri-file", root / "orders.log",
            "--cri-request-message", "request.done", "--cri-routes", ROUTES,
            "--window", "5m", "--api-p95-ms", "1500", "--cri-min-requests", "10",
            "--archive-prefix", "archive-", "--history", root / "history.db"]


def dashboard(port):
    # Use a direct loopback connection. Never inherit system HTTP proxies.
    client = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
    try:
        client.request("GET", "/api/incidents")
        response = client.getresponse()
        require(response.status == 200, "dashboard request failed")
        return json.loads(response.read(2 << 20))
    finally:
        client.close()


def summarize(samples, rounds, ticks):
    first, last = samples[0], samples[-1]
    duration = last[0] - first[0]
    require(duration > 0 and rounds, "insufficient runtime samples")
    return dict(cpu_pct=round(100000 * (last[1] - first[1]) / ticks / duration, 4),
                median_rss_kib=statistics.median(r[2] for r in samples),
                peak_rss_kib=max(r[3] for r in samples),
                peak_heap_bytes=max(r[6] for r in samples),
                peak_fds=max(r[4] for r in samples), peak_goroutines=max(r[5] for r in samples),
                peak_history_bytes=max(r[8] for r in samples),
                max_snapshot_backlog_bytes=max(r[2] for r in rounds),
                max_pending_files=max(r[3] for r in rounds))


def tick_block(start, tick):
    minute, index = divmod(tick, TICKS * 60)
    cycle, phase = divmod(minute, 10)
    return block(start + cycle * 600, phase, index)


def report_end(report, start, minutes):
    # Use sample boundaries, not the report publication time, which may
    # cross a minute boundary during a slow read. Cart is never idle.
    routes = report["cri_routes"]
    sample = (routes[0].get("samples") or [None])[0]
    require(sample is not None, f"cart sample missing: {routes[0]['stream']['state']}")
    stamp = sample["end"]
    require(all(s["end"] == stamp for r in routes for s in r["samples"] or []),
            "different minute boundaries")
    return minute_index(stamp, start, minutes)


def minute_index(stamp, start, minutes):
    delta = datetime.fromisoformat(stamp.replace("Z", "+00:00")).timestamp() - start
    require(delta % 60 == 0 and 0 <= delta <= minutes * 60, "unexpected minute boundary")
    return int(delta // 60)


class Audit:
    def __init__(self, start, minutes):
        self.start, self.minutes = start, minutes
        self.last = -1
        self.rounds = []
        self.transitions = []
        self.incidents = []
        self.trend = []
        self.pending = None
        self.partial_rounds = []

    def accept(self, report, seen, elapsed_ms):
        routes = report["cri_routes"]
        stream = routes[0]["stream"]
        partial = stream["state"] == "partial"
        if partial:
            # EOF can fall inside the writer's current 160-byte row. This
            # report has no samples. Its minute is in the dashboard trend.
            require(self.pending is None, "partial persisted across polls")
            require(0 < stream["backlog_bytes"] < WIDTH, "invalid partial length")
            end = minute_index(seen["cri_trend"][-1]["end"], self.start, self.minutes)
        else:
            end = report_end(report, self.start, self.minutes)
        require(end in (self.last, self.last + 1) and end >= 0, "missed or reversed minute")
        require(self.pending is None or end >= self.pending, "partial moved backwards")
        check_round(report, end, end != self.last, partial=partial)
        require(all(r["stream"][key] == stream[key] for r in routes
                    for key in ("backlog_bytes", "pending_files")), "different reader progress")
        require(partial or stream["backlog_bytes"] == stream["pending_files"] == 0,
                "complete report has pending bytes")
        require(seen["latest"] == report, "dashboard and CLI disagree")
        check_trend(seen["cri_trend"], self.start, end, partial=partial)
        if report["changed"]:
            self.incidents.insert(0, report)
            del self.incidents[100:]  # journal historyLimit, independent of the 60-minute chart
        self.transitions.extend([end, r["route_label"], r["status"]] for r in routes if r["changed"])
        if partial:
            self.partial_rounds.append(len(self.rounds))
        complete = self.last if partial else end
        changes = expected_events(complete) if complete >= 0 else 0
        require(len(self.transitions) == changes, f"end={end}: transition count")
        require(seen["incidents"] == self.incidents, f"end={end}: journal differs from transitions")
        self.rounds.append([elapsed_ms, end, stream["backlog_bytes"], stream["pending_files"]])
        self.trend = seen["cri_trend"]
        # Never advance the complete-minute watermark on a fragment.
        self.pending = end if partial else None
        if not partial:
            self.last = end


def check_restart(cmd, db, port, audit):
    # Lookup remains under the configured minimum even at steady state.
    again = subprocess.run(cmd + ["--once"], capture_output=True, env=ENV, timeout=15)
    require(again.returncode == 1, "expected incomplete singleton on restart")
    report = json.loads(again.stdout)
    require(report_end(report, audit.start, audit.minutes) == audit.minutes, "restart moved the window")
    check_round(report, audit.minutes, False)
    require(all(r["stream"]["backlog_bytes"] == r["stream"]["pending_files"] == 0
                for r in report["cri_routes"]), "restart did not resume at EOF")
    with ExitStack() as stack:
        child = subprocess.Popen([cmd[0], "dashboard", "--history", db, "--port", str(port)],
                                 env=ENV, stdout=subprocess.DEVNULL)
        stack.callback(stop, child)
        for _ in range(100):
            require(child.poll() is None, "read-only dashboard exited")
            try:
                saved = dashboard(port)
                break
            except ConnectionRefusedError:
                sleep(.05)
        else:
            raise RuntimeError("read-only dashboard did not start")
        require("latest" not in saved and saved["cri_trend"] == audit.trend and
                saved["incidents"] == audit.incidents, "restart changed history")


def check_fragment(binary):
    """Force a split at startup and another while checkout is already alerting."""
    with tempfile.TemporaryDirectory() as temp:
        root = Path(temp)
        cmd = command(binary, root) + ["--once"]
        now = time()
        if now % 60 > 45:
            sleep(61 - now % 60)
        start = int(time() // 60) * 60
        seed = block(start, -1, 0)
        split = 50 * WIDTH + 96

        def poll(chunk, partial=False):
            with (root / "orders.log").open("ab") as log:
                require(log.write(chunk) == len(chunk), "short probe write")
            p = subprocess.run(cmd, env=ENV, capture_output=True, timeout=5)
            require(p.returncode == 1, "expected incomplete fragment or low-volume route")
            report = json.loads(p.stdout)
            if partial:
                check_round(report, 0, False, partial=True)
            for row in report["cri_routes"]:
                stream = row["stream"]
                require(stream["backlog_bytes"] == (96 if partial else 0) and
                        stream["pending_files"] == 0, "fragment did not drain")
            return report

        poll(seed[:split], partial=True)
        check_round(poll(seed[split:]), 0, True)
        check_round(poll(b""), 0, False)

        # Backdate one slow checkout block into the same closed minute. The
        # next split must neither close this alert nor re-arm it on restart.
        alert = poll(block(start - 120, 1, 0))
        require(alert["changed"] and alert["status"] == "alert" and
                alert["signals"] == ["checkout · " + LATENCY], "probe did not open alert")
        poll(seed[:split], partial=True)
        resumed = poll(seed[split:])
        require(resumed["status"] == "alert" and not resumed["changed"] and
                resumed["signals"] == alert["signals"], "probe changed the active alert")
        counts = expected_minute(-1)
        require(len(alert["cri_routes"]) == len(resumed["cri_routes"]) == len(counts),
                "probe route count")
        for label, previous, row in zip(counts, alert["cri_routes"], resumed["cri_routes"]):
            require(row["route_label"] == previous["route_label"] == label and not row["changed"] and
                    row["status"] == previous["status"] and row["signals"] == previous["signals"],
                    "probe caused a spurious route transition")
            stream = row["stream"]
            require(stream["state"] == "ready" and not stream["history_gap"] and
                    stream["matched"] == 3 * counts[label]["matched"] and
                    stream["slow_requests"] == (15 if label == "checkout" else
                                                3 * counts[label]["slow_requests"]),
                    "probe did not reconcile completed rows")


def run(binary, minutes=10):
    require(minutes in (10, 60, 120), "expected 10, 60 or 120 minutes")
    check_fragment(binary)
    seconds = minutes * 60
    total = seconds * TICKS
    with ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        require(shutil.disk_usage(root).free > (total + 1) * ROWS * WIDTH + (256 << 20),
                "insufficient space for synthetic log")
        db = root / "history.db"
        cmd = command(binary, root)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        outputs = []
        for name in ("reports", "runtime"):
            outputs.extend(stack.enter_context((root / name).open(mode)) for mode in ("wb", "rb"))
        out, reports, probe, runtime = outputs
        log = stack.enter_context((root / "orders.log").open("wb", buffering=0))
        start = math.ceil((time() + 1) / 60) * 60
        require(log.write(block(start, -1, 0)) == WIDTH * ROWS, "short seed")
        audit, samples = Audit(start, minutes), []
        sleep(max(0, start - time()))
        epoch = monotonic()
        child = subprocess.Popen(cmd + ["--every", "5s", "--dashboard", str(port)],
                                 env=dict(ENV, OPSAGENT_SOAK_FD=str(probe.fileno())),
                                 stdout=out, pass_fds=(probe.fileno(),))
        stack.callback(stop, child)
        written, late = 0, 0
        for tick in range(total + 30 * TICKS):
            # Pace against the same UTC clock as the monitor. Recomputing the
            # deadline avoids accumulating scheduler and clock drift over hours.
            due = start + tick / TICKS
            sleep(max(0, due - time()))
            require(child.poll() is None, "monitor exited early")
            if tick < total:
                require(log.write(tick_block(start, tick)) == WIDTH * ROWS, "short append")
                written += ROWS
                late = max(late, time() - due)
                # Keep JSON decoding and dashboard requests away from the
                # last second of each minute. Polls are at least 5 s apart.
                if tick % (60 * TICKS) >= 59 * TICKS:
                    continue
            for item in complete_lines(runtime):
                samples.append(metrics(child.pid, item, db))
            for report in complete_lines(reports):
                elapsed = round(1000 * (monotonic() - epoch))
                previous = audit.last
                audit.accept(report, dashboard(port), elapsed)
                if previous != audit.last:
                    print(f"end={audit.last} samples={len(samples)} rows={written} "
                          f"events={len(audit.incidents)}", flush=True)
            if tick >= total and audit.last == minutes:
                break
        require(audit.last == minutes and written == total * ROWS and len(samples) >= seconds // 5 - 1,
                "incomplete exercise")
        require(audit.rounds[-1][2:] == [0, 0], "final snapshot did not drain")
        child.send_signal(signal.SIGINT)
        require(child.wait(timeout=10) == 0, "monitor did not stop cleanly")
        check_restart(cmd, db, port, audit)
        ticks = os.sysconf("SC_CLK_TCK")
        return dict(start_epoch=start, seconds=seconds, written=written, seed=ROWS,
                    line_bytes=WIDTH, max_write_late_ms=round(late * 1000, 2),
                    clock_ticks=ticks, sample_columns=SAMPLE[:-1] + ["history_bytes"],
                    round_columns=["elapsed_ms", "end_minute", "backlog_bytes", "pending_files"],
                    runtime=summarize(samples, audit.rounds, ticks), restart_verified=True,
                    fragment_probe_verified=True, partial_rounds=audit.partial_rounds,
                    transitions=audit.transitions, samples=samples, rounds=audit.rounds,
                    cri_trend=audit.trend)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--minutes", type=int, choices=(10, 60, 120), default=10)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    args.output.write_text(json.dumps(run(args.binary.resolve(), args.minutes)) + "\n")
