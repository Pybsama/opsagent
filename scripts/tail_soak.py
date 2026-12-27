"""Linux tail soak: paced synthetic CRI, live rotations and a restart probe."""
import argparse
from contextlib import ExitStack
from datetime import datetime, timezone
import json
import math
import os
from pathlib import Path
import shutil
import signal
import statistics
import subprocess
import tempfile
from time import monotonic, sleep, time_ns

WIDTH, HZ, BLOCK = 160, 20, 100
ENV = {"GOMAXPROCS": "2", "LANG": "C"}
SAMPLE = ["elapsed_ms", "cpu_ticks", "rss_kib", "hwm_kib", "fds", "goroutines",
          "heap_bytes", "gc_cycles", "checkpoint_bytes"]
BATCH = ["elapsed_ms", "generation", "first", "last", "archive", "lag_ms",
         "oldest_lag_ms", "backlog_bytes", "written_at_report"]


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def stamp(ns):
    sec, fraction = divmod(ns, 10**9)
    prefix = datetime.fromtimestamp(sec, timezone.utc).strftime("%Y-%m-%dT%H:%M:%S")
    return (f"{prefix}.{fraction:09d}".rstrip("0").rstrip(".") + "Z")


def block(first, now_us):
    # A write is 100 ordered events spanning the preceding 99 microseconds.
    # Cache one formatted prefix per block except across second boundaries.
    sec = now_us // 10**6
    prefix = datetime.fromtimestamp(sec, timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.")
    lines = []
    for i in range(BLOCK):
        us = now_us - BLOCK + 1 + i
        ts = (f"{prefix}{us % 10**6:06d}Z" if us // 10**6 == sec else stamp(us * 1000))
        seq = first + i
        line = (f'{ts} stdout F {{"message":"request.done","method":"POST","path":"/checkout",'
                f'"duration":120,"status":{503 if seq % 100 == 0 else 200},"seq":{seq}}}').encode()
        lines.append(line.ljust(WIDTH - 1) + b"\n")
    return b"".join(lines)


def event_ns(seq, times):
    index, offset = divmod(seq - 1, BLOCK)
    return (times[index] - BLOCK + 1 + offset) * 1000


def metrics(pid, runtime, checkpoint):
    base = Path("/proc") / str(pid)
    stat = (base / "stat").read_text().rsplit(")", 1)[1].split()
    memory = {line.split(":")[0]: int(line.split()[1])
              for line in (base / "status").read_text().splitlines()
              if line.startswith(("VmRSS:", "VmHWM:"))}
    return [runtime["elapsed_ms"], int(stat[11]) + int(stat[12]),
            memory["VmRSS"], memory["VmHWM"], len(list((base / "fd").iterdir())),
            runtime["goroutines"], runtime["heap_bytes"], runtime["gc_cycles"],
            checkpoint.stat().st_size if checkpoint.exists() else 0]


def complete_lines(stream):
    while True:
        pos = stream.tell()
        line = stream.readline()
        if not line.endswith(b"\n"):
            stream.seek(pos)
            return
        yield json.loads(line)


class Audit:
    def __init__(self):
        self.times = []
        self.boundaries = [0]
        self.batches = []
        self.samples = []
        self.generation = 0
        self.matched = 0
        self.partial_polls = 0
        self.safe_since = None
        self.idle = False

    @property
    def written(self):
        return len(self.times) * BLOCK

    def accept(self, report, elapsed):
        r = report["reader"]
        gap = report.get("gap")
        require(report["source"] == "cri", "unexpected source")
        require(not r["history_gap"], f"historical gap at {self.matched}: {r.get('gap_reason')}")
        # A snapshot can cut through a concurrent append. Only an active
        # file may defer a fractional row. The next range must still join.
        if report["partial"]:
            require(r["file_role"] == "active" and r["state"] == "partial"
                    and not report["more"] and 0 < r["backlog_bytes"] < WIDTH,
                    f"invalid partial at {self.matched}: {r['file_role']} backlog={r['backlog_bytes']}")
            self.partial_polls += 1
            print(f"partial active snapshot at {elapsed:.3f}s: {r['backlog_bytes']} bytes pending",
                  flush=True)
        elif not report.get("more"):
            require(r["backlog_bytes"] == 0, "unexplained unread bytes")
        if gap:
            require(gap == "rotated" and r["checkpoint_state"] == "reset",
                    "unexpected reset")
            self.generation += 1
        gen = self.generation
        require(gen < len(self.boundaries), "extra rotation")
        base = self.boundaries[gen]
        start, end = report["start_offset"], report["end_offset"]
        snap = r["snapshot_bytes"]
        maximum = (self.boundaries[gen + 1] if gen + 1 < len(self.boundaries) else self.written)
        require(0 <= start <= end <= snap <= (maximum - base) * WIDTH
                and start % WIDTH == end % WIDTH == 0 and end - start <= 1 << 20
                and snap - end == r["backlog_bytes"], "bad snapshot range")
        first, last = base + start // WIDTH + 1, base + end // WIDTH
        require(first == self.matched + 1, "missing or repeated range")
        self.safe_since = elapsed if r["state"] == "caught_up" and r["file_role"] == "active" else None
        self.idle = first > last
        if self.idle:
            require(report["result"] is None and not report["more"], "invalid idle poll")
            return
        result = report["result"]
        require(result["lines"] == result["matched"] == last - first + 1
                and result["errors_5xx"] == last // 100 - (first - 1) // 100
                and result["start"] == stamp(event_ns(first, self.times))
                and result["end"] == stamp(event_ns(last, self.times) + 1),
                "counts, sequence bounds or HTTP 503 markers disagree")
        require(r["lag_status"] == "ok" and 0 <= r["lag_ms"] <= r["oldest_lag_ms"],
                "bad event clock")
        self.batches.append([round(elapsed * 1000), gen, first, last,
                             r["file_role"] == "archive", r["lag_ms"],
                             r["oldest_lag_ms"], r["backlog_bytes"], self.written])
        self.matched = last

    def collect(self, process, output, runtime, cursor, start):
        require(process.poll() is None, "reader exited during soak")
        for report in complete_lines(output):
            self.accept(report, monotonic() - start)
        for item in complete_lines(runtime):
            self.samples.append(metrics(process.pid, item, cursor))


def summarize(samples, batches, ticks):
    a, b = samples[0], samples[-1]
    require(b[0] > a[0] and batches, "insufficient samples")
    lag = sorted(row[5] for row in batches)
    return dict(cpu_pct=round(100000 * (b[1] - a[1]) / ticks / (b[0] - a[0]), 4),
                peak_rss_kib=max(row[3] for row in samples),
                median_rss_kib=statistics.median(row[2] for row in samples),
                peak_heap_bytes=max(row[6] for row in samples),
                peak_fds=max(row[4] for row in samples),
                peak_goroutines=max(row[5] for row in samples),
                lag_p95_ms=lag[math.ceil(.95 * len(lag)) - 1],
                oldest_lag_max_ms=max(row[6] for row in batches))


def stop(process):
    if process.poll() is None:
        process.kill()
    process.wait()


DURATIONS = (20, 3600, 7200)


def rotation_plan(seconds):
    if seconds not in DURATIONS:
        raise ValueError("unsupported soak duration")
    return [7] if seconds == 20 else list(range(30, seconds, 60))


def run(binary, seconds):
    plan = rotation_plan(seconds)
    with ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        require(shutil.disk_usage(root).free > seconds * HZ * BLOCK * WIDTH + (256 << 20),
                "insufficient space for temporary generations")
        log, cursor = root / "active.log", root / "cursor"
        stream = stack.enter_context(log.open("xb", buffering=0))
        out = stack.enter_context((root / "output").open("wb"))
        rt = stack.enter_context((root / "runtime").open("wb"))
        output = stack.enter_context((root / "output").open("rb"))
        runtime = stack.enter_context((root / "runtime").open("rb"))
        cmd = [binary, "tail", "--source", "cri", "--service", "orders-api",
               "--file", log, "--checkpoint", cursor, "--archive-prefix", "archive-",
               "--cri-request-message", "request.done", "--method", "POST", "--route", "/checkout"]
        child = subprocess.Popen(cmd + ["--every", "5s"], stdout=out, pass_fds=(rt.fileno(),),
                                 env=dict(ENV, OPSAGENT_SOAK_FD=str(rt.fileno())))
        stack.callback(stop, child)
        audit = Audit()
        origin = monotonic()
        while not (audit.samples and audit.idle and cursor.exists()):
            require(monotonic() - origin < 10, "reader or runtime probe not ready")
            audit.collect(child, output, runtime, cursor, origin)
            sleep(.01)

        # Rotate within the reader's five-second sleep, away from checkpoint
        # replacement. This measures sustained operation, not mid-commit races.
        rotations = []
        worst = 0
        start = monotonic()
        for tick in range(1, seconds * HZ + 1):
            due = start + tick / HZ
            sleep(max(0, due - monotonic()))
            audit.collect(child, output, runtime, cursor, start)
            t = monotonic() - start
            if (len(rotations) < len(plan) and t >= plan[len(rotations)]
                    and audit.safe_since is not None and 0.5 <= t - audit.safe_since <= 2.5):
                stream.close()
                audit.boundaries.append(audit.written)
                rotations.append(round(t, 3))
                log.rename(root / f"archive-{len(rotations)}")
                stream = stack.enter_context(log.open("xb", buffering=0))
                audit.safe_since = None
            now = time_ns() // 1000
            if audit.times:
                now = max(now, audit.times[-1] + BLOCK)
            data = block(audit.written + 1, now)
            require(stream.write(data) == WIDTH * BLOCK, "short append")
            audit.times.append(now)
            worst = max(worst, monotonic() - due)
            if tick % (300 * HZ) == 0:
                print(f"{t:.1f}s written={audit.written} matched={audit.matched} "
                      f"rotations={len(rotations)} samples={len(audit.samples)}", flush=True)

        end = monotonic()
        require(len(rotations) == len(plan), "missed scheduled rotation")
        while not (audit.idle and audit.matched == audit.written and audit.safe_since is not None):
            require(monotonic() - end < 120, "drain or confirmation timed out")
            audit.collect(child, output, runtime, cursor, start)
            sleep(.05)
        child.send_signal(signal.SIGINT)
        require(child.wait(timeout=10) == 0, "unclean reader exit")
        require(audit.generation == len(plan), "unexpected rotation count")
        final = (audit.written - audit.boundaries[-1]) * WIDTH
        restart = json.loads(subprocess.check_output(cmd, env=ENV, timeout=10))
        require(restart["result"] is None and restart["start_offset"] == restart["end_offset"] == final
                and not restart.get("gap") and restart["reader"]["checkpoint_state"] == "resumed"
                and not restart["reader"]["history_gap"], "checkpoint replay or gap")
        require(len(audit.samples) >= seconds // 5, "incomplete runtime telemetry")
        ticks = os.sysconf("SC_CLK_TCK")
        return dict(seconds=seconds, elapsed_s=round(end-start, 4), rate=audit.written/(end-start),
                    written=audit.written, matched=audit.matched, rotations=rotations,
                    boundaries=audit.boundaries, partial_polls=audit.partial_polls,
                    max_late_ms=round(worst*1000, 2),
                    archive_rows=sum(b[3]-b[2]+1 for b in audit.batches if b[4]),
                    missing=0, duplicates=0, history_gap=False, restart_empty=True,
                    line_bytes=WIDTH, clock_ticks=ticks, sample_columns=SAMPLE, batch_columns=BATCH,
                    runtime=summarize(audit.samples, audit.batches, ticks),
                    samples=audit.samples, batches=audit.batches)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--seconds", type=int, choices=DURATIONS, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    result = run(args.binary.resolve(), args.seconds)
    args.output.write_text(json.dumps(result) + "\n")
