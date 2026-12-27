"""Exercise real tail processes against bounded, synthetic CRI file generations."""
import argparse
from bisect import bisect_right
from collections import Counter
import json
import os
from pathlib import Path
import signal
import subprocess
import tempfile
from time import monotonic, sleep

SCENARIOS = ("control", "drained", "rename", "recreate", "truncate", "backlog", "offline")
WIDTH, RATE, HZ = 160, 5000, 20
CYCLES = 6
STAMP = "2026-01-08T01:31:00."
ENV = {"GOMAXPROCS": "2", "LANG": "C"}


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def record(seq):
    # The CLI reports aggregate time bounds, not seq. Encode the same global
    # serial in microseconds so the two bounds identify each contiguous batch.
    line = (f'{STAMP}{seq:06d}Z stdout F {{"message":"request.done","method":"POST",'
            f'"path":"/checkout","duration":120,"status":{503 if seq % 100 == 0 else 200},'
            f'"seq":{seq}}}').encode()
    return line.ljust(WIDTH - 1) + b"\n"


def coverage(total, intervals):
    """Return inclusive missing ranges and repeated row count independently."""
    end = repeats = 0
    missing = []
    for first, last in sorted(intervals):
        require(1 <= first <= last <= total, "reported range outside input")
        if first > end + 1:
            missing.append([end + 1, first - 1])
        repeats += max(0, min(end, last) - first + 1)
        end = max(end, last)
    if end < total:
        missing.append([end + 1, total])
    return missing, repeats


def audit(reports, boundaries, budget):
    # boundaries = [0, cumulative rows at each replacement, total rows].
    intervals, batches, gaps = [], [], Counter()
    limit_hits = 0
    for b in reports:
        start, end = b["start_offset"], b["end_offset"]
        reader = b["reader"]
        require(b["source"] == "cri" and not b["partial"]
                and 0 <= start <= end and end - start <= budget
                and start % WIDTH == end % WIDTH == 0, "invalid byte range")
        gap = b.get("gap")
        if gap:
            require(start == 0 and reader["checkpoint_state"] == "reset", "bad reset")
            gaps[gap] += 1
        if end == start:
            require(b["result"] is None and not b["more"], "bad idle poll")
            continue
        r = b["result"]
        count = (end - start) // WIDTH
        require(count == r["lines"] == r["matched"], "wrong batch count")
        stamp = r["start"]
        require(stamp.startswith(STAMP) and stamp.endswith("Z"), "unexpected first timestamp")
        first = int(stamp[len(STAMP):-1].ljust(6, "0"))
        last = first + count - 1
        require(r["end"] == f"{STAMP}{last:06d}001Z"
                and r["errors_5xx"] == last // 100 - (first - 1) // 100,
                "timestamp or 503 marker mismatch")
        generation = bisect_right(boundaries, first - 1) - 1
        require(0 <= generation < len(boundaries) - 1, "unknown generation")
        base = boundaries[generation]
        snapshot = reader["snapshot_bytes"]
        require(first == base + start // WIDTH + 1
                and end <= snapshot <= (boundaries[generation + 1] - base) * WIDTH
                and reader["backlog_bytes"] == snapshot - end, "offset disagrees with generation")
        intervals.append((first, last))
        limit_hits += reader["state"] == "batch_limit"
        batches.append([generation, first, last, start, end, snapshot, gap])
    missing, repeats = coverage(boundaries[-1], intervals)
    lost = sum(b - a + 1 for a, b in missing)
    return dict(written=boundaries[-1], matched=sum(b - a + 1 for a, b in intervals),
                unique=boundaries[-1] - lost, missing=lost, missing_ranges=missing,
                duplicates=repeats, complete=not lost and not repeats, gaps=dict(gaps),
                batch_limit_hits=limit_hits, batches=batches,
                batch_columns=["generation", "first_seq", "last_seq", "start_offset",
                               "end_offset", "snapshot_bytes", "gap"])


def rotate(path, stream, scenario, index):
    old = os.fstat(stream.fileno())
    if scenario == "truncate":
        stream.truncate(0)
        stream.seek(0)
        return stream
    if scenario == "recreate":
        # Keep the unlinked descriptor open until creation to prevent inode reuse.
        path.unlink()
    else:
        path.rename(path.with_name(f"archive-{index}"))
    new = path.open("xb", buffering=0)
    stream.close()
    require(not os.path.samestat(old, os.fstat(new.fileno())), "file identity unchanged")
    return new


def run(binary, scenario, root):
    log = root / "active.log"
    output = root / "reports.jsonl"
    budget = 320000 if scenario == "backlog" else 1 << 20
    cmd = [binary, "tail", "--source", "cri", "--service", "orders-api",
           "--file", log, "--checkpoint", root / "cursor", "--cri-request-message",
           "request.done", "--method", "POST", "--route", "/checkout"]
    if scenario == "backlog":
        cmd += ["--max-bytes", str(budget)]

    def launch():
        with output.open("ab") as sink:
            return subprocess.Popen(cmd + ["--every", "5s"], env=ENV, stdout=sink)

    def shutdown(proc):
        require(proc.poll() is None, "tail exited before scheduled shutdown")
        proc.send_signal(signal.SIGINT)
        require(proc.wait(timeout=5) == 0, "tail shutdown failed")

    written, worst = 0, 0
    boundaries = [0]
    stream = log.open("xb", buffering=0)
    proc = launch()
    try:
        deadline = monotonic() + 5
        while not output.read_bytes().endswith(b"\n"):
            require(proc.poll() is None and monotonic() < deadline, "initial poll failed")
            sleep(0.01)
        start = monotonic()
        for tick in range(1, 10 * HZ * CYCLES + 1):
            phase = (tick - 1) % (10 * HZ) + 1
            pause = scenario == "drained" and 4 * HZ < phase <= 8 * HZ
            count = 0 if pause else RATE // HZ
            data = b"".join(record(i) for i in range(written + 1, written + count + 1))
            due = start + tick / HZ
            sleep(max(0, due - monotonic()))
            require(proc is None or proc.poll() is None, "reader stopped during write")
            if count:
                require(stream.write(data) == count * WIDTH, "short append")
                written += count
            worst = max(worst, monotonic() - due)

            if scenario == "offline" and phase == 7 * HZ:
                shutdown(proc)
                proc = None
            if (scenario != "control" and phase == 8 * HZ) or (
                    scenario == "offline" and phase == 7 * HZ + HZ // 2):
                require(log.stat().st_size == (written - boundaries[-1]) * WIDTH, "bad file size")
                boundaries.append(written)
                stream = rotate(log, stream, scenario, len(boundaries) - 1)
            if scenario == "offline" and phase == 9 * HZ:
                proc = launch()

        elapsed = monotonic() - start
        boundaries.append(written)
        final = (written - boundaries[-2]) * WIDTH
        require(log.stat().st_size == final and worst < 0.5, "writer missed schedule or size")
        # An empty poll following the final output confirms its checkpoint committed.
        deadline = monotonic() + 45
        while True:
            raw = output.read_bytes()
            if raw.endswith(b"\n"):
                last = json.loads(raw.splitlines()[-1])
                if last["start_offset"] == last["end_offset"] == final and last["result"] is None:
                    break
            require(proc.poll() is None and monotonic() < deadline, "final drain failed")
            sleep(0.1)
        shutdown(proc)
        restart = json.loads(subprocess.check_output(cmd, env=ENV, timeout=10))
        require(restart["result"] is None and restart["start_offset"] == restart["end_offset"] == final
                and not restart.get("gap") and restart["reader"]["checkpoint_state"] == "resumed",
                "unexpected replay or reset after restart")
    finally:
        stream.close()
        if proc is not None and proc.poll() is None:
            proc.kill()
            proc.wait()

    result = audit([json.loads(s) for s in output.read_bytes().splitlines()], boundaries, budget)
    result.update(scenario=scenario, rotations=len(boundaries) - 2, boundaries=boundaries,
                  active_rps=RATE, write_s=round(elapsed, 4), mean_rps=round(written / elapsed, 2),
                  max_late_ms=round(worst * 1000, 2), line_bytes=WIDTH, max_bytes=budget,
                  restart_empty=True, offline_stops=CYCLES if scenario == "offline" else 0)
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("scenario", choices=SCENARIOS)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as directory:
        result = run(args.binary.resolve(), args.scenario, Path(directory))
    print(json.dumps(result))
    # These are measurement runs. Report skipped tails explicitly, but fail
    # unexpected corruption, missing control records, or a missed exercise.
    expected = {} if args.scenario == "control" else {
        "truncated" if args.scenario == "truncate" else "rotated": CYCLES}
    require(result["gaps"] == expected and not result["duplicates"], "unexpected resets or replay")
    if args.scenario in ("control", "drained"):
        require(result["complete"], "missing rows in a lossless control")
    if args.scenario == "backlog":
        require(result["batch_limit_hits"] > 0, "reader never exhausted the round budget")
    for _, last in result["missing_ranges"]:
        require(last in result["boundaries"][1:-1], "missing rows outside a rotation boundary")
