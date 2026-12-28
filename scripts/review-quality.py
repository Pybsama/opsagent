"""Summarize discovery monitor JSONL from stdin. Agreement is not accuracy."""

import json
import sys


MAX_LINE_BYTES = 1 << 20  # Including the newline, when present.
AI_STATES = ("selected", "fallback", "disabled", "skipped", "budget")
ASSESSMENTS = ("aligned", "disagrees", "inconclusive")


def unique_object(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError
    return result


def reject_constant(_):
    # The standard decoder otherwise accepts NaN and Infinity.
    raise ValueError


def classify(record):
    status = record["ai_status"]
    routes = record["discovery"]["routes"]
    if status not in AI_STATES or not isinstance(routes, list):
        raise ValueError

    assessment = None
    for route in routes:
        if not isinstance(route, dict):
            raise ValueError
        rca = route.get("rca", {})
        if not isinstance(rca, dict):
            raise ValueError
        if "review" not in rca:
            continue
        review = rca["review"]
        if status != "selected" or assessment is not None or not isinstance(review, dict):
            raise ValueError
        # Older reviews have no assessment. Do not infer one from other fields.
        assessment = "inconclusive"
        if "assessment" in review:
            assessment = review["assessment"]["status"]
            if assessment not in ASSESSMENTS:
                raise ValueError
    if status == "selected" and assessment is None:
        raise ValueError
    return status, assessment


def summarize(stream):
    counts = dict.fromkeys(AI_STATES, 0)
    assessments = dict.fromkeys(ASSESSMENTS, 0)
    repairs = dict.fromkeys(("recovered", "failed", "budget", "cancelled"), 0)
    while True:
        line = stream.readline(MAX_LINE_BYTES + 1)
        if not line:
            break
        if len(line) > MAX_LINE_BYTES:
            raise ValueError
        record = json.loads(line.decode("utf-8"), object_pairs_hook=unique_object,
                            parse_constant=reject_constant)
        status, assessment = classify(record)
        if "ai_repair" in record:
            outcome = record["ai_repair"]["status"]
            if outcome not in repairs or status != ("selected" if outcome == "recovered" else "fallback"):
                raise ValueError
            repairs[outcome] += 1
        counts[status] += 1
        if assessment is not None:
            assessments[assessment] += 1

    evaluable = assessments["aligned"] + assessments["disagrees"]
    result = {
        "records": sum(counts.values()),
        "ai_status": counts,
        "assessment": assessments,
        "evaluable": evaluable,
        "agreement": assessments["aligned"] / evaluable if evaluable else None,
    }
    if any(repairs.values()):
        result["repair"] = repairs
        result["first_pass_selected"] = counts["selected"] - repairs["recovered"]
    return result


def main():
    if len(sys.argv) != 1:
        print("usage: python3 scripts/review-quality.py < discovery.jsonl", file=sys.stderr)
        return 2
    try:
        result = summarize(sys.stdin.buffer)
    except (ValueError, KeyError, TypeError, RecursionError, OSError):
        # Exception text may include private values. Never emit a partial summary.
        print("invalid discovery monitor JSONL", file=sys.stderr)
        return 1
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
