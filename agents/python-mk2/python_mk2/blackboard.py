"""The blackboard (guide §1.4): where the agents of one team say what they are
about to do.

A KV bucket holds one key per seat of a playfield, <gameID>.<board>.<seat>: that
seat's CLAIM, the piece it holds and where it means to put it. An agent reads its
own team's keys only, and writes nothing it may not see itself (guide §1).

The bucket's revisions order every claim the same for everyone: an agent posts
its claim, waits for its own echo (await_rev), and has then seen every claim made
before it, which is what coord.py's conflict rules rest on.
"""

import asyncio
import time
from contextlib import suppress
from dataclasses import dataclass, replace

from nats.js import api

from . import aio, jsx
from .consts import MODE_COOPERATIVE, MODE_TEAMS
from .wire import dumps, int_field, log, now_rfc, to_obj

CLAIM_TTL = 10.0              # seconds; a dead agent's claims expire
BLACKBOARD_MARKER_TTL = 30.0  # seconds; what enables the per-key TTL
ECHO_TIMEOUT = 2.0            # seconds before a claim whose echo never comes is played uncoordinated
CLAIM_VERSION = 1
PHASE_PLANNED = "planned"
PHASE_LOCKED = "locked"
DROP_HARD = "hard"
DROP_SOFT = "soft"


# The posts in flight. They are not the game's tasks: the last lock's outlives it.
_POSTS = set()


@dataclass
class Claim:
    """One seat's intention for the piece it holds. Cells are (row, col) at
    claim time; a planned claim's landing is re-derived from its column and
    orientation, since the board may have collapsed (build_projection)."""

    v: int = 0
    agent: str = ""
    seat: int = 0
    piece: int = 0
    type: int = 0
    rot: int = 0
    col: int = 0
    cells: tuple = ((0, 0), (0, 0), (0, 0), (0, 0))
    lines: int = 0
    phase: str = ""
    eta_ms: int = 0
    spawn_col: int = 0
    t: str = ""
    # Optional (guide §1.4):
    at: tuple = None  # where the piece stood: (row, col, rot)
    drop: str = ""  # how it goes down at its column
    wait_on: tuple = ()  # the seats in the writer's way, while it waits for them
    next: tuple = ()  # NextClaims for the pieces of the writer's NEXT well
    well: int = None  # the column it keeps open for a four-row clear
    rev: int = 0  # the KV revision (not on the wire, like the two below)
    prio: int = 0  # its right of way: the revision this placement was first claimed at
    seen_at: float = 0.0  # when it arrived (monotonic), which eta_ms counts from

    def to_bytes(self):
        o = {
            "v": self.v, "agent": self.agent, "seat": self.seat, "piece": self.piece, "type": self.type,
            "rot": self.rot, "col": self.col, "cells": [[r, c] for r, c in self.cells], "lines": self.lines,
            "phase": self.phase, "eta_ms": self.eta_ms, "spawn_col": self.spawn_col, "t": self.t}
        if self.at is not None:
            o["at"] = list(self.at)
        if self.drop:
            o["drop"] = self.drop
        if self.wait_on:
            o["wait_on"] = list(self.wait_on)
        if self.next:
            o["next"] = [{"piece": n.piece, "type": n.type, "rot": n.rot, "col": n.col} for n in self.next]
        if self.well is not None:
            o["well"] = self.well
        return dumps(o)

    def same_placement(self, o):
        """Whether o is the same claim said again (a wait announced, a preview
        refreshed), which keeps its place in the right of way."""
        return (self.phase == o.phase == PHASE_PLANNED and
                (self.piece, self.type, self.rot, self.col) == (o.piece, o.type, o.rot, o.col))

    def order(self):
        """Its place in the right of way."""
        return self.prio or self.rev

    def waits_on(self, seat):
        return seat in self.wait_on


@dataclass(frozen=True)
class NextClaim:
    """A tentative placement for a piece of the writer's NEXT well."""

    piece: int = 0
    type: int = 0
    rot: int = 0
    col: int = 0


def _ints(v):
    if not isinstance(v, list) or any(type(x) is not int for x in v):  # a bool is an int to isinstance
        raise TypeError("not a list of integers")
    return tuple(v)


def _text(v):
    if not isinstance(v, str | None):
        raise TypeError("not a string")
    return v or ""


def parse_claim(data):
    """Decode a claim, None for anything that is not one. An absent or null field
    reads as its zero value; one of the wrong type makes it no claim."""
    o = to_obj(data)
    if not o:
        return None
    try:
        cells = [(r, c) for r, c in (_ints(rc[:2]) for rc in (o.get("cells") or [])[:4])]
        at, wait_on, nxt, well = o.get("at"), o.get("wait_on"), o.get("next"), o.get("well")
        numbers = ("v", "seat", "piece", "type", "rot", "col", "lines", "eta_ms", "spawn_col")
        return Claim(**{k: int_field(o, k) for k in numbers},
                     **{k: _text(o.get(k)) for k in ("agent", "phase", "t", "drop")},
                     cells=tuple(cells + [(0, 0)] * (4 - len(cells))),
                     at=None if at is None else (_ints(at) + (0, 0, 0))[:3],
                     wait_on=() if wait_on is None else _ints(wait_on),
                     next=tuple(NextClaim(**{k: int_field(n, k) for k in ("piece", "type", "rot", "col")})
                                for n in ([] if nxt is None else nxt)),
                     well=None if well is None else int_field(o, "well"))
    except (TypeError, ValueError, LookupError, AttributeError):
        return None


@dataclass
class Coordinator:
    """This game's place on the blackboard: its board, our key, and the filter
    the watch follows."""

    board: str
    key: str
    watch: str


def board_name(mode, team, individual, seats_on_pf):
    """The playfield a seat coordinates on: "crew", "t<N>" on a team's board, ""
    where there is no team to coordinate with."""
    if seats_on_pf > 1 and mode == MODE_TEAMS:
        return f"t{team}"
    if seats_on_pf > 1 and mode == MODE_COOPERATIVE and not individual:
        return "crew"
    return ""


def claim_key(game_id, board, seat):
    """A seat's key, "" (no coordination) for a game ID whose dot would break the
    key's tokens."""
    if not game_id or not board or "." in game_id:
        return ""
    return f"{game_id}.{board}.{seat}"


async def ensure_blackboard(js, bucket):
    """Create or update the blackboard bucket. Raises on a server too old for
    per-key TTLs."""
    return await jsx.ensure_kv(js, bucket, api.StorageType.MEMORY, BLACKBOARD_MARKER_TTL)


class BlackboardMixin:
    def bb_log_once(self, err):
        if not self.bb_logged:
            self.bb_logged = True
            log.info("blackboard: %s (repeats not logged)", err)

    def claim_for(self, p, pl, phase, eta):
        """Our claim for the piece p at the placement pl, expected to land eta
        seconds from now."""
        c = Claim(v=CLAIM_VERSION, agent=self.a.name, seat=self.idx, piece=self.piece_idx, type=p.pt,
                  rot=pl.orient, col=pl.col, cells=tuple(pl.dest), lines=pl.lines, phase=phase,
                  eta_ms=int(eta * 1000 + 1e-6), spawn_col=self.spawn_c, t=now_rfc())
        if self.well_wanted():
            c.well = self.well_column()
        if phase == PHASE_PLANNED:
            c.at = (p.row, p.col, p.orient)
            c.drop = DROP_SOFT if self.a.soft_drop else DROP_HARD
        return c

    async def post_claim(self, c):
        """Write the claim to our key and return its revision, after every write
        still on its way (post_async). A round trip: NEVER call with mu held."""
        if self.coord is None:
            raise RuntimeError("no blackboard")
        if self.post_tail is not None:
            await asyncio.wait([self.post_tail])
        return await self.publish_claim(c)

    async def publish_claim(self, c):
        return await jsx.kv_put_ttl(self.a.nc, self.a.bb_bucket, self.coord.key, c.to_bytes(), CLAIM_TTL)

    def post_async(self, c):
        """Write a claim without waiting for its ack, but IN THE ORDER the calls
        were made: a wait landing after its piece's lock would stand as a planned
        claim for a piece that is stack. Caller holds mu."""
        if self.coord is None:
            return
        prev = self.post_tail

        async def post():
            if prev is not None:
                await asyncio.wait([prev])
            try:
                await asyncio.wait_for(self.publish_claim(c), 3.0)
            except Exception as e:
                self.bb_log_once(e)

        self.post_tail = aio.spawn(_POSTS, post())

    def announce_wait(self, seats):
        """Say our claim again with the seats whose pieces are in our way
        (wait_on), which cuts their think pause short. Caller holds mu."""
        if self.coord is None or self.my_claim is None or not seats or self.piece is None:
            return
        p = self.piece
        self.post_async(replace(self.my_claim, wait_on=tuple(seats), at=(p.row, p.col, p.orient), t=now_rfc()))

    def waited_on(self, now):
        """Whether a teammate said lately that it waits on our piece. Caller holds
        mu."""
        return any(seat != self.idx and c.phase == PHASE_PLANNED and self.idx in c.wait_on and
                   now - c.seen_at < 2.0 and self.seat_present_locked(seat) for seat, c in self.claims.items())

    async def pause(self, d):
        """A piece's think pause. A teammate waiting on our piece cuts it down to
        a move step, or ends it the moment it says so (fold_claim_raw sets hurry).
        Returns False when the game or the agent stops."""
        move_delay = self.a.tn.move_delay
        if self.coord is None or d <= move_delay:
            return await self.wait(d)
        async with self.mu:
            if self.waited_on(time.monotonic()):
                self.st.hurries += 1
                hurry = None
            else:
                hurry = self.hurry = asyncio.Event()
        if hurry is None:
            return await self.wait(move_delay)
        which = await aio.wait_any([hurry, self.ended, self.a.stop_ev], d)
        async with self.mu:
            if self.hurry is hurry:
                self.hurry = None
            if which == 0:
                self.st.hurries += 1
        return which in (0, -1)

    async def await_rev(self, rev, timeout):
        """Wait until our watch has delivered the revision rev, and with it every
        claim before it. Returns (ok, timed_out). NEVER call with mu held: the
        watch folds under it."""
        loop = asyncio.get_running_loop()
        deadline = loop.time() + timeout
        while True:
            async with self.mu:
                ok = self.bb_rev >= rev
                notify = self.bb_notify
            if ok:
                return True, False
            left = deadline - loop.time()
            if left <= 0:
                return False, True
            which = await aio.wait_any([notify, self.ended, self.a.stop_ev], left)
            if which in (1, 2):
                return False, False

    async def claim_watch(self):
        """Fold every claim made on our board, for the life of the game."""
        kv = self.a.bb
        if self.coord is None or kv is None:
            return
        try:
            w = await jsx.KvWatch.start(kv, self.coord.watch)
        except Exception as e:
            self.bb_log_once(e)
            return
        try:
            async for e in w.updates():
                if e is None:
                    continue  # the initial values are in
                key, value, rev, op = e
                async with self.mu:
                    self.fold_claim_raw(key, value, rev, op)
        finally:
            await w.stop()

    def fold_claim_raw(self, key, value, rev, op):
        """Fold one delivery of the watch: a put is the seat's claim (none, if we
        do not speak it), a delete or a purge (a TTL expiry) its end. Caller holds
        mu."""
        try:
            seat = int(key[key.rfind(".") + 1:])
        except ValueError:
            seat = None
        if seat is not None:
            c = parse_claim(value) if op == jsx.KV_PUT else None
            if c is not None and c.v == CLAIM_VERSION and 0 <= c.type < 7:
                c.rev, c.prio, c.seen_at = rev, rev, time.monotonic()
                old = self.claims.get(seat)
                if old is not None and old.same_placement(c):
                    c.prio = old.order()
                self.claims[seat] = c
                if seat != self.idx and c.phase == PHASE_PLANNED and self.idx in c.wait_on and self.hurry is not None:
                    self.hurry.set()  # the think pause ends now (pause)
                    self.hurry = None
            else:
                self.claims.pop(seat, None)
        self.bb_rev = max(self.bb_rev, rev)
        self.bb_notify.set()
        self.bb_notify = asyncio.Event()

    async def drop_claim(self):
        """Purge our key on the way out of a game."""
        kv = self.a.bb
        if self.coord is not None and kv is not None:
            with suppress(Exception):
                await kv.purge(self.coord.key, msg_ttl=BLACKBOARD_MARKER_TTL)
