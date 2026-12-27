"""Deterministic eight-route CRI input for the Linux monitor acceptance run."""
from datetime import datetime, timezone
from functools import lru_cache


_NAMES = ("checkout", "pay", "search", "catalog", "profile", "cart", "orders", "lookup")
ROUTES = ",".join(f"{name}=POST /{name}" for name in _NAMES)
WIDTH = 160


@lru_cache(maxsize=16)
def _suffix(name, duration, status):
    payload = (f' stdout F {{"message":"request.done","method":"POST","path":"/{name}",'
               f'"duration":{duration},"status":{status}}}').encode("ascii")
    # The UTC timestamp is always 24 bytes including milliseconds and Z.
    return payload.ljust(WIDTH - 24 - 1) + b"\n"


def block(start_epoch: int, minute: int, tick: int) -> bytes:
    """Return 100 lines for a 50 ms tick, or the single warm-up at (-1, 0)."""
    if (minute, tick) != (-1, 0) and not (0 <= minute < 10 and 0 <= tick < 1200):
        raise ValueError("invalid monitor fixture minute or tick")
    seconds, millis = divmod(tick * 50, 1000)
    instant = datetime.fromtimestamp(start_epoch + minute * 60 + seconds, timezone.utc)
    stamp = f"{instant:%Y-%m-%dT%H:%M:%S}.{millis:03d}Z".encode("ascii")

    def rows(name, count, duration=120, status=200):
        return (stamp + _suffix(name, duration, status)) * count

    errors = 3 if minute in (2, 3) else 0
    search = 0 if minute == 3 else 10
    lookup = int(tick == 0)
    return b"".join((
        rows("checkout", 15, 2100 if minute in (1, 2) else 120),
        rows("pay", errors, status=503), rows("pay", 15 - errors),
        rows("search", search), rows("catalog", 15), rows("profile", 15), rows("cart", 15),
        rows("orders", 25 - search - lookup), rows("lookup", lookup, 2100),
    ))
