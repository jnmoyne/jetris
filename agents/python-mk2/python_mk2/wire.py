"""Wire types and helpers (jetris-agent-guide.md §4).

The lobby listing and the game meta are read-modify-written as plain dicts, so
unknown fields survive a CAS rewrite.
"""

import json
import logging
import secrets
from datetime import datetime, timezone
from typing import NamedTuple

from .scoring import SPIN_FULL, SPIN_MINI, SPIN_NONE, ClearInfo

log = logging.getLogger("python-mk2")


def dumps(v):
    return json.dumps(v, separators=(",", ":"), ensure_ascii=False).encode()


def to_obj(b):
    """Decode a JSON object; anything else is {}."""
    if not b:
        return {}
    try:
        o = json.loads(b)
    except (ValueError, UnicodeDecodeError):
        return {}
    return o if isinstance(o, dict) else {}


def o_str(o, k):
    v = o.get(k)
    return v if isinstance(v, str) else ""


def o_int(o, k):
    v = o.get(k)
    if isinstance(v, bool) or not isinstance(v, int):
        return 0
    return v


def o_bool(o, k):
    return o.get(k) is True


def int_field(o, k):
    """An integer field, 0 when absent or null; anything else raises TypeError."""
    v = o.get(k)
    if v is None:
        return 0
    if isinstance(v, bool) or not isinstance(v, int):
        raise TypeError(f"{k}: not an integer")
    return v


def now_rfc():
    return datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")


def parse_rfc(s):
    """Parse an RFC 3339 timestamp, or None."""
    try:
        t = datetime.fromisoformat(s)
    except (TypeError, ValueError):
        return None
    return t if t.tzinfo else t.replace(tzinfo=timezone.utc)


def player_summary(player_id, name, seat=0, team=0, team_slot=0, ready=False, agent=False):
    """One roster seat, as listings and roster announcements carry it."""
    return {"player_id": player_id, "name": name, "ready": ready, "seat": seat,
            "team": team, "team_slot": team_slot, "agent": agent}


def _summary(p):
    """A decoded roster seat with every field present and typed."""
    p = p if isinstance(p, dict) else {}
    return {**p, "player_id": o_str(p, "player_id"), "name": o_str(p, "name"), "ready": o_bool(p, "ready"),
            "seat": o_int(p, "seat"), "team": o_int(p, "team"), "team_slot": o_int(p, "team_slot"),
            "agent": o_bool(p, "agent")}


def normalize_seats(ps):
    """Fill every seat in: the roster positions for a listing written before the
    field, whose seats are all 0."""
    if len({p["seat"] for p in ps}) == len(ps):
        return ps
    return [{**p, "seat": i} for i, p in enumerate(ps)]


def players_of(o):
    raw = o.get("players")
    if not isinstance(raw, list):
        return []
    return normalize_seats([_summary(p) for p in raw])


class WireCell(NamedTuple):
    """One playfield cell. Zero-valued fields are dropped on the wire, so an
    empty cell is "{}" (the vacate payload)."""

    t: int = 0       # piece type
    o: bool = False  # settled
    a: bool = False  # falling
    r: int = 0       # orientation
    ar: int = 0      # anchor row
    ac: int = 0      # anchor col
    pi: int = 0      # owning seat
    g: bool = False  # garbage

    def to_bytes(self):
        return dumps({k: v for k, v in zip(self._fields, self, strict=True) if v})


EMPTY_CELL = WireCell()


def active_cell(p, pi):
    """A cell of seat pi's falling piece p (a path.Active)."""
    return WireCell(t=p.pt, a=True, r=p.orient, ar=p.row, ac=p.col, pi=pi)


def parse_cell(b):
    """Decode a cell payload; None when it is not a cell."""
    if not b:
        return EMPTY_CELL
    try:
        o = json.loads(b)
    except (ValueError, UnicodeDecodeError):
        return None
    if not isinstance(o, dict):
        return None
    try:
        return WireCell(t=int_field(o, "t"), o=o_bool(o, "o"), a=o_bool(o, "a"), r=int_field(o, "r"),
                        ar=int_field(o, "ar"), ac=int_field(o, "ac"), pi=int_field(o, "pi"), g=o_bool(o, "g"))
    except TypeError:
        return None


def parse_event(b):
    """A game event (game_over, line_clear) with every field present and typed.
    Its totals are the sender's CUMULATIVE ones; receivers fold the deltas."""
    o = to_obj(b)
    rows = o.get("cleared_rows")
    return {
        "kind": o_str(o, "kind"), "player_id": o_str(o, "player_id"), "player_idx": o_int(o, "player_idx"),
        "score": o_int(o, "score"), "level": o_int(o, "level"), "piece_count": o_int(o, "piece_count"),
        "team": o_int(o, "team"), "total_score": o_int(o, "total_score"), "total_lines": o_int(o, "total_lines"),
        "cleared_rows": [r for r in rows if isinstance(r, int)] if isinstance(rows, list) else [],
        "lines_cleared": o_int(o, "lines_cleared"), "t_spin": o_int(o, "t_spin"),
        "back_to_back": o_bool(o, "back_to_back"), "combo": o_int(o, "combo"), "perfect": o_bool(o, "perfect"),
    }


def event_clear(ev):
    """The event's clear as the scoring tables value it: a 180 spin (3) scores as
    a full T-spin."""
    spin = {1: SPIN_MINI, 2: SPIN_FULL, 3: SPIN_FULL}.get(ev["t_spin"], SPIN_NONE)
    return ClearInfo(lines=ev["lines_cleared"], spin=spin, back_to_back=ev["back_to_back"],
                     combo=ev["combo"], perfect=ev["perfect"])


class CASError(Exception):
    """A write refused for a wrong expected sequence: the caller resyncs."""


class CellUpd(NamedTuple):
    """One cell write of a batch: c None vacates; for_txn asserts the board's txn
    register instead of the cell's own sequence (a gated lock's footing)."""

    at: tuple
    c: object = None
    for_txn: bool = False


def moved_cells(p, to, pi, stack):
    """The updates that take seat pi's piece from p to `to` (None: off the board),
    leaving alone what the stack takes."""
    new = to.cells() if to is not None else ()
    return ([CellUpd(c, active_cell(to, pi)) for c in new] +
            [CellUpd(c) for c in p.cells() if c not in new and c not in stack])


def category(c):
    if c is not None and c.a:
        return 0
    if c is not None and c.o:
        return 1
    return 2


def order_cells(cells):
    """Order a batch in place, active then locked then empty, so that a moving
    piece never vanishes for ordered consumers."""
    cells.sort(key=lambda u: (category(u.c), u.at[0], u.at[1]))


def merge_cells(cells):
    """The batch with one update a cell, since the second write to a subject in an
    atomic batch never meets its expected sequence: a write beats a vacate, and the
    later write the earlier."""
    out = {}
    for u in cells:
        if u.c is not None or u.at not in out:
            out[u.at] = u
    return list(out.values())


def payload_bytes(c):
    return b"{}" if c is None else c.to_bytes()


def garbage_payload(causer):
    return WireCell(o=True, t=1, g=True, pi=causer)


def txn_payload(applied, op="", by=0, topped=None, full=False):
    """The board's txn register, which gates bulk transforms."""
    t = {"applied": applied}
    if op:
        t["op"] = op
    if by:
        t["by"] = by
    if topped:
        t["topped"] = list(topped)
    if full:
        t["full"] = True
    return t


def garbage_reg(total, by, raises=0):
    """A board's garbage register: the rows owed in all, who caused the last, and
    (survival) how many times the floor has risen."""
    reg = {"total": total, "by": by}
    if raises:
        reg["raises"] = raises
    return reg


def rand_id(n):
    return secrets.token_hex((n + 1) // 2)[:n]
