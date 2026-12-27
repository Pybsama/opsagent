"""Linux-only, bounded synthetic write load for independent OpsAgent readers."""
import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import selectors
import signal
import subprocess
import tempfile
from time import monotonic

WIDTH = 160
HZ = 20
SECONDS = 60
ENV = {"GOMAXPROCS": "2", "LANG": "C"}


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def record(i):
    line = (b'2026-01-08T01:31:00Z stdout F {"message":"request.done","method":"POST",'
            b'"path":"/checkout","duration":120,"status":%d,"seq":"%08d"}'
            % (503 if i % 100 == 0 else 200, i))
    return line.ljust(WIDTH - 1) + b"\n"


def validate(batch, previous, written, budget):
    end = batch["end_offset"]
    require(batch["source"] == "cri" and not batch.get("gap") and not batch["partial"],
            "unexpected source, file gap or partial record")
    require(batch["start_offset"] == previous * WIDTH and end % WIDTH == 0
            and 0 <= end - previous * WIDTH <= budget and end <= written * WIDTH,
            f"inconsistent offsets after row {previous}, end={end}, written={written}")
    rows = end // WIDTH
    count = rows - previous
    result = batch["result"]
    if count:
        require(result and result["matched"] == result["lines"] == count,
                f"invalid line count at row {rows}")
        require(result["errors_5xx"] == rows // 100 - previous // 100,
                f"invalid 5xx count at row {rows}")
    else:
        require(result is None and not batch["more"], "invalid empty poll")
    return rows


def sample(pid):
    proc = Path("/proc") / str(pid)
    stat = (proc / "stat").read_text().rsplit(")", 1)[1].split()
    seconds = (int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK")
    hwm = next(s for s in (proc / "status").read_text().splitlines()
               if s.startswith("VmHWM:"))
    return seconds, int(hwm.split()[1])


def close_reader(process):
    if process.poll() is None:
        process.kill()
    process.wait()
    process.stdout.close()


class Reader:
    def __init__(self, stack, selector, binary, log, mib, variant):
        self.variant = variant
        private = log.parent / f"{variant}-{mib}"
        private.mkdir(mode=0o700)
        self.budget = mib << 20
        self.cmd = [binary, "tail", "--source", "cri", "--service", "orders-api",
                    "--file", log, "--checkpoint", private / "cursor",
                    "--cri-request-message", "request.done", "--method", "POST",
                    "--route", "/checkout"]
        if mib != 1:  # Exercise the real CLI default for the smaller reader.
            self.cmd += ["--max-bytes", str(self.budget)]
        # Immediate batches may arrive together. Buffered readline can hide the
        # next report from the selector until another write wakes it up.
        self.proc = subprocess.Popen(self.cmd + ["--every", "5s"], env=ENV,
                                     stdout=subprocess.PIPE, bufsize=0)
        stack.callback(close_reader, self.proc)
        selector.register(self.proc.stdout, selectors.EVENT_READ, self)
        self.rows = self.peak_lag = self.sum_lag = 0
        self.polls = []
        self.complete = False
        self.caught = None

    def read(self, written, start, stop, selector):
        line = self.proc.stdout.readline()
        now = monotonic()
        require(line, f"reader exited early ({self.budget} bytes)")
        batch = json.loads(line)
        before = self.rows
        self.rows = validate(batch, before, written, self.budget)
        if start is None:
            self.initial_cpu, _ = sample(self.proc.pid)
            return
        self.polls.append([round(now - start, 4), written, self.rows, batch["more"]])
        if stop is None or self.rows < written:
            return
        if self.caught is None:
            self.caught = now
            return
        # Output precedes checkpoint commit. Wait for another empty poll.
        require(before == written, "expected empty confirmation")
        self.cpu, self.peak_kib = sample(self.proc.pid)
        selector.unregister(self.proc.stdout)
        self.proc.send_signal(signal.SIGINT)
        require(self.proc.wait(timeout=5) == 0, "reader shutdown failed")
        restart = subprocess.check_output(self.cmd, env=ENV, timeout=10)
        validate(json.loads(restart), written, written, self.budget)
        self.complete = True

    def summary(self, start, stop):
        return dict(variant=self.variant, max_bytes=self.budget, matched=self.rows,
                    mean_pending=round(self.sum_lag / (SECONDS * HZ), 2),
                    total_cpu_s=round(self.cpu - self.initial_cpu, 3),
                    pending_at_stop=self.pending, peak_pending=self.peak_lag,
                    more_polls=sum(p[3] for p in self.polls),
                    drain_s=round(self.caught - stop, 4),
                    write_cpu_pct=round(100 * (self.write_cpu - self.initial_cpu)
                                        / (stop - start), 3),
                    drain_cpu_s=round(self.cpu - self.write_cpu, 3),
                    write_peak_kib=self.write_peak, peak_kib=self.peak_kib,
                    restart_empty=True, polls=self.polls)


def run(binary, rate, baseline=None):
    with ExitStack() as stack:
        log = Path(stack.enter_context(tempfile.TemporaryDirectory())) / "access.log"
        stream = stack.enter_context(log.open("ab", buffering=0))
        selector = stack.enter_context(selectors.DefaultSelector())
        variants = [("current", binary)]
        if baseline is not None:
            variants.insert(0, ("baseline", baseline))
        readers = [Reader(stack, selector, exe, log, mib, label)
                   for label, exe in variants for mib in (1, 8)]
        ready = set()
        deadline = monotonic() + 4
        while len(ready) < len(readers):
            require(monotonic() < deadline, "initial empty poll timed out")
            for key, _ in selector.select(0.1):
                key.data.read(0, None, None, selector)
                ready.add(key.data)

        written = 0
        block = rate // HZ
        worst = 0
        start = monotonic()
        for tick in range(1, SECONDS * HZ + 1):
            data = b"".join(record(i) for i in range(written + 1, written + block + 1))
            due = start + tick / HZ
            while monotonic() < due:
                for key, _ in selector.select(max(0, due - monotonic())):
                    key.data.read(written, start, None, selector)
            require(stream.write(data) == block * WIDTH, "short or misaligned append")
            stop = monotonic()
            worst = max(worst, stop - due)
            written += block
            for reader in readers:
                pending = written - reader.rows
                reader.peak_lag = max(reader.peak_lag, pending)
                reader.sum_lag += pending

        for reader in readers:
            reader.pending = written - reader.rows
            reader.write_cpu, reader.write_peak = sample(reader.proc.pid)
        actual = written / (stop - start)
        require(written == rate * SECONDS and log.stat().st_size == written * WIDTH,
                "writer size mismatch")
        require(abs(actual / rate - 1) < 0.02 and worst < 0.5, "writer missed pacing target")
        while not all(r.complete for r in readers):
            require(monotonic() - stop < 300, "drain timed out")
            for key, _ in selector.select(1):
                key.data.read(written, start, stop, selector)

        return dict(target_rps=rate, actual_rps=round(actual, 3), rows=written,
                    write_s=round(stop - start, 5), max_late_ms=round(worst * 1000, 3),
                    line_bytes=WIDTH, appends_per_s=HZ, gomaxprocs=2, every_s=5,
                    poll_columns=["elapsed_s", "written", "matched_total", "more"],
                    readers=[r.summary(start, stop) for r in readers])


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("rate", type=int, choices=[100, 1000, 5000])
    parser.add_argument("--baseline", type=Path, help="also run the pre-change CLI on the same stream")
    args = parser.parse_args()
    print(json.dumps(run(args.binary.resolve(), args.rate, args.baseline and args.baseline.resolve())))
