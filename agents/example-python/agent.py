#!/usr/bin/env python3
"""A minimal Jetris-playing agent in Python.

It depends on NOTHING in the jetris repository: it speaks the wire protocol of
../../jetris-agent-guide.md (game rules in ../../jetris-gameplays.md) straight to
NATS/JetStream, as a worked example of the "any language, only NATS" contract.

  - COMPETITIVE mode only: it accepts invitations to competitive games and declines
    the others; with --auto-join it also joins open games that allow agents.
  - The strategy is a naive one-ply greedy: rotate in place, shift, hard drop, and
    take the best resulting board (lines, holes, height, bumpiness). It never uses
    wall kicks, and gravity never waits for it.
  - Fair play (guide §1): it decides from its own board alone, and uses the meta's
    seed only for its OWN piece sequence. It ignores the piece preview.
  - Moves are published OPTIMISTICALLY by default (guide §4.3; --publish): the next
    move is made while the last one's ack is on its way.

What it does as a peer: presence, the join and the roster, the ready toggle and the
countdown, its own engine (spawn, gravity, lock, clears, garbage, top-out), scoring
and its events, the line goal, the archive and the replay, and leaving cleanly.

Usage:
  python agent.py --server nats://localhost:4222            # resident: waits for invitations
  python agent.py --auto-join                               # also join open agent-allowed games
  python agent.py --server nats://... --join <gameID>       # join one specific game
  python agent.py --once                                    # play a single game, then exit
  python agent.py --selftest                                # offline conformance checks
"""

import argparse
import asyncio
import json
import random
import secrets
import signal
import sys
import time
from collections import Counter, defaultdict
from contextlib import suppress
from datetime import datetime, timezone

import nats
from nats.js import api as jsapi

# --------------------------------------------------------------------------
# Identity (guide §2): <codename>-<instance>-<difficulty>. Bump CODENAME whenever the
# play logic changes.
CODENAME = "example-py"
DIFFICULTY = "easy"

# Protocol constants (guide §4, gameplays §2/§7).
LOBBY_BUCKET = "JETRIS_LOBBY"
ARCHIVE_STREAM = "JETRIS_ARCHIVE"
ARCHIVE_SUBJECT = "jetris.archive"
CHAT_STREAM = "JETRIS_CHAT"
WIDTH = 10                    # competitive boards are always 10 wide
HEADROOM = 4                  # rows 0..3 are the hidden spawn headroom
REPLAY_STREAM = "JETRIS_REPLAY"
REPLAY_PREFIX = "jetris.replay."
ARCHIVE_GRACE = 5.0           # seconds from the finish to the deletion of the game's resources (guide §5)
PRESENCE_SECONDS = 5.0        # seconds between heartbeats
PRESENCE_TTL = 300.0          # seconds a presence entry outlives its last heartbeat (guide §5)
INVITE_TTL = 120.0            # seconds an invitation stays fresh
MODE_COMPETITIVE = 1          # on the wire, the mode is an integer
START_WAIT = 600.0            # seconds to wait for a joined game to start

# Level and gravity (gameplays §7), by this player's OWN lines in competitive.
MIN_LEVEL, MAX_LEVEL, LINES_PER_LEVEL = 1, 15, 10

# Pacing, in seconds: the pause before a piece moves, no longer than PAUSE_ROWS rows of
# gravity take, and the step between two moves, no longer than one row but at least
# MIN_STEP. Without those limits a fast level lands the piece before it moves.
THINK_PAUSE = 0.15
PAUSE_ROWS = 3
MOVE_STEP = 0.06
MIN_STEP = 0.005
MAX_REPLANS = 3               # re-plans of one piece before it drops where it stands

# Atomic batch publish headers (guide §4.3).
H_BATCH_ID = "Nats-Batch-Id"
H_BATCH_SEQ = "Nats-Batch-Sequence"
H_BATCH_COMMIT = "Nats-Batch-Commit"
H_EXPECT_LAST = "Nats-Expected-Last-Subject-Sequence"
CAS_ERR_CODES = (10071, 10164)  # wrong last sequence, outside and inside a batch

# The pipeline (guide §4.3): the move batches in flight before the next one waits, and
# the seconds a commit ack may take before its batch counts as lost.
MAX_INFLIGHT = 1
ACK_TIMEOUT = 10.0

# [piece][orientation] -> 4 (row, col) offsets from the anchor. Pieces: I O T S Z J L =
# 0..6; they spawn in orientation 0.
PIECES = [
    [[(1, 0), (1, 1), (1, 2), (1, 3)], [(0, 2), (1, 2), (2, 2), (3, 2)],
     [(2, 0), (2, 1), (2, 2), (2, 3)], [(0, 1), (1, 1), (2, 1), (3, 1)]],  # I
    [[(0, 0), (0, 1), (1, 0), (1, 1)]] * 4,                                # O
    [[(0, 1), (1, 0), (1, 1), (1, 2)], [(0, 1), (1, 1), (1, 2), (2, 1)],
     [(1, 0), (1, 1), (1, 2), (2, 1)], [(0, 1), (1, 0), (1, 1), (2, 1)]],  # T
    [[(0, 1), (0, 2), (1, 0), (1, 1)], [(0, 1), (1, 1), (1, 2), (2, 2)],
     [(1, 1), (1, 2), (2, 0), (2, 1)], [(0, 0), (1, 0), (1, 1), (2, 1)]],  # S
    [[(0, 0), (0, 1), (1, 1), (1, 2)], [(0, 2), (1, 1), (1, 2), (2, 1)],
     [(1, 0), (1, 1), (2, 1), (2, 2)], [(0, 1), (1, 0), (1, 1), (2, 0)]],  # Z
    [[(0, 0), (1, 0), (1, 1), (1, 2)], [(0, 1), (0, 2), (1, 1), (2, 1)],
     [(1, 0), (1, 1), (1, 2), (2, 2)], [(0, 1), (1, 1), (2, 0), (2, 1)]],  # J
    [[(0, 2), (1, 0), (1, 1), (1, 2)], [(0, 1), (1, 1), (2, 1), (2, 2)],
     [(1, 0), (1, 1), (1, 2), (2, 0)], [(0, 0), (0, 1), (1, 1), (2, 1)]],  # L
]


def log(msg):
    print(f"{datetime.now().strftime('%H:%M:%S')} {msg}", flush=True)


def now_rfc3339():
    return datetime.now(timezone.utc).isoformat()


def dumps(o):
    return json.dumps(o).encode()


def loads(data):
    return json.loads(data) if data else {}


# --------------------------------------------------------------------------
# The piece RNG: Go's math/rand/v2 PCG and Fisher-Yates shuffle, bit for bit, since every
# peer derives the same pieces from the meta's seed (guide §1.3). Bag k is shuffled by
# PCG(seed, k), so any index can be computed directly.

M64 = (1 << 64) - 1


class _PCG:
    def __init__(self, seed1, seed2):
        self.hi = seed1 & M64
        self.lo = seed2 & M64

    def uint64(self):
        mul_hi, mul_lo = 2549297995355413924, 4865540595714422341
        inc_hi, inc_lo = 6364136223846793005, 1442695040888963407
        prod = self.lo * mul_lo
        hi, lo = (prod >> 64) & M64, prod & M64
        hi = (hi + self.hi * mul_lo + self.lo * mul_hi) & M64
        s = lo + inc_lo
        lo = s & M64
        hi = (hi + inc_hi + (s >> 64)) & M64
        self.lo, self.hi = lo, hi
        out = hi
        out ^= out >> 32
        out = (out * 0xDA942042E4DD58B5) & M64
        out ^= out >> 48
        return (out * (lo | 1)) & M64


def _uint64n(pcg, n):
    if n & (n - 1) == 0:
        return pcg.uint64() & (n - 1)
    prod = pcg.uint64() * n
    hi, lo = prod >> 64, prod & M64
    if lo < n:
        thresh = ((1 << 64) - n) % n
        while lo < thresh:
            prod = pcg.uint64() * n
            hi, lo = prod >> 64, prod & M64
    return hi


def piece_at(seed, index, bag=""):
    """Piece type (0..6) at an index of the sequence, dealt by the meta's ``bag``:
    "double" shuffles two of each type together, "none" draws every piece on its own,
    anything else is the 7-bag."""
    if bag == "none":
        return _uint64n(_PCG(seed, index), 7)
    pieces = list(range(7)) * (2 if bag == "double" else 1)
    n = len(pieces)
    pcg = _PCG(seed, index // n)
    for i in range(n - 1, 0, -1):
        j = _uint64n(pcg, i + 1)
        pieces[i], pieces[j] = pieces[j], pieces[i]
    return pieces[index % n]


# --------------------------------------------------------------------------
# Board model: `locked` maps (row, col) to the settled cells only; the falling piece is
# apart, as (type, orient, row, col).

def piece_cells(pt, orient, row, col):
    return [(row + dr, col + dc) for dr, dc in PIECES[pt][orient % 4]]


def can_place(locked, height, cells):
    return all(0 <= r < height and 0 <= c < WIDTH and (r, c) not in locked for r, c in cells)


def drop_row(locked, height, pt, orient, row, col):
    while can_place(locked, height, piece_cells(pt, orient, row + 1, col)):
        row += 1
    return row


def completed_rows(locked, height):
    """The full rows that clear: a solid garbage row is permanent, one raised with
    holes clears once they are filled (gameplays §4)."""
    out = []
    for r in range(height):
        cells = [locked.get((r, c)) for c in range(WIDTH)]
        if None not in cells and not all(cell.get("g") for cell in cells):
            out.append(r)
    return out


def evaluate(locked, height):
    """Fewer holes, a lower stack, a flatter surface."""
    heights, holes = [], 0
    for c in range(WIDTH):
        top = next((r for r in range(height) if (r, c) in locked), height)
        heights.append(height - top)
        holes += sum((r, c) not in locked for r in range(top, height))
    bump = sum(abs(a - b) for a, b in zip(heights, heights[1:], strict=False))
    return -10.0 * holes - 1.0 * sum(heights) - 2.0 * bump


def plan_placement(locked, height, pt, orient, row, col):
    """The best (orient, col) to drop the piece at, of those it can turn and shift to
    from where it stands, or None when it has nowhere to go."""
    best, best_score = None, None
    for o in ((orient + k) % 4 for k in range(4)):
        if not can_place(locked, height, piece_cells(pt, o, row, col)):
            break  # it turns one step at a time
        for start, direction in ((col, -1), (col + 1, 1)):
            c = start
            while can_place(locked, height, piece_cells(pt, o, row, c)):
                r = drop_row(locked, height, pt, o, row, c)
                after = {**locked, **dict.fromkeys(piece_cells(pt, o, r, c), {"o": True})}
                score = 200.0 * len(completed_rows(after, height)) + evaluate(after, height)
                if best_score is None or score > best_score:
                    best, best_score = (o, c), score
                c += direction
    return best


# --------------------------------------------------------------------------
# Level, gravity and scoring (gameplays §7 and § Scoring, guide §4.6). Nobody recomputes
# our score: the peers take the totals our events announce.

def level_of(lines):
    return min(MIN_LEVEL + max(lines, 0) // LINES_PER_LEVEL, MAX_LEVEL)


def gravity_interval(level):
    """Seconds per row."""
    n = min(max(level, MIN_LEVEL), MAX_LEVEL) - 1
    return (0.8 - n * 0.007) ** n


SPIN_NONE, SPIN_MINI, SPIN_FULL = 0, 1, 2


class Clear:
    """One lock's clear and what it is worth. This agent never spins, but an
    opponent's line_clear may name a T-spin."""

    def __init__(self, lines=0, spin=SPIN_NONE, back_to_back=False, combo=0, perfect=False):
        self.lines, self.spin = lines, spin
        self.back_to_back, self.combo, self.perfect = back_to_back, combo, perfect

    @classmethod
    def of_event(cls, ev):
        # A 180 spin (3) is worth a full one.
        spin = {1: SPIN_MINI, 2: SPIN_FULL, 3: SPIN_FULL}.get(ev.get("t_spin", 0), SPIN_NONE)
        return cls(ev.get("lines_cleared", 0), spin, bool(ev.get("back_to_back")),
                   ev.get("combo", 0), bool(ev.get("perfect")))

    def difficult(self):
        """A quad, or a T-spin that cleared lines: what makes a Back-to-Back chain."""
        return self.lines >= 4 or (self.spin != SPIN_NONE and self.lines > 0)

    def _n_kind(self):
        n = min(max(self.lines, 0), 4)
        kind = self.spin
        if kind == SPIN_MINI and n >= 3:
            kind = SPIN_FULL  # a three-line T-spin is always a full one
        if kind != SPIN_NONE and n >= 4:
            kind = SPIN_NONE  # a T cannot clear four lines
        return n, kind

    def points(self, level):
        """The clear's points at the level BEFORE it, without the drop's."""
        n, kind = self._n_kind()
        if kind == SPIN_FULL:
            pts = (400, 800, 1200, 1600)[n]
        elif kind == SPIN_MINI:
            pts = (100, 200, 400)[n]
        else:
            pts = (0, 100, 300, 500, 800)[n]
        if self.back_to_back and self.difficult():
            pts = pts * 3 // 2
        if n > 0 and self.combo > 0:
            pts += 50 * self.combo
        if self.perfect and n > 0:
            pts += 3200 if (n == 4 and self.back_to_back) else (0, 800, 1200, 1800, 2000)[n]
        return pts * max(level, 1)

    def attack_rows(self, guideline):
        """The garbage rows the clear sends: one per line, or by the modern table under
        the meta's guideline_garbage."""
        if self.lines <= 0:
            return 0
        if not guideline:
            return self.lines
        n, kind = self._n_kind()
        if kind == SPIN_FULL:
            rows, b2b = (0, 2, 4, 6)[n], (0, 1, 2, 3)[n]
        elif kind == SPIN_MINI:
            rows, b2b = (0, 0, 1)[n], 1
        else:
            rows, b2b = (0, 0, 1, 2, 4)[n], 2 if n == 4 else 0
        if self.back_to_back and self.difficult():
            rows += b2b
        if self.perfect:
            rows += 10
        return rows


def tally(stats, clear, t_spin, guideline):
    """Count one scoring lock into a player's archive `stats` (guide §5). t_spin is the
    event's own: a Mini that cleared three lines scores as a full T-spin, and stays a
    Mini here."""
    if clear.lines > 0:
        stats[("singles", "doubles", "triples", "quads")[min(clear.lines, 4) - 1]] += 1
        stats["max_combo"] = max(stats["max_combo"], clear.combo)
        stats["perfect_clears"] += clear.perfect
        stats["attack"] += clear.attack_rows(guideline)
    stats["mini_t_spins"] += t_spin == 1
    stats["t_spins"] += t_spin in (2, 3)
    stats["back_to_backs"] += clear.back_to_back and clear.difficult()


def one_write_a_cell(cells):
    """Fold a batch to one update a cell (guide §4.3): of two messages for one subject,
    the second could never match its expected sequence. A cell written beats a cell
    vacated; of two writes, the later."""
    out = {}
    for rc, cell in cells:
        if cell is not None or rc not in out:
            out[rc] = cell
    return list(out.items())


def batch_order(cells):
    """The batch, one write a cell, active cells first, then locked, then empty ones: a
    piece that moves never vanishes from an observer's board on the way."""
    def order(update):
        rc, cell = update
        return (0 if cell and cell.get("a") else 1 if cell and cell.get("o") else 2), rc

    return sorted(one_write_a_cell(cells), key=order)


def cell_payload(cell):
    """A cell on the wire: a field at its zero value is left out, {} is empty."""
    return dumps({k: v for k, v in (cell or {}).items() if v})


def read_ack(msg):
    """The stream sequence a JetStream ack gives, 0 in an empty one (a batch's first
    message). Raises CASFailure for a wrong expected sequence."""
    ack = loads(msg.data)
    err = ack.get("error")
    if err and err.get("err_code") in CAS_ERR_CODES:
        raise CASFailure(err.get("description", "cas"))
    if err:
        raise RuntimeError(f"publish: {err}")
    return ack.get("seq", 0)


# --------------------------------------------------------------------------

class CASFailure(Exception):
    pass


class GameOver(Exception):
    """This player topped out."""


class Agent:
    def __init__(self, server, stem, join_id, once, auto_join, publish="optimistic"):
        self.server = server
        self.name = f"{stem}-{secrets.token_hex(2)}-{DIFFICULTY}"
        if len(self.name) > 32:
            sys.exit(f"agent name {self.name!r} exceeds 32 characters")
        self.join_id = join_id
        self.once = once
        self.auto_join = auto_join
        self.publish = publish  # "optimistic" or "pessimistic"
        self.nc = self.js = self.kv = None
        self.listings = {}      # gameID -> listing
        self.invites = {}       # gameID -> our invitation
        self.presence_status = 0
        self.current_game = ""
        self.stopping = False

    # ---- lobby plumbing --------------------------------------------------

    async def connect(self):
        self.nc = await nats.connect(self.server, name=self.name)
        self.js = self.nc.jetstream()
        try:
            self.kv = await self.js.key_value(LOBBY_BUCKET)
        except Exception:
            self.kv = await self.js.create_key_value(
                config=jsapi.KeyValueConfig(bucket=LOBBY_BUCKET, storage=jsapi.StorageType.FILE,
                                            limit_marker_ttl=PRESENCE_TTL))
        for name, subject in ((ARCHIVE_STREAM, ARCHIVE_SUBJECT), (REPLAY_STREAM, REPLAY_PREFIX + ">")):
            try:
                await self.js.stream_info(name)
            except Exception:
                # Direct gets serve the replays' markers.
                await self.js.add_stream(
                    config=jsapi.StreamConfig(name=name, subjects=[subject], storage=jsapi.StorageType.FILE,
                                              allow_direct=name == REPLAY_STREAM or None))

    async def publish_presence(self):
        p = {"player_id": self.name, "name": self.name, "status": self.presence_status,
             "agent": True, "last_seen": now_rfc3339()}
        if self.current_game:
            p["game_id"] = self.current_game
        # A KV put with a per-message TTL, which kv.put can't carry: a crashed agent's
        # entry deletes itself.
        await self.js.publish(f"$KV.{LOBBY_BUCKET}.players.{self.name}", dumps(p), msg_ttl=PRESENCE_TTL)

    async def set_presence(self, status, game_id):
        self.presence_status, self.current_game = status, game_id
        with suppress(Exception):  # the heartbeat retries
            await self.publish_presence()

    async def presence_loop(self):
        while not self.stopping:
            try:
                await self.publish_presence()
            except Exception as e:
                log(f"presence: {e}")
            await asyncio.sleep(PRESENCE_SECONDS)

    async def lobby_watch_loop(self):
        """Mirror the lobby KV's listings and our invitations into memory."""
        mirrors = {"games.": self.listings, f"invites.{self.name}.": self.invites}
        async for entry in await self.kv.watchall():
            if entry is None:  # the initial data is in
                continue
            for prefix, mirror in mirrors.items():
                if not entry.key.startswith(prefix):
                    continue
                gid = entry.key.removeprefix(prefix)
                if entry.operation in ("DEL", "PURGE"):
                    mirror.pop(gid, None)
                else:
                    with suppress(ValueError):
                        mirror[gid] = json.loads(entry.value)

    def fresh_invites(self):
        """The (gameID, invitation)s neither declined nor stale, oldest first."""
        out = []
        now = datetime.now(timezone.utc)
        for gid, inv in self.invites.items():
            with suppress(Exception):  # not one we can read
                age = now - datetime.fromisoformat(inv["created_at"])
                if not inv.get("declined") and age.total_seconds() <= INVITE_TTL:
                    out.append((gid, inv))
        return sorted(out, key=lambda invite: invite[1]["created_at"])

    async def consume_invite(self, game_id):
        """Delete an invitation, which tells the inviter it was handled."""
        self.invites.pop(game_id, None)
        with suppress(Exception):
            await self.kv.delete(f"invites.{self.name}.{game_id}")

    async def decline_invite(self, game_id):
        """REWRITE the key with declined=true, for the inviter to see and dismiss."""
        inv = self.invites.pop(game_id, None)
        if inv:
            with suppress(Exception):
                await self.kv.put(f"invites.{self.name}.{game_id}", dumps({**inv, "declined": True}))

    def joinable(self, g):
        """An open competitive game with a free seat this agent may take."""
        players = g.get("players") or []
        return (g.get("mode") == MODE_COMPETITIVE
                and g.get("status") == "created"
                and not g.get("invite_only")
                and len(players) < g.get("player_count", 0)
                and g.get("max_agents", 0) > sum(1 for p in players if p.get("agent")))

    async def select_game(self):
        """The next game: --join's, a fresh invitation's, or the first joinable open one.
        Returns (gameID, invited)."""
        if self.join_id:
            gid, self.join_id = self.join_id, None  # once
            return gid, False
        while not self.stopping:
            invites = self.fresh_invites()
            for gid, inv in invites:
                if gid not in self.listings:  # the game is gone
                    await self.consume_invite(gid)
                elif inv.get("mode") == MODE_COMPETITIVE:
                    return gid, True
                else:
                    log(f"declining invitation from {inv.get('from_name')} (can't play that game)")
                    await self.decline_invite(gid)
            if invites:
                continue
            if self.auto_join:
                for gid, g in sorted(self.listings.items()):
                    if self.joinable(g):
                        return gid, False
            await asyncio.sleep(1.0)
        return None, False

    async def read_listing(self, game_id):
        """A game's listing and its KV revision, (None, 0) when there is none."""
        try:
            entry = await self.kv.get(f"games.{game_id}")
        except Exception:
            return None, 0
        return json.loads(entry.value), entry.revision

    async def write_listing(self, game_id, g, revision):
        """CAS the listing against the revision it was read at. False when somebody else
        wrote it first: read it again and retry."""
        try:
            await self.kv.update(f"games.{game_id}", dumps(g), last=revision)
            return True
        except Exception:
            await asyncio.sleep(0.05)
            return False

    async def join_game(self, game_id, invited):
        """Join (guide §5.2): append ourselves to the KV listing at the LOWEST FREE seat,
        which is our player index for the whole game, then announce it on the game
        stream's roster. Returns the seat, or None if the game can't be joined."""
        while True:
            g, revision = await self.read_listing(game_id)
            if g is None:
                return None
            players = g.get("players") or []
            for p in players:
                if p["player_id"] == self.name:
                    return p.get("seat", 0)  # already joined
            if g.get("status") not in ("created", "starting"):
                return None  # this agent takes no seat in a running game
            if not invited:  # an invitation IS the permission
                if g.get("invite_only") and g.get("creator_id") != self.name:
                    return None
                if g.get("max_agents", 0) <= sum(1 for p in players if p.get("agent")):
                    return None
            taken = {p.get("seat", 0) for p in players}
            seat = next((i for i in range(g["player_count"]) if i not in taken), None)
            if seat is None:
                return None
            summary = {"player_id": self.name, "name": self.name, "ready": False,
                       "team": 0, "team_slot": 0, "agent": True, "seat": seat}
            g["players"] = [*players, summary]
            # A full invite game starts; an open one starts on readiness (toggle_ready).
            full = (len(g["players"]) >= g["player_count"] and g.get("invite_only")
                    and g.get("status") == "created")
            if full:
                g["status"] = "starting"
            if not await self.write_listing(game_id, g, revision):
                continue
            await self.js.publish(f"jetris.game.{game_id}.roster.{self.name}", dumps(summary))
            if full:
                await self.transition_meta(game_id, "starting")
            await self.set_presence(1, game_id)
            if invited:
                await self.consume_invite(game_id)
            return seat

    @staticmethod
    def ready_to_start(g):
        """The start rule (guide §5.3): an invite game needs every seat filled and ready,
        an open competitive game a ready player on every board (every seat)."""
        players = g.get("players") or []
        ready = [p for p in players if p.get("ready")]
        if g.get("invite_only"):
            return len(ready) == len(players) >= g["player_count"]
        return {p.get("seat", 0) for p in ready}.issuperset(range(g["player_count"]))

    async def toggle_ready(self, game_id):
        """Set our ready flag. True when OUR write met the start rule: then WE run the
        countdown. An open game's rule stays met, so there it is the write that moves the
        listing from created to starting."""
        while True:
            g, revision = await self.read_listing(game_id)
            if g is None or g.get("status") == "in_progress":
                return False
            for p in g.get("players") or []:
                if p["player_id"] == self.name:
                    p["ready"] = True
            elected = self.ready_to_start(g)
            if not g.get("invite_only"):
                elected = elected and g.get("status") == "created"
                if elected:
                    g["status"] = "starting"
            if await self.write_listing(game_id, g, revision):
                return elected

    async def unjoin_game(self, game_id):
        """Walk away (guide §5.7) from a game that never started, or a running OPEN one:
        free our seat in the listing, then purge our roster announcement, or others would
        see a ghost opponent. A started invite game keeps our seat for us."""
        while True:
            g, revision = await self.read_listing(game_id)
            if g is None:
                return
            status, invite_only = g.get("status"), g.get("invite_only")
            if status not in ("created", "starting") and (invite_only or status != "in_progress"):
                return
            if invite_only:  # the meta tells whether it has started
                with suppress(Exception):
                    meta, _ = await self.fetch_meta(game_id)
                    if meta["status"] not in ("created", "starting"):
                        return
            players = g.get("players") or []
            g["players"] = [p for p in players if p["player_id"] != self.name]
            if len(g["players"]) == len(players):
                return
            if status == "starting" and not self.ready_to_start(g):
                g["status"] = "created"
            if not await self.write_listing(game_id, g, revision):
                continue
            with suppress(Exception):
                await self.js.purge_stream(f"JETRIS_GAME_{game_id}",
                                           subject=f"jetris.game.{game_id}.roster.{self.name}")
            log(f"left game {game_id}")
            return

    async def set_listing_status(self, game_id, status):
        """Mirror the meta's status onto the listing, where the lobbies read it."""
        for _ in range(5):
            g, revision = await self.read_listing(game_id)
            if g is None or g.get("status") not in ("created", "starting"):
                return
            g["status"] = status
            if await self.write_listing(game_id, g, revision):
                return

    async def fetch_meta(self, game_id):
        """The game's meta and the sequence to CAS it against."""
        raw = await self.js.get_last_msg(f"JETRIS_GAME_{game_id}",
                                         f"jetris.game.{game_id}.meta", direct=True)
        return json.loads(raw.data), raw.seq

    async def write_meta(self, game_id, meta, seq):
        await self.js.publish(f"jetris.game.{game_id}.meta", dumps(meta), headers={H_EXPECT_LAST: str(seq)})

    async def transition_meta(self, game_id, status):
        """CAS the meta to a new status, never out of a completed game."""
        for _ in range(5):
            try:
                meta, seq = await self.fetch_meta(game_id)
            except Exception:
                return False
            if meta["status"] in ("finished", "archived", "cancelled") and status != "archived":
                return False
            if meta["status"] == status:
                return True
            meta["status"] = status
            if status == "in_progress":
                meta["started_at"] = now_rfc3339()
            if status == "finished":
                meta["finished_at"] = now_rfc3339()
            try:
                await self.write_meta(game_id, meta, seq)
                return True
            except Exception:
                await asyncio.sleep(0.05)
        return False

    async def run_countdown(self, game_id):
        subject = f"jetris.game.{game_id}.countdown"
        for i in range(5, -1, -1):
            await self.js.publish(subject, dumps({"seconds": i}))
            await asyncio.sleep(1.0 if i else 0.7)
        if await self.transition_meta(game_id, "in_progress"):
            await self.set_listing_status(game_id, "in_progress")

    # ---- the wire: atomic CAS batches to our own cell subjects -----------

    @staticmethod
    def cell_messages(game, ordered, expect):
        """The (subject, payload, headers) of each cell of a batch. A cell for which
        expect(rc) holds carries a per-subject CAS: the sequence we know its last write
        by, which must still be the last."""
        return [(game.cell_subject(*rc), cell_payload(cell),
                 {H_EXPECT_LAST: str(game.seqs.get(rc, 0))} if expect(rc) else {})
                for rc, cell in ordered]

    @staticmethod
    def stamp_batch(msgs):
        """Make the messages ONE atomic batch (guide §4.3): a shared ID, consecutive batch
        sequences, and the commit mark on the last. All are stored, or none."""
        batch_id = secrets.token_hex(11)
        for i, (_subject, _payload, headers) in enumerate(msgs, 1):
            headers[H_BATCH_ID], headers[H_BATCH_SEQ] = batch_id, str(i)
        msgs[-1][2][H_BATCH_COMMIT] = "1"

    async def send_batch(self, msgs):
        """Send the messages, the first (flow control) and the last (the commit) as
        requests. Returns the stream sequence of the last: the others' are the ones right
        before it."""
        seq = 0
        for i, (subject, payload, headers) in enumerate(msgs):
            if i in (0, len(msgs) - 1):
                seq = read_ack(await self.nc.request(subject, payload, timeout=5, headers=headers))
            else:
                await self.nc.publish(subject, payload, headers=headers)
        return seq

    async def publish_batch(self, game, cells, cas):
        """Publish cell updates, ((row, col), cell or None for an empty one), as ONE atomic
        batch. With cas, a cell written behind our back drops it all (CASFailure)."""
        ordered = batch_order(cells)
        msgs = self.cell_messages(game, ordered, lambda rc: cas)
        if len(msgs) > 1:  # a batch of one is just a plain publish
            self.stamp_batch(msgs)
        game.note_written([rc for rc, _ in ordered], await self.send_batch(msgs))

    async def publish_batch_pipelined(self, game, cells, flash_cells):
        """Send one move batch WITHOUT awaiting its commit ack (guide §4.3), and return
        whether it went out. A cell that an un-acked batch wrote carries NO expectation:
        its sequence is unknown until that ack, and nobody else writes our own board. A
        task folds the ack in; a lost batch BREAKS the pipeline, and the caller settles.
        At MAX_INFLIGHT batches in flight the next one waits for a slot."""
        ordered = batch_order(cells)
        keys = [rc for rc, _cell in ordered]
        async with game.pipe_cond:
            while game.inflight >= MAX_INFLIGHT and not game.pipe_broken:
                await game.pipe_cond.wait()
            if game.pipe_broken:
                return False
            msgs = self.cell_messages(game, ordered, lambda rc: not game.inflight_cells[rc])
            if len(msgs) > 1:
                self.stamp_batch(msgs)
            inbox = self.nc.new_inbox()
            ack_sub = await self.nc.subscribe(inbox)
            for i, (subject, payload, headers) in enumerate(msgs, 1):
                await self.nc.publish(subject, payload, reply=inbox if i == len(msgs) else "", headers=headers)
            game.inflight_cells.update(keys)
            game.inflight += 1
        task = asyncio.create_task(self._await_commit(game, keys, flash_cells, ack_sub))
        game.ack_tasks.add(task)
        task.add_done_callback(game.ack_tasks.discard)
        return True

    async def _await_commit(self, game, keys, flash_cells, ack_sub):
        """Resolve one pipelined batch: note the sequences its cells got, or break the
        pipeline."""
        seq, err = 0, None
        try:
            seq = read_ack(await ack_sub.next_msg(timeout=ACK_TIMEOUT))
            if not seq:
                err = "nobody took the batch"
        except Exception as exc:
            err = exc
        finally:
            with suppress(Exception):
                await ack_sub.unsubscribe()
        async with game.pipe_cond:
            game.inflight -= 1
            game.inflight_cells.subtract(keys)
            if err is None:
                game.note_written(keys, seq)
            else:
                if not isinstance(err, CASFailure):
                    log(f"pipelined batch: {err}")
                elif not game.pipe_broken:
                    await game.flash(flash_cells)
                game.pipe_broken = True
            game.pipe_cond.notify_all()

    async def publish_gated_batch(self, game, txn, cells):
        """Publish one BULK TRANSFORM (garbage, a clear's collapse) as an atomic batch
        whose first message is the board's txn register with a CAS: the gate. A
        transform computed on a stale board is rejected whole, and applied exactly once.
        The cells carry no expectation of their own."""
        ordered = batch_order(cells)
        register = dumps({k: v for k, v in txn.items() if v or k == "applied"})
        msgs = [(game.txn_subject(), register, {H_EXPECT_LAST: str(game.txn_seq)}),
                *self.cell_messages(game, ordered, lambda rc: False)]
        self.stamp_batch(msgs)
        seq = await self.send_batch(msgs)
        game.note_written([rc for rc, _ in ordered], seq)
        game.txn_seq, game.txn_applied = seq - len(ordered), txn["applied"]

    # ---- the replay archive (guide §5 step 6) ----------------------------
    #
    # Before a finished game's stream is deleted, all of it is copied into the shared
    # JETRIS_REPLAY stream as jetris.replay.<gameID>.<original tail>, with the original
    # timestamp in a Jetris-Ts header, and a .done marker LAST. A replay is kept while its
    # game is among the best of its bucket (mode, with or without agents), among the most
    # recent, or pinned (a pins.<gameID> key in the lobby KV). Every archiver works out
    # the same set from the same records, and purges the displaced replays FIRST.

    REPLAY_TOP_N, REPLAY_RECENT_N = 10, 25

    @staticmethod
    def _seq_ts(msg):
        """A consumed message's stream sequence and ORIGINAL timestamp in integer
        nanoseconds, off its $JS.ACK reply subject, of 9 tokens or the longer form with a
        domain and an account hash."""
        t = msg.reply.split(".")
        return (int(t[5]), int(t[7])) if len(t) == 9 else (int(t[7]), int(t[9]))

    @staticmethod
    def _recent_key(rec):
        fin = rec["_fin"]
        return -fin.timestamp() if fin else 0.0, rec["game_id"]

    @staticmethod
    def _rank_key(rec):
        """What a replay ranks by: the game's score, the shorter game, the newer finish,
        the game ID."""
        if rec.get("mode") == 0:  # cooperative: the shared total
            best = rec.get("total_score", 0)
        elif rec.get("mode") == 2 and rec.get("team_scores"):  # teams: the best team
            best = max(0, *rec["team_scores"])
        else:
            best = max([0, *(p.get("score", 0) for p in rec.get("players") or [])])
        dur = (rec["_fin"] - rec["_start"]).total_seconds() if rec["_start"] and rec["_fin"] else 0.0
        return -best, max(dur, 0.0), *Agent._recent_key(rec)

    @staticmethod
    def _with_times(rec):
        """The record with its times decoded, for the keys above."""
        return {**rec, **{k: datetime.fromisoformat(rec[f]) if rec.get(f) else None
                          for k, f in (("_start", "started_at"), ("_fin", "finished_at"))}}

    async def _archive_records(self):
        """Every archive record by game ID, up to the last one stored now."""
        last = (await self.js.stream_info(ARCHIVE_STREAM)).state.last_seq
        recs, seq = {}, 0
        if not last:
            return recs
        sub = await self.js.subscribe(ARCHIVE_SUBJECT, stream=ARCHIVE_STREAM, ordered_consumer=True)
        deadline = time.monotonic() + 10.0
        try:
            while seq < last and time.monotonic() < deadline:
                try:
                    msg = await sub.next_msg(timeout=deadline - time.monotonic())
                except Exception:
                    break
                seq, _ts = self._seq_ts(msg)
                with suppress(Exception):  # not a record we can read
                    rec = self._with_times(json.loads(msg.data))
                    if rec["game_id"]:
                        recs[rec["game_id"]] = rec
        finally:
            await sub.unsubscribe()
        return recs

    async def _pinned_replays(self):
        pinned = set()
        watcher = await self.kv.watch("pins.>", ignore_deletes=True, meta_only=True)
        try:
            while (e := await watcher.updates(timeout=5.0)) is not None:  # None: the current keys are all in
                pinned.add(e.key.removeprefix("pins."))
        finally:
            await watcher.stop()
        return pinned

    async def _replay_ids(self):
        """The games whose replay is complete: one .done marker subject each."""
        info = await self.js.stream_info(REPLAY_STREAM, subjects_filter=REPLAY_PREFIX + "*.done")
        return [s.removeprefix(REPLAY_PREFIX).removesuffix(".done") for s in info.state.subjects or {}]

    async def _purge_replay(self, gid):
        await self.js.purge_stream(REPLAY_STREAM, subject=f"{REPLAY_PREFIX}{gid}.>")

    async def archive_replay(self, record):
        """Apply the retention policy for the record we JUST published, then copy our game.
        Best-effort: a failed copy is purged again, and the game has no replay."""
        gid = record["game_id"]
        try:
            recs = await self._archive_records()
        except Exception as e:
            log(f"replay {gid}: can't read the archive records: {e}")
            return
        recs[gid] = self._with_times(record)  # whether or not the drain caught it yet
        buckets = {}
        for r in recs.values():
            agents = any(p.get("agent") for p in r.get("players") or [])
            buckets.setdefault((r.get("mode"), agents), []).append(r)
        kept = [r for b in buckets.values() for r in sorted(b, key=self._rank_key)[:self.REPLAY_TOP_N]]
        kept += sorted(recs.values(), key=self._recent_key)[:self.REPLAY_RECENT_N]
        try:
            # Pins that cannot be read purge NOTHING: the purge is the irreversible step.
            keep = {r["game_id"] for r in kept} | await self._pinned_replays()
            for old in await self._replay_ids():
                if old in recs and old not in keep:
                    await self._purge_replay(old)
        except Exception as e:
            log(f"replay {gid}: displacement: {e}")
        try:
            await self._copy_game_to_replay(gid)
            log(f"replay {gid}: archived")
        except Exception as e:
            log(f"replay {gid}: {e!r}")
            with suppress(Exception):
                await self._purge_replay(gid)

    async def _copy_game_to_replay(self, gid):
        """Republish the game stream's messages without their headers, whose CAS
        expectations are about the game's stream. The marker goes last, once every copy
        is acked."""
        stream = f"JETRIS_GAME_{gid}"
        last = (await self.js.stream_info(stream)).state.last_seq
        if not last:
            raise RuntimeError("empty game stream")
        prefix = f"jetris.game.{gid}."
        sub = await self.js.subscribe(prefix + ">", stream=stream, ordered_consumer=True)
        pending, copied, seq = [], 0, 0
        try:
            while seq < last:
                msg = await sub.next_msg(timeout=10.0)
                seq, ts = self._seq_ts(msg)
                pending.append(await self.js.publish_async(
                    f"{REPLAY_PREFIX}{gid}.{msg.subject.removeprefix(prefix)}", msg.data,
                    headers={"Jetris-Ts": str(ts)}))
                copied += 1
                if len(pending) >= 512 or seq >= last:
                    await asyncio.wait_for(asyncio.gather(*pending), timeout=10.0)
                    pending = []
        finally:
            for f in pending:
                f.cancel()
            await sub.unsubscribe()
        await self.js.publish(f"{REPLAY_PREFIX}{gid}.done", dumps({"game_id": gid, "msgs": copied}))

    # ---- one game --------------------------------------------------------

    async def play(self, game_id, player_idx):
        try:
            return await Game(self, game_id, player_idx).run()
        finally:
            await self.set_presence(0, "")

    async def run(self):
        await self.connect()
        log(f"{self.name} connected to {self.server}")
        tasks = [asyncio.create_task(self.presence_loop()),
                 asyncio.create_task(self.lobby_watch_loop())]
        try:
            while not self.stopping:
                game_id, invited = await self.select_game()
                if game_id is None:
                    break
                idx = await self.join_game(game_id, invited)
                if idx is None:
                    if invited:
                        await self.decline_invite(game_id)
                    await asyncio.sleep(1.0)
                    continue
                log(f"joined game {game_id} as player {idx}")
                won = await self.play(game_id, idx)
                if won is None:
                    log(f"game {game_id} never started")
                else:
                    log(f"game {game_id} over: {'won' if won else 'lost'}")
                if self.once:
                    break
        finally:
            self.stopping = True
            for t in tasks:
                t.cancel()
            with suppress(Exception):
                await self.kv.delete(f"players.{self.name}")
            await self.nc.drain()


class Game:
    """One competitive game: this class IS the engine for our own board."""

    def __init__(self, agent, game_id, player_idx):
        self.a = agent
        self.id = game_id
        self.stream = f"JETRIS_GAME_{game_id}"
        self.idx = player_idx
        self.locked = {}          # (r,c) -> settled cell
        self.seqs = {}            # (r,c) -> last stream sequence, the CAS expectation
        self.piece = None         # (type, orient, row, col) while one is falling
        self.piece_idx = 0
        self.score = 0
        self.lines = 0
        self.b2b = False          # in a Back-to-Back chain
        self.combo_run = 0        # consecutive clearing locks
        self.guideline = False    # meta guideline_garbage
        self.line_goal = 0        # meta line_goal
        self.goal_decided = False
        self.goal_won = False
        self.goal_winner = ""
        self.next_gravity = 0.0   # when the next row falls (monotonic seconds)
        # What the players' events told us, by player ID.
        self.totals = {}          # -> (total_score, total_lines)
        self.pieces = {}          # -> piece_count
        self.stats = defaultdict(Counter)  # -> the record's stats tally, ours too
        self.results = {}         # -> their game_over
        self.out_at = {}          # -> when the stream stamped their game_over
        self.eliminated = set()
        self.had_rivals = False   # an open game's rivals may leave
        self.lock = asyncio.Lock()  # serializes board changes and their publishes
        self.started = asyncio.Event()
        self.ended = asyncio.Event()
        self.dead = False         # we topped out
        self.meta = None
        self.roster = []
        # The garbage registers (guide §4.4): the rows OWED to this board, which attackers
        # add to, and the rows APPLIED, in our txn register.
        self.garbage_owed = 0
        self.garbage_by = 0
        self.txn_applied = 0
        self.txn_seq = 0          # the gate's CAS expectation
        # The pipeline (guide §4.3).
        self.inflight = 0         # un-acked move batches
        self.inflight_cells = Counter()  # (r,c) -> how many of them write it
        self.pipe_broken = False  # one was lost, and the board is not repaired yet
        self.pipe_cond = asyncio.Condition()  # guards the three above
        self.ack_tasks = set()

    def cell_subject(self, r, c, player=None):
        return f"jetris.game.{self.id}.player.{player or self.a.name}.playfield.cell.{r}.{c}"

    def garbage_subject(self, player=None):
        return f"jetris.game.{self.id}.player.{player or self.a.name}.playfield.garbage"

    def txn_subject(self):
        return f"jetris.game.{self.id}.player.{self.a.name}.playfield.txn"

    # ---- consumers -------------------------------------------------------

    async def follow(self, subject, handle):
        """Hand every message on a subject of the game stream, from its start, to
        handle(message, its JSON)."""
        sub = await self.a.js.subscribe(subject, stream=self.stream, ordered_consumer=True)
        try:
            async for msg in sub.messages:
                await handle(msg, loads(msg.data))
        finally:
            # Or the client goes on recreating it on the deleted stream.
            await sub.unsubscribe()

    async def meta_loop(self):
        async def handle(_msg, meta):
            self.meta = meta
            if meta["status"] == "in_progress":
                self.started.set()
            if meta["status"] in ("finished", "archived", "cancelled"):
                self.ended.set()

        try:
            await self.follow(f"jetris.game.{self.id}.meta", handle)
        except Exception:
            self.ended.set()  # the stream is gone, and the game with it

    async def events_loop(self):
        async def handle(msg, ev):
            kind, pid = ev.get("kind"), ev.get("player_id")
            if kind == "line_clear":
                self.fold(ev)
                self.check_line_goal(ev)
            elif kind == "game_over":
                self.out_at[pid] = msg.metadata.timestamp
                self.fold(ev)
                self.eliminated.add(pid)
                if pid != self.a.name:
                    self.results[pid] = ev

        try:
            await self.follow(f"jetris.game.{self.id}.events.>", handle)
        except Exception:
            self.ended.set()

    def fold(self, ev):
        """Fold another player's event. Its totals are cumulative, so a lost one is made up
        for by the next, and one that moves nothing is a replay."""
        pid = ev.get("player_id")
        if pid == self.a.name:
            return  # our own echo: counted when we scored it
        last = self.totals.get(pid, (0, 0))
        now = (ev.get("total_score", 0), ev.get("total_lines", 0))
        if now[0] < last[0] or now[1] < last[1]:
            return
        self.totals[pid] = now
        self.pieces[pid] = max(self.pieces.get(pid, 0), ev.get("piece_count", 0))
        if ev.get("kind") == "line_clear" and now != last:
            tally(self.stats[pid], Clear.of_event(ev), ev.get("t_spin", 0), self.guideline)

    def check_line_goal(self, ev):
        """The first board to clear the meta's line_goal wins (guide §5): decided on the
        ordered event stream, our own echo included, so that every engine agrees."""
        if self.line_goal <= 0 or self.goal_decided:
            return
        pid = ev.get("player_id")
        lines = self.lines if pid == self.a.name else self.totals.get(pid, (0, 0))[1]
        if lines >= self.line_goal:
            self.goal_decided, self.goal_won, self.goal_winner = True, pid == self.a.name, pid
            log(f"line goal reached by {pid}: {'we win' if self.goal_won else 'we lose'}")
            self.ended.set()

    async def garbage_loop(self):
        """Apply the garbage our register says we are owed: a cumulative total, so a missed
        message is made up for by the next."""
        async def handle(_msg, reg):
            self.garbage_owed = max(self.garbage_owed, reg.get("total", 0))
            self.garbage_by = reg.get("by", 0)
            if self.garbage_owed > self.txn_applied and not self.dead:
                await self.apply_owed_garbage()

        with suppress(Exception):
            await self.follow(self.garbage_subject(), handle)

    async def read_register(self, subject):
        """A register's value and sequence, ({}, 0) when it was never written."""
        try:
            raw = await self.a.js.get_last_msg(self.stream, subject, direct=True)
            return loads(raw.data), raw.seq
        except Exception:
            return {}, 0

    async def refresh_registers(self):
        txn, self.txn_seq = await self.read_register(self.txn_subject())
        self.txn_applied = txn.get("applied", 0)
        owed, _seq = await self.read_register(self.garbage_subject())
        self.garbage_owed = max(self.garbage_owed, owed.get("total", 0))
        self.garbage_by = owed.get("by", self.garbage_by)

    def note_written(self, keys, seq):
        """Take in the sequences a batch gave its cells: consecutive, ending at seq."""
        for s, rc in enumerate(keys, seq - len(keys) + 1):
            self.seqs[rc] = max(s, self.seqs.get(rc, 0))

    # ---- our engine ------------------------------------------------------

    @property
    def height(self):
        return 24  # 4 headroom + 20 visible

    def gravity_now(self):
        """Seconds per row at our level."""
        return gravity_interval(level_of(self.lines))

    def active_cells(self):
        return piece_cells(*self.piece) if self.piece else []

    def active_cells_at(self, piece):
        """The updates that write a falling piece: each cell says which piece it is part
        of, and where that stands."""
        pt, orient, row, col = piece
        cell = {"t": pt, "a": True, "r": orient, "ar": row, "ac": col}
        return [(rc, cell) for rc in piece_cells(*piece)]

    async def publish_piece_move(self, new):
        """Batch the piece's move to `new`, vacating the cells it leaves. False when the
        batch was lost, the board then being as the stream has it."""
        old = self.active_cells()
        # (batch_order lets a cell the piece still covers win over its vacate)
        cells = [(rc, None) for rc in old] + self.active_cells_at(new)
        if self.a.publish != "pessimistic":
            if not await self.a.publish_batch_pipelined(self, cells, old):
                await self.settle()
                return False
        else:
            try:
                await self.a.publish_batch(self, cells, cas=True)
            except CASFailure:
                await self.flash(old)
                await self.resync()
                return False
        self.piece = new  # optimistic: the ack is still to come
        return True

    async def settle(self):
        """The barrier (guide §4.3) before a write that must be exact (a spawn, a lock, a
        transform): wait for the batches in flight, and repair the board if one was lost.
        True when it was, and the caller must plan again."""
        async with self.pipe_cond:
            while self.inflight:
                await self.pipe_cond.wait()
            if not self.pipe_broken:
                return False
            self.pipe_broken = False
        await self.repair()
        return True

    async def settle_for_lock(self, pos):
        """settle() before a lock at pos. True when the piece is no longer there."""
        return await self.settle() or self.piece != pos

    async def repair(self):
        """Recover from a lost pipelined batch (guide §4.3): take the board as the stream
        has it, our piece included, and vacate the STRAY cells that the batches behind
        the loss left."""
        for _ in range(3):
            snap = await self.resync()
            own = self.active_cells()
            strays = [(rc, None) for rc, cell in snap.items() if cell.get("a") and rc not in own]
            if not strays:
                return
            try:
                await self.a.publish_batch(self, strays, cas=True)
                log(f"pipeline repaired: {len(strays)} stray cell(s) vacated")
                return
            except CASFailure:
                continue
        log("repair: gave up after 3 attempts — the next resync converges")

    async def flash(self, cells):
        """Show the spectators a dropped write (core NATS, never the stream)."""
        await self.a.nc.publish(f"jetris.flash.{self.id}.{self.a.name}",
                                dumps({"pi": self.idx, "tm": 0, "c": [[r, c] for r, c in cells]}))

    async def resync(self):
        """Refetch our board, contents and sequences, from the stream. Returns it as
        {(r,c): cell}."""
        self.locked, self.seqs, self.piece = {}, {}, None
        snap = {}
        for rc in ((r, c) for r in range(self.height) for c in range(WIDTH)):
            cell, seq = await self.read_register(self.cell_subject(*rc))
            if not seq:
                continue  # never written
            self.seqs[rc], snap[rc] = seq, cell
            if cell.get("a"):
                self.piece = tuple(cell.get(k, 0) for k in ("t", "r", "ar", "ac"))
            elif cell.get("o"):
                self.locked[rc] = cell
        return snap

    async def spawn(self):
        await self.settle()
        if self.piece:
            # A repair adopted a live piece: play it on, or its cells would be orphaned.
            if not self.next_gravity:
                self.next_gravity = time.monotonic() + self.gravity_now()
            return
        new = (piece_at(self.meta["seed"], self.piece_idx, self.meta.get("bag", "")), 0, 2, (WIDTH - 4) // 2)
        if not can_place(self.locked, self.height, piece_cells(*new)):
            raise GameOver()
        try:
            await self.a.publish_batch(self, self.active_cells_at(new), cas=True)
            self.piece = new
        except CASFailure:
            await self.flash(piece_cells(*new))
            await self.resync()
        self.next_gravity = time.monotonic() + self.gravity_now()

    async def lock_piece(self, fell=0):
        """Settle the piece `fell` rows below where it is, then clear, score and move on to
        the next one. The lock carries no CAS: nobody else writes our board."""
        pt, orient, row, col = self.piece
        cell = {"o": True, "t": pt}
        if self.idx:
            cell["pi"] = self.idx
        landed = dict.fromkeys(piece_cells(pt, orient, row + fell, col), cell)
        await self.a.publish_batch(self, [*((rc, None) for rc in self.active_cells()), *landed.items()], cas=False)
        self.locked.update(landed)
        self.piece = None

        done = completed_rows(self.locked, self.height)
        if not done or not await self.clear_rows(done, fell):
            await self.score_lock(0, fell, [])
        self.piece_idx += 1
        await self.bump_meta_piece_idx()

    def diff(self, new):
        """The cell updates that turn the settled cells into `new`."""
        return [(rc, new.get(rc)) for rc in self.locked.keys() | new.keys() if new.get(rc) != self.locked.get(rc)]

    async def clear_rows(self, rows, fell):
        """Collapse the completed rows as a GATED transform (guide §4.4), then score the
        clear and attack. False when nothing was cleared after all."""
        for attempt in range(3):
            if attempt > 0:
                # Garbage of our own was applied in between: look at the board again.
                await self.refresh_registers()
                await self.resync()
                rows = completed_rows(self.locked, self.height)
                if not rows:
                    return False
            new = {(r + sum(1 for done in rows if done > r), c): cell
                   for (r, c), cell in self.locked.items() if r not in rows}
            try:
                await self.a.publish_gated_batch(
                    self, {"applied": self.txn_applied, "op": "clear", "by": self.idx}, self.diff(new))
            except CASFailure:
                continue
            self.locked = new
            clear = await self.score_lock(len(rows), fell, rows)
            attack = clear.attack_rows(self.guideline)
            if attack:
                await self.bump_victim_ledgers(attack)
            return True
        return False

    async def score_lock(self, lines, fell, cleared_rows):
        """Score the lock that just settled (guide §4.6): the clear at the level BEFORE it,
        plus two points per row of hard drop. In competitive only a clear is announced: a
        drop's points ride on the next event."""
        level = level_of(self.lines)
        clear = Clear()
        if lines > 0:
            self.combo_run += 1
            clear = Clear(lines, combo=self.combo_run - 1, perfect=not self.locked)
            clear.back_to_back = self.b2b and clear.difficult()
            self.b2b = clear.difficult()
        else:
            self.combo_run = 0
        pts = clear.points(level) + 2 * fell
        self.score += pts
        self.lines += lines
        if lines > 0:
            tally(self.stats[self.a.name], clear, 0, self.guideline)
            log(f"cleared {lines} line(s): +{pts}, score {self.score}, level {level_of(self.lines)}")
            await self.publish_line_clear(clear, pts, cleared_rows)
        return clear

    async def publish_line_clear(self, clear, pts, cleared_rows):
        """Announce a clear: its rows as they were before the collapse, its names, and our
        CUMULATIVE totals."""
        ev = {"kind": "line_clear", "player_id": self.a.name, "player_idx": self.idx,
              "lines_cleared": clear.lines, "cleared_rows": cleared_rows, "score": pts,
              "team": 0, "total_score": self.score, "total_lines": self.lines,
              "piece_count": self.piece_idx + 1}  # the locking one included
        if clear.back_to_back:
            ev["back_to_back"] = True
        if clear.combo > 0:
            ev["combo"] = clear.combo
        if clear.perfect:
            ev["perfect"] = True
        try:
            await self.a.js.publish(f"jetris.game.{self.id}.events.line_clear.{self.a.name}", dumps(ev))
        except Exception as e:
            log(f"line_clear: {e}")

    async def bump_victim_ledgers(self, lines):
        """Attack: CAS-add `lines` to every surviving opponent's garbage register, a
        cumulative total, so that no attack is ever lost to a simultaneous one."""
        for p in self.roster:
            pid = p["player_id"]
            if pid == self.a.name or pid in self.eliminated:
                continue
            subject = self.garbage_subject(pid)
            for _ in range(20):
                owed, seq = await self.read_register(subject)
                try:
                    read_ack(await self.a.nc.request(
                        subject, dumps({"total": owed.get("total", 0) + lines, "by": self.idx}), timeout=5,
                        headers={H_EXPECT_LAST: str(seq)}))
                    break
                except CASFailure:
                    continue  # another attacker added first: add to theirs
                except Exception as exc:
                    log(f"ledger bump {pid}: {exc}")
                    break

    async def bump_meta_piece_idx(self):
        """Mirror our piece cursor into the meta: informational, so best-effort."""
        with suppress(Exception):
            meta, seq = await self.a.fetch_meta(self.id)
            meta["piece_idx"] = self.piece_idx
            await self.a.write_meta(self.id, meta, seq)

    def hole_columns(self):
        """The empty columns of a raised row, by the meta's garbage_holes (0 = solid)."""
        n = min(max(int(self.meta.get("garbage_holes", 0)), 0), 4)
        return set(random.sample(range(WIDTH), n))

    async def apply_owed_garbage(self):
        """Apply the garbage owed as ONE gated transform (guide §4.4): shift the stack up,
        fill the bottom rows, and lift the falling piece as little as clears the risen
        stack. A piece pushed off the top tops us out, and so do locked cells."""
        async with self.lock:
            await self.settle()
            for _ in range(3):
                n = self.garbage_owed - self.txn_applied
                if n <= 0 or self.dead:
                    return
                causer = self.garbage_by
                garbage = {"o": True, "t": 1, "g": True}
                if causer:
                    garbage["pi"] = causer
                full = any(r < n for r, _c in self.locked)
                new = {(r - n, c): cell for (r, c), cell in self.locked.items() if r >= n}
                holes = self.hole_columns()
                for r in range(self.height - n, self.height):
                    new.update({(r, c): garbage for c in range(WIDTH) if c not in holes})
                    if self.meta.get("random_garbage_holes"):  # every row its own
                        holes = self.hole_columns()
                diff = self.diff(new)
                piece = self.piece
                while piece and not can_place(new, self.height, piece_cells(*piece)):
                    pt, orient, row, col = piece
                    piece = (pt, orient, row - 1, col) if min(piece_cells(*piece))[0] > 0 else None
                if piece != self.piece:
                    # The risen stack takes the cells it needs, the piece the ones it moves to.
                    diff += [(rc, None) for rc in self.active_cells() if rc not in new]
                    diff += self.active_cells_at(piece) if piece else []
                squeezed = self.piece is not None and piece is None
                txn = {"applied": self.garbage_owed, "op": "shrink", "by": self.idx,
                       "topped": [self.idx] if squeezed else [], "full": full}
                try:
                    await self.a.publish_gated_batch(self, txn, diff)
                except CASFailure:
                    await self.refresh_registers()
                    await self.resync()
                    continue
                self.locked, self.piece = new, piece
                log(f"garbage: +{n} row(s) from player {causer}")
                if squeezed or full:
                    self.dead = True  # the play loop raises GameOver on its next step
                return

    # ---- outcome ---------------------------------------------------------

    async def publish_game_over(self):
        """Our one game_over, with our final totals. Every verdict runs on it, so it is
        retried past a blip."""
        ev = {"kind": "game_over", "player_id": self.a.name, "player_idx": self.idx,
              "score": self.score, "level": level_of(self.lines), "piece_count": self.piece_idx,
              "team": 0, "total_score": self.score, "total_lines": self.lines}
        for attempt in range(1, 6):
            try:
                await self.a.js.publish(f"jetris.game.{self.id}.events.game_over.{self.a.name}", dumps(ev))
                return
            except Exception as e:
                log(f"game_over: attempt {attempt} failed: {e}")
                await asyncio.sleep(attempt * 0.25)

    async def archive(self):
        """We finished the game (guide §5.5): elect one archiver by a CAS of the meta to
        archived, publish the ArchiveRecord, archive the replay, then delete the game's
        resources, 5 s after the finish so that every peer has seen the last events."""
        finished = time.monotonic()
        try:
            meta, seq = await self.a.fetch_meta(self.id)
            if meta["status"] != "finished":
                return
            meta["status"] = "archived"
            await self.a.write_meta(self.id, meta, seq)
        except Exception:
            return  # somebody else archives it
        finished_at = meta.get("finished_at") or now_rfc3339()
        record = {
            "version": 4,
            "game_id": self.id, "mode": MODE_COMPETITIVE,
            "player_count": meta["player_count"],
            "players": self.player_results(meta.get("started_at"), finished_at),
            "started_at": meta.get("started_at") or meta["created_at"],
            "finished_at": finished_at,
            "winning_team": -1,
            "boards": await self.board_pictures(),
        }
        if self.line_goal > 0:
            record["line_goal"] = self.line_goal
        try:
            await self.a.js.publish(ARCHIVE_SUBJECT, dumps(record))
        except Exception as e:
            log(f"archive publish: {e}")
            return  # an unlisted game is never ranked: no replay, and the stream stays
        await self.a.archive_replay(record)
        await asyncio.sleep(max(ARCHIVE_GRACE - (time.monotonic() - finished), 0))
        for step in (self.a.js.delete_stream(self.stream), self.a.kv.delete(f"games.{self.id}"),
                     self.a.js.purge_stream(CHAT_STREAM, subject=f"jetris.chat.{self.id}")):
            with suppress(Exception):
                await step
        log(f"archived game {self.id}")

    def player_results(self, started_at, finished_at):
        """The record's `players`: each one's totals, verdict and stats, with the time
        played: from the start to the player's game_over, or to the finish."""
        started = finished = None
        with suppress(ValueError):
            finished = datetime.fromisoformat(finished_at)
            started = datetime.fromisoformat(started_at or "")
        out = []
        for p in self.roster:
            pid = p["player_id"]
            if pid == self.a.name:
                score, lines, pieces = self.score, self.lines, self.piece_idx
            elif pid in self.results:
                ev = self.results[pid]
                score, lines, pieces = (ev.get("total_score", 0), ev.get("total_lines", 0),
                                        ev.get("piece_count", 0))
            else:
                (score, lines), pieces = self.totals.get(pid, (0, 0)), self.pieces.get(pid, 0)
            stats = {k: v for k, v in self.stats[pid].items() if v}
            if started and finished:
                played = int(max(((self.out_at.get(pid) or finished) - started).total_seconds(), 0) * 1000)
                if played:
                    stats["played_ms"] = played
            r = {"player_id": pid, "score": score, "piece_count": pieces, "level": level_of(lines), "stats": stats}
            if lines:
                r["lines"] = lines
            if (pid == self.goal_winner) if self.goal_decided else (pid not in self.eliminated):
                r["winner"] = True
            if p.get("agent"):
                r["agent"] = True
            out.append(r)
        return out

    async def board_pictures(self):
        """Every player's board without its headroom, fetched before the stream goes."""
        pics = []
        for i, pid in enumerate(sorted(p["player_id"] for p in self.roster)):
            cells = []
            for r in range(HEADROOM, self.height):
                for c in range(WIDTH):
                    cell, _seq = await self.read_register(self.cell_subject(r, c, pid))
                    if cell:
                        cells.append({"r": r - HEADROOM, "c": c, "d": cell})
            pics.append({"label": pid, "idx": i, "w": WIDTH, "h": self.height - HEADROOM, "cells": cells})
        return pics

    # ---- the play loop ---------------------------------------------------

    def refresh_roster(self):
        """Take the roster off the listing: an open game's seats come and go. The last one
        is kept once the listing is gone."""
        players = (self.a.listings.get(self.id) or {}).get("players")
        if players:
            self.roster = [dict(p) for p in players]
            if any(p["player_id"] != self.a.name for p in self.roster):
                self.had_rivals = True

    async def run(self):
        """Play the game. Returns whether we won, None if it never started."""
        self.meta, _seq = await self.a.fetch_meta(self.id)
        self.piece_idx = self.meta.get("piece_idx", 0)
        self.guideline = bool(self.meta.get("guideline_garbage"))
        self.line_goal = max(int(self.meta.get("line_goal", 0) or 0), 0)
        if self.line_goal:
            log(f"line goal: the first board to clear {self.line_goal} lines wins")
        self.refresh_roster()
        tasks = [asyncio.create_task(self.meta_loop()),
                 asyncio.create_task(self.events_loop()),
                 asyncio.create_task(self.garbage_loop())]
        try:
            if await self.a.toggle_ready(self.id):
                log("all ready — running the countdown")
                await self.a.run_countdown(self.id)
            deadline = time.monotonic() + START_WAIT
            while not self.started.is_set():
                if self.ended.is_set():
                    return None  # cancelled
                if self.a.stopping or time.monotonic() > deadline:
                    log(f"game {self.id} never started: un-joining")
                    await self.a.unjoin_game(self.id)
                    return None
                with suppress(asyncio.TimeoutError):
                    await asyncio.wait_for(self.started.wait(), timeout=0.5)
            self.refresh_roster()
            log("game started")
            won = await self.play_pieces()
            if self.a.stopping and not self.ended.is_set() and not self.dead:
                await self.leave_running()
                return False
            if won or self.goal_decided:
                # Every player finishes a goal-ended game: the CAS makes it idempotent.
                await self.transition_finished_and_archive()
            else:
                await self.wait_for_end()
            return won
        finally:
            for t in tasks:
                t.cancel()

    async def leave_running(self):
        """Stopped mid-game (guide §5.7): FIRST vacate our falling piece, THEN free the
        seat (an invite game's is kept for us)."""
        async with self.lock:
            await self.settle()
            for _ in range(5):
                if not self.piece:
                    break
                txn = {"applied": self.txn_applied, "op": "vacate", "by": self.idx}
                try:
                    await self.a.publish_gated_batch(self, txn, [(rc, None) for rc in self.active_cells()])
                    self.piece = None
                except CASFailure:
                    await self.refresh_registers()
                    await self.resync()
                except Exception as e:
                    log(f"vacate: {e}")
                    break
        await self.a.unjoin_game(self.id)

    async def play_pieces(self):
        try:
            while not self.ended.is_set() and not self.a.stopping:
                if self.dead:
                    raise GameOver()
                async with self.lock:
                    await self.spawn()
                await asyncio.sleep(min(THINK_PAUSE, PAUSE_ROWS * self.gravity_now()))
                replans = 0
                while self.piece is not None and not self.ended.is_set() and not self.a.stopping:
                    if self.dead:
                        raise GameOver()
                    # Planned from where gravity has the piece by now.
                    plan = plan_placement(self.locked, self.height,
                                          *self.fallen(self.piece, self.rows_owed(time.monotonic())))
                    if plan is None:
                        raise GameOver()
                    if await self.execute(plan, final=replans >= MAX_REPLANS):
                        break
                    replans += 1
                self.refresh_roster()
                if self.win_check():
                    return True
            return not self.dead and self.win_check()
        except GameOver:
            self.dead = True
            await self.publish_game_over()
            log(f"topped out (score {self.score})")
            if len(self.eliminated | {self.a.name}) >= self.meta["player_count"]:
                await self.transition_finished_and_archive()  # a simultaneous draw
            return False

    def win_check(self):
        """Every other board is out, topped out or its seat given up, and ours stands; or
        the line goal decided in our favour."""
        if self.goal_decided:
            return self.goal_won
        others = {p["player_id"] for p in self.roster} - {self.a.name}
        return (others <= self.eliminated if others else self.had_rivals) and not self.dead

    def rows_owed(self, now):
        """How many rows gravity's clock says are due."""
        return 1 + int((now - self.next_gravity) / self.gravity_now()) if now >= self.next_gravity else 0

    def fallen(self, piece, rows):
        """The piece that many rows down, or as far as the stack lets it."""
        pt, o, row, col = piece
        return pt, o, min(row + rows, drop_row(self.locked, self.height, pt, o, row, col)), col

    async def execute(self, plan, final=False):
        """Walk the piece to (orient, col), then hard-drop and lock it. Each turn first
        pays the rows gravity owes as ONE batch, and walks on in the SAME turn, so a fast
        level never keeps the piece from walking. True once the piece has locked, or is
        gone; False to plan again from where it stands, the stack or a garbage raise being
        in its way (with `final` it drops there instead)."""
        target_o, target_c = plan
        while True:
            if self.dead:
                raise GameOver()
            if self.ended.is_set() or self.a.stopping:
                return True
            async with self.lock:
                if self.pipe_broken:
                    await self.settle()
                    return False
                if self.piece is None:
                    return True  # squeezed off by a raise
                at_target = self.piece[1] == target_o and self.piece[3] == target_c
                owed = min(self.rows_owed(time.monotonic()), self.height)
                if owed:
                    self.next_gravity += owed * self.gravity_now()
                    down = self.fallen(self.piece, owed)
                    if down != self.piece:
                        if not await self.publish_piece_move(down):
                            return False
                    elif at_target or final:  # on the stack: lock where it stands
                        if await self.settle_for_lock(down):
                            return False
                        await self.lock_piece()
                        return True
                    else:
                        return False
                pt, o, row, col = self.piece
                if o != target_o:
                    nxt = (pt, (o + 1) % 4, row, col)
                else:
                    nxt = (pt, o, row, col + (target_c > col) - (target_c < col))
                clear = can_place(self.locked, self.height, piece_cells(*nxt))
                if at_target or (final and not clear):
                    if await self.settle_for_lock(self.piece):
                        return False
                    await self.lock_piece(fell=drop_row(self.locked, self.height, pt, o, row, col) - row)
                    return True
                if not clear or not await self.publish_piece_move(nxt):
                    return False
            # The move step: never longer than a row of the level takes.
            await asyncio.sleep(max(min(MOVE_STEP, self.gravity_now()), MIN_STEP))

    async def transition_finished_and_archive(self):
        if await self.a.transition_meta(self.id, "finished"):
            await self.archive()
        self.ended.set()

    async def wait_for_end(self):
        """We lost: linger until the winner archives the game."""
        with suppress(asyncio.TimeoutError):
            await asyncio.wait_for(self.ended.wait(), timeout=120)


# --------------------------------------------------------------------------

def selftest():
    """Offline conformance checks. The sequences come from the repo's internal/rng."""
    expected = {
        42: [2, 3, 4, 1, 0, 5, 6, 6, 0, 5, 4, 2, 3, 1, 2, 1, 4, 3, 6, 5, 0],
        12345: [6, 3, 2, 1, 0, 4, 5, 0, 1, 5, 3, 2, 6, 4, 3, 6, 4, 2, 5, 1, 0],
    }
    for seed, seq in expected.items():
        got = [piece_at(seed, i) for i in range(len(seq))]
        assert got == seq, f"RNG mismatch for seed {seed}: {got} != {seq}"
        bag = sorted(got[:7])
        assert bag == [0, 1, 2, 3, 4, 5, 6], f"first bag not a permutation: {bag}"
        assert [piece_at(seed, i, "triple") for i in range(len(seq))] == seq
    double = {
        42: [6, 5, 2, 3, 0, 3, 2, 4, 1, 4, 0, 1, 6, 5, 4, 5, 4, 1, 3, 1, 3, 6, 0, 2, 5, 6, 0, 2],
        12345: [3, 5, 4, 0, 3, 0, 6, 1, 6, 1, 5, 2, 2, 4, 4, 4, 1, 1, 0, 2, 0, 3, 5, 6, 6, 5, 3, 2],
    }
    for seed, seq in double.items():
        got = [piece_at(seed, i, "double") for i in range(len(seq))]
        assert got == seq, f"double bag mismatch for seed {seed}: {got} != {seq}"
        assert sorted(got[:14]) == sorted(list(range(7)) * 2), f"first double bag not two of each: {got[:14]}"
    none = {
        42: [6, 1, 0, 4, 1, 2, 2, 5, 4, 6, 6, 5, 0, 0, 5, 0, 3, 0, 0, 0, 0],
        12345: [5, 4, 0, 5, 5, 0, 2, 1, 4, 4, 1, 6, 2, 1, 5, 2, 1, 6, 5, 5, 5],
    }
    for seed, seq in none.items():
        got = [piece_at(seed, i, "none") for i in range(len(seq))]
        assert got == seq, f"no-bag mismatch for seed {seed}: {got} != {seq}"
    assert piece_cells(0, 0, 2, 3) == [(3, 3), (3, 4), (3, 5), (3, 6)]  # I spawn
    assert len({tuple(sorted(piece_cells(t, o, 0, 0))) for t in range(7)
                for o in range(4)}) > 7
    assert [level_of(n) for n in (0, 9, 10, 139, 140, 1000)] == [1, 1, 2, 14, 15, 15]
    assert abs(gravity_interval(1) - 1.0) < 1e-9 and 0.006 < gravity_interval(15) < 0.008
    assert Clear(1).points(1) == 100 and Clear(4).points(3) == 2400
    assert Clear(4, back_to_back=True).points(1) == 1200
    assert Clear(2, combo=2).points(2) == 2 * (300 + 100)
    assert Clear(4, back_to_back=True, perfect=True).points(1) == 1200 + 3200
    assert [Clear(n).attack_rows(True) for n in range(5)] == [0, 0, 1, 2, 4]
    assert Clear(4, back_to_back=True).attack_rows(True) == 6
    assert Clear(1, perfect=True).attack_rows(True) == 10 and Clear(3).attack_rows(False) == 3
    assert one_write_a_cell([((5, 5), None), ((5, 5), {"a": True}), ((5, 5), None)]) == [((5, 5), {"a": True})]
    # An I standing in a one-wide shaft, where orientation 0 cannot be, still has a
    # placement.
    wall = {(r, c): {"o": True} for r in range(10, 24) for c in range(WIDTH) if c != 5}
    assert plan_placement(wall, 24, 0, 1, 10, 3) == (1, 3)
    print("selftest OK")


async def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--server", default="nats://localhost:4222")
    ap.add_argument("--name", default=CODENAME,
                    help="agent codename (version stem of the player name)")
    ap.add_argument("--join", default=None, metavar="GAMEID",
                    help="join this specific game instead of scanning the lobby")
    ap.add_argument("--auto-join", action="store_true",
                    help="also join open agent-allowed games (default: invited games only)")
    ap.add_argument("--once", action="store_true", help="play one game, then exit")
    ap.add_argument("--publish", choices=("pessimistic", "optimistic"), default="optimistic",
                    help="how move batches are committed (guide §4.3), the human "
                         "client's MOVE PUBLISHING switch: optimistic = pipelined, "
                         "no expectation on in-flight cells of our own competitive "
                         "board (default); pessimistic = await every commit ack")
    ap.add_argument("--selftest", action="store_true")
    args = ap.parse_args()
    if args.selftest:
        selftest()
        return
    agent = Agent(args.server, args.name, args.join, args.once, args.auto_join,
                  publish=args.publish)
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(sig, lambda: setattr(agent, "stopping", True))
    await agent.run()


if __name__ == "__main__":
    asyncio.run(main())
