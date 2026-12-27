"""Ten-minute, Linux-only integration run with a local, synthetic CRI stream."""

import argparse
from contextlib import ExitStack
from datetime import datetime
import http.client
import json
import math
import os
from pathlib import Path
import signal
import socket
import statistics
import subprocess
import tempfile
from time import monotonic, sleep, time

from monitor_fixture import ROUTES, WIDTH, block
from monitor_oracle import LABELS, check_round, expected_minute
from tail_soak import ENV, SAMPLE, complete_lines, metrics, require, stop

SECONDS = 600
TICKS = 20
ROWS = 100


def command(binary, root):
    return [binary, "monitor", "--live", "--service", "orders-api",
            "--cri-follow", "--cri-file", root / "orders.log",
            "--cri-request-message", "request.done", "--cri-routes", ROUTES,
            "--window", "5m", "--api-p95-ms", "1500", "--cri-min-requests", "10",
            "--archive-prefix", "archive-", "--history", root / "history.db"]


def relative_end(stamp, start):
    end = datetime.fromisoformat(stamp.replace("Z", "+00:00")).timestamp() - start
    require(end % 60 == 0 and 0 <= end <= SECONDS, "unexpected minute boundary")
    return int(end // 60)


def check_trend(points, start, end):
    require(len(points) == end + 1, "incomplete minute history")
    for i, point in enumerate(points):
        require(relative_end(point["end"], start) == i, "wrong minute in history")
        expected = expected_minute(i - 1)
        require(point["routes"] == [expected[k] for k in LABELS], f"minute {i}: history mismatch")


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


def check_restart(cmd, db, port, before):
    # The minimum-volume route deliberately leaves --once incomplete.
    again = subprocess.run(cmd + ["--once"], capture_output=True, env=ENV, timeout=15)
    require(again.returncode == 1, "expected incomplete singleton on restart")
    check_round(json.loads(again.stdout), 10, False)
    with ExitStack() as stack:
        child = subprocess.Popen([cmd[0], "dashboard", "--history", db, "--port", str(port)],
                                 env=ENV, stdout=subprocess.DEVNULL)
        stack.callback(stop, child)
        for _ in range(80):
            require(child.poll() is None, "read-only dashboard exited")
            try:
                saved = dashboard(port)
                break
            except ConnectionRefusedError:
                sleep(.05)
        else:
            raise RuntimeError("read-only dashboard did not start")
        require("latest" not in saved and saved["cri_trend"] == before["cri_trend"] and
                saved["incidents"] == before["incidents"], "restart changed history")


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


def run(binary):
    with ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory()))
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
        # Wait for a real UTC boundary so every closed minute has a known population.
        start = math.ceil((time() + 1) / 60) * 60
        require(log.write(block(start, -1, 0)) == WIDTH * ROWS, "short seed")
        epoch = monotonic() + (start - time())
        sleep(max(0, epoch - monotonic()))
        child = subprocess.Popen(cmd + ["--every", "5s", "--dashboard", str(port)],
                                 env=dict(ENV, OPSAGENT_SOAK_FD=str(probe.fileno())),
                                 stdout=out, pass_fds=(probe.fileno(),))
        stack.callback(stop, child)
        samples, rounds, transitions = [], [], []
        last, seen = -1, None
        written, late = 0, 0
        # Tick timestamps are within the open minute. Leave a short margin
        # before each boundary so the final block arrives before window close.
        for tick in range(SECONDS * TICKS + 30 * TICKS):
            due = epoch + tick / TICKS
            sleep(max(0, due - monotonic()))
            require(child.poll() is None, "monitor exited early")
            if tick < SECONDS * TICKS:
                data = block(start, tick // 1200, tick % 1200)
                require(log.write(data) == WIDTH * ROWS, "short append")
                written += ROWS
                late = max(late, monotonic() - due)
            for item in complete_lines(runtime):
                samples.append(metrics(child.pid, item, db))
            for report in complete_lines(reports):
                elapsed = round(1000 * (monotonic() - epoch))
                routes = report["cri_routes"]
                end = relative_end(routes[0]["samples"][0]["end"], start)
                require(end in (last, last + 1), "missed or reversed minute")
                check_round(report, end, end != last)
                stream = routes[0]["stream"]
                require(all(r["stream"][k] == stream[k] for r in routes
                            for k in ("backlog_bytes", "pending_files")), "different reader progress")
                seen = dashboard(port)
                require(seen["latest"] == report, "dashboard and CLI disagree")
                check_trend(seen["cri_trend"], start, end)
                if end != last:
                    print(f"end={end} samples={len(samples)} rows={written} "
                          f"events={len(seen['incidents'])}", flush=True)
                for r in routes:
                    if r["changed"]:
                        transitions.append([end, r["route_label"], r["status"]])
                rounds.append([elapsed, end, stream["backlog_bytes"], stream["pending_files"]])
                last = end
            if last == 10 and tick >= SECONDS * TICKS:
                break
        require(last == 10 and written == 1_200_000 and len(samples) >= 119, "incomplete exercise")
        require(len(seen["incidents"]) == 7 and len(transitions) == 7, "unexpected event count")
        require(rounds[-1][2:] == [0, 0], "final snapshot did not drain")
        child.send_signal(signal.SIGINT)
        require(child.wait(timeout=10) == 0, "monitor did not stop cleanly")
        check_restart(cmd, db, port, seen)
        ticks = os.sysconf("SC_CLK_TCK")
        return dict(start_epoch=start, seconds=SECONDS, written=written, seed=ROWS,
                    line_bytes=WIDTH, max_write_late_ms=round(late * 1000, 2),
                    clock_ticks=ticks, sample_columns=SAMPLE[:-1] + ["history_bytes"],
                    round_columns=["elapsed_ms", "end_minute", "backlog_bytes", "pending_files"],
                    runtime=summarize(samples, rounds, ticks), restart_verified=True,
                    transitions=transitions, samples=samples, rounds=rounds,
                    cri_trend=seen["cri_trend"])


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    args.output.write_text(json.dumps(run(args.binary.resolve())) + "\n")
