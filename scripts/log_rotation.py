"""Exercise real tail processes against bounded, synthetic CRI file generations."""
import argparse
from bisect import bisect_right
from collections import Counter
from contextlib import ExitStack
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


def history(reports, restart):
    """Check that once reported, a history gap survives every poll and restart."""
    flagged = False
    reasons = set()
    archived = 0
    for report in [*reports, restart]:
        reader = report["reader"]
        require(reader["file_role"] in ("active", "archive"), "invalid file role")
        if reader["file_role"] == "archive":
            archived += (report["end_offset"] - report["start_offset"]) // WIDTH
        require(type(reader["history_gap"]) is bool, "missing history gap indicator")
        require(not flagged or reader["history_gap"], "history gap cleared without intervention")
        flagged = reader["history_gap"]
        if reader.get("gap_reason"):
            reasons.add(reader["gap_reason"])
    return dict(archive_rows=archived, history_gap=flagged, gap_reasons=sorted(reasons),
                restart_history_gap=restart["reader"]["history_gap"])


def at_final(report, final, current):
    return (report["start_offset"] == report["end_offset"] == final
            and report["result"] is None and not report.get("gap")
            and (not current or report["reader"]["file_role"] == "active"))


class Reader:
    def __init__(self, binary, log, directory, budget, current):
        directory.mkdir(mode=0o700)
        self.current = current
        self.output = directory / "reports.jsonl"
        self.cmd = [binary, "tail", "--source", "cri", "--service", "orders-api",
                    "--file", log, "--checkpoint", directory / "cursor", "--cri-request-message",
                    "request.done", "--method", "POST", "--route", "/checkout"]
        if budget != 1 << 20:
            self.cmd += ["--max-bytes", str(budget)]
        if current:
            self.cmd += ["--archive-prefix", "archive-"]
        self.proc = None

    def launch(self):
        with self.output.open("ab") as sink:
            self.proc = subprocess.Popen(self.cmd + ["--every", "5s"], env=ENV, stdout=sink)

    def shutdown(self):
        require(self.proc.poll() is None, "tail exited before scheduled shutdown")
        self.proc.send_signal(signal.SIGINT)
        require(self.proc.wait(timeout=5) == 0, "tail shutdown failed")
        self.proc = None

    def close(self):
        if self.proc is not None and self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()

    def finish(self, boundaries, budget):
        final = (boundaries[-1] - boundaries[-2]) * WIDTH
        # Equal file sizes recur. Require the very last sequence followed by
        # an empty active-file poll before checking the persisted cursor.
        deadline = monotonic() + 160
        while True:
            require(self.proc.poll() is None and monotonic() < deadline, "final drain failed")
            raw = self.output.read_bytes()
            if raw.endswith(b"\n"):
                lines = raw.splitlines()
                if at_final(json.loads(lines[-1]), final, self.current):
                    reports = [json.loads(s) for s in lines]
                    latest = next((b for b in reversed(reports) if b["result"]), None)
                    if latest and latest["result"]["end"] == f"{STAMP}{boundaries[-1]:06d}001Z":
                        break
            sleep(0.1)
        self.shutdown()
        restart = json.loads(subprocess.check_output(self.cmd, env=ENV, timeout=10))
        require(at_final(restart, final, self.current)
                and restart["reader"]["checkpoint_state"] == "resumed",
                "unexpected replay or reset after restart")
        result = audit(reports, boundaries, budget)
        result["restart_empty"] = True
        if self.current:
            result.update(history(reports, restart))
        return result


def run(binary, baseline, scenario, root):
    log = root / "active.log"
    budget = 320000 if scenario == "backlog" else 1 << 20
    readers = {
        "baseline": Reader(baseline, log, root / "before", budget, False),
        "current": Reader(binary, log, root / "after", budget, True),
    }
    written, worst = 0, 0
    boundaries = [0]
    with ExitStack() as stack:
        stream = log.open("xb", buffering=0)
        stack.callback(lambda: stream.close())
        for reader in readers.values():
            stack.callback(reader.close)
            reader.launch()
        deadline = monotonic() + 5
        for reader in readers.values():
            while not reader.output.read_bytes().endswith(b"\n"):
                require(reader.proc.poll() is None and monotonic() < deadline, "initial poll failed")
                sleep(0.01)
        start = monotonic()
        for tick in range(1, 10 * HZ * CYCLES + 1):
            phase = (tick - 1) % (10 * HZ) + 1
            pause = scenario == "drained" and 4 * HZ < phase <= 8 * HZ
            count = 0 if pause else RATE // HZ
            data = b"".join(record(i) for i in range(written + 1, written + count + 1))
            due = start + tick / HZ
            sleep(max(0, due - monotonic()))
            for reader in readers.values():
                require(reader.proc is None or reader.proc.poll() is None, "reader stopped during write")
            if count:
                require(stream.write(data) == count * WIDTH, "short append")
                written += count
            worst = max(worst, monotonic() - due)

            if scenario == "offline" and phase == 7 * HZ:
                for reader in readers.values():
                    reader.shutdown()
            if (scenario != "control" and phase == 8 * HZ) or (
                    scenario == "offline" and phase == 7 * HZ + HZ // 2):
                require(log.stat().st_size == (written - boundaries[-1]) * WIDTH, "bad file size")
                boundaries.append(written)
                stream = rotate(log, stream, scenario, len(boundaries) - 1)
            if scenario == "offline" and phase == 9 * HZ:
                for reader in readers.values():
                    reader.launch()

        elapsed = monotonic() - start
        boundaries.append(written)
        final = (written - boundaries[-2]) * WIDTH
        require(log.stat().st_size == final and worst < 0.5, "writer missed schedule or size")
        results = {name: reader.finish(boundaries, budget) for name, reader in readers.items()}
    return dict(scenario=scenario, rotations=len(boundaries) - 2, boundaries=boundaries,
                active_rps=RATE, write_s=round(elapsed, 4), mean_rps=round(written / elapsed, 2),
                max_late_ms=round(worst * 1000, 2), line_bytes=WIDTH, max_bytes=budget,
                offline_stops=CYCLES if scenario == "offline" else 0, **results)


def check(result):
    scenario = result["scenario"]
    before, after = result["baseline"], result["current"]
    # The old binary only observes one replacement per shutdown. The new
    # reader can observe more generations while recovering offline archives.
    expected = {} if scenario == "control" else {
        "truncated" if scenario == "truncate" else "rotated": CYCLES}
    require(before["gaps"] == expected and not before["duplicates"], "baseline reset or replay")
    if scenario in ("control", "drained"):
        require(before["complete"], "missing rows in a lossless control")
    if scenario == "backlog":
        require(before["batch_limit_hits"] > 0, "reader never exhausted the round budget")
    for _, last in before["missing_ranges"]:
        require(last in result["boundaries"][1:-1], "baseline gap outside a rotation boundary")

    require(not after["duplicates"], "replayed rows after recovery")
    if scenario == "truncate":
        require(after["history_gap"], "truncation risk went unreported")
    else:
        require(after["complete"], "recoverable records left unread")
    require(not after["missing"] or after["history_gap"], "silent history gap")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("scenario", choices=SCENARIOS)
    parser.add_argument("--baseline", type=Path, required=True)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as directory:
        result = run(args.binary.resolve(), args.baseline.resolve(), args.scenario, Path(directory))
    print(json.dumps(result))
    check(result)
