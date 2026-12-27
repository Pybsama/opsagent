"""Independent expectations for the eight-route CRI acceptance run."""

from datetime import datetime, timezone
import math

LABELS = ("cart", "catalog", "checkout", "lookup", "orders", "pay", "profile", "search")
LATENCY = "P95 达到绝对阈值"
HTTP = "业务结果导出中 5xx 比例偏高"


def expected_minute(i: int) -> dict:
    """Return all eight complete streamMinuteRow objects, including route_label."""
    if type(i) is not int or not -1 <= i < 120:
        raise ValueError("minute must be -1 through 119")
    if i >= 0:
        i %= 10
    blocks = 1 if i == -1 else 1200
    counts = dict.fromkeys(LABELS, 15 * blocks)
    counts["lookup"] = 1
    counts["search"] = 0 if i == 3 else 10 * blocks
    counts["orders"] += 10 * blocks - counts["search"] - 1

    rows = {}
    for label, matched in counts.items():
        slow = label == "lookup" or (label == "checkout" and i in (1, 2))
        errors = 3 * blocks if label == "pay" and i in (2, 3) else 0
        ms = (2100 if slow else 120) if matched else 0
        rows[label] = dict(route_label=label, state="ready" if matched else "idle",
                           matched=matched, slow_requests=matched if slow else 0,
                           errors_5xx=errors, p50_ms=ms, p95_ms=ms, p99_ms=ms)
    return rows


def _window(label, minutes):
    rows = [minute[label] for minute in minutes]
    latest = rows[-1]
    others = sum(row["matched"] for row in minutes[-1].values()) - latest["matched"]
    # Idle wins over old traffic even when the five-minute window is nonempty.
    if latest["state"] == "idle":
        rows = []
    n = sum(row["matched"] for row in rows)
    slow = sum(row["slow_requests"] for row in rows)
    errors = sum(row["errors_5xx"] for row in rows)

    def percentile(p):
        # Exact nearest rank with two possible latencies, weighted by requests.
        if not n:
            return 0
        return 120 if 100 * (n - slow) >= n * p else 2100

    stream = dict(state=latest["state"], matched=n, slow_requests=slow, errors_5xx=errors,
                  other_requests=others, min_requests=10, threshold_ms=1500, window_minutes=5,
                  history_gap=False, p95_ms=percentile(95), slow_rate=slow / n if n else None,
                  error_5xx_rate=errors / n if n else None)
    metrics = dict(matched=n, unknown=n, decidable=0, errors_5xx=errors,
                   p50_ms=percentile(50), p95_ms=percentile(95), p99_ms=percentile(99))
    return stream, metrics


def _transition(label, end, first):
    # The two checkout minutes leave the rolling window by end=8, the two
    # payment-error minutes by end=9. Recovery lasts exactly one report.
    if label == "lookup":
        return "incomplete", first and end == 0, []
    if label == "search" and end == 4:
        return "incomplete", first, []
    if label == "checkout" and 2 <= end < 8:
        return "alert", first and end == 2, [LATENCY]
    if label == "pay" and 3 <= end < 9:
        return "alert", first and end == 3, [HTTP]
    if first and end == {"checkout": 8, "pay": 9, "search": 5}.get(label):
        return "recovered", True, []
    return "ok", False, []


def _phase(end):
    if type(end) is not int or not 0 <= end <= 120:
        raise ValueError("end must be 0 through 120")
    # Only the seed causes lookup's first incomplete transition.
    return 0 if end == 0 else (end - 1) % 10 + 1


def expected_events(end: int) -> int:
    """Cumulative journal entries through this minute's first report."""
    _phase(end)
    # One seed and six changes per cycle. Each occurs in a different round.
    cycles, offset = divmod(end, 10)
    return 1 + 6 * cycles + sum(i <= offset for i in (2, 3, 4, 5, 8, 9))


def check_trend(points: list, start: int, end: int, *, partial=False) -> None:
    """Check UTC minute endpoints from max(0, end-59) through end, inclusive."""
    _phase(end)
    oldest = max(0, end - 59)
    if not isinstance(points, list) or len(points) != end - oldest + 1:
        raise RuntimeError(f"end={end}: wrong trend length")
    for i, point in enumerate(points, oldest):
        stamp = datetime.fromtimestamp(start + 60 * i, timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        rows = expected_minute(i - 1)
        if partial and i == end:
            for row in rows.values():
                row.update(state="partial", matched=0, p50_ms=0, p95_ms=0, p99_ms=0,
                           errors_5xx=0, slow_requests=0)
        if point != dict(end=stamp, routes=[rows[k] for k in LABELS]):
            raise RuntimeError(f"end={end}: incorrect trend point ending at minute {i}")


def check_round(report: dict, end: int, first: bool, *, partial=False, resuming=False) -> None:
    """Check a CLI report against the schedule. Raise RuntimeError on mismatch."""
    phase = _phase(end)
    if type(first) is not bool:
        raise ValueError("first must be a boolean")
    minutes = [expected_minute(i) for i in range(max(-1, end - 5), end)]

    def require(condition, field):
        if not condition:
            raise RuntimeError(f"end={end}, first={first}: unexpected {field}")

    def compare(actual, want, name):
        require(isinstance(actual, dict), name)
        for key, value in want.items():
            got = actual.get(key)
            if type(value) is float:
                ok = type(got) in (int, float) and 0 <= got <= 1 and math.isclose(
                    got, value, rel_tol=1e-12, abs_tol=1e-12)
            else:
                ok = type(got) is type(value) and got == value
            require(key in actual and ok, f"{name}.{key}")

    def incident(row, label, status, changed, signals):
        compare(row, dict(status=status, changed=changed, signals=signals,
                          ai_status="disabled", notify_status="disabled", sources=["cri"]), label)
        missing = ["cri"] if status == "incomplete" or label == "group" else []
        require(row.get("missing", []) == missing, label + ".missing")
        for key in ("ai", "alternative", "ai_provider", "ai_model", "ai_budget", "usage",
                    "last_alert_action", "open_notice", "pending"):
            require(key not in row, f"{label}.{key}")

    require(isinstance(report, dict), "report")
    routes = report.get("cri_routes")
    require(isinstance(routes, list) and len(routes) == len(LABELS), "route count")
    group_signals = []
    group_changed = False
    for label, row in zip(LABELS, routes):
        require(isinstance(row, dict) and row.get("route_label") == label, "route label")
        status, changed, signals = _transition(label, phase, first)
        if partial:
            status, changed, signals = "incomplete", True, []
        elif resuming:
            # All routes were incomplete. Idle and low-volume routes still
            # lack evidence, but their reason for being incomplete changed.
            changed = True
            if status == "ok":
                status = "recovered"
        incident(row, label, status, changed, signals)
        group_changed |= changed
        group_signals.extend(f"{label} · {signal}" for signal in signals)
        stream, metrics = _window(label, minutes)
        if partial:
            stream.update(state="partial", matched=0, slow_requests=0, errors_5xx=0,
                          p95_ms=0, slow_rate=None, error_5xx_rate=None, pending_files=0)
            del stream["other_requests"]
            require(row.get("stream", {}).get("other_requests", 0) == 0, label + ".other")
        compare(row.get("stream"), stream, label + ".stream")
        require(not row["stream"].get("gap_reason"), label + ".gap_reason")
        samples = row.get("samples")
        if stream["state"] in ("idle", "partial"):
            require("samples" in row and samples in (None, []), label + ".unexpected samples")
        else:
            require(isinstance(samples, list) and len(samples) == 1 and
                    isinstance(samples[0], dict) and samples[0].get("source") == "cri",
                    label + ".samples")
            compare(samples[0].get("metrics"), metrics, label + ".metrics")

    # Lookup stays below ten even after five full minutes, so the group
    # remains incomplete when there are no active alerts.
    incident(report, "group", "alert" if group_signals else "incomplete",
             group_changed, group_signals)
