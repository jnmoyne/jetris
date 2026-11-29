#!/usr/bin/env python3
"""A minimal Jetris-playing agent in Python.

This agent depends on NOTHING in the jetris repository: it implements the
wire protocol described in ../../jetris-agent-guide.md (with the game rules
from ../../jetris-gameplays.md) directly against NATS/JetStream, as a worked
example that the "any language, only NATS" contract is real.

Scope (deliberately minimal):
  - Plays COMPETITIVE mode only. It accepts invitations to competitive games
    (declining invitations to modes it cannot play); with --auto-join it also
    joins open competitive games that allow agents.
  - Strategy is a naive one-ply greedy: enumerate reachable placements
    (plain in-place rotations + sideways translations + hard drop), score
    each resulting board (lines, holes, height, bumpiness), take the best.
    Gravity never waits for it: the think pause and the move step shrink
    with the level, the rows gravity owes fall as one batch and the walk
    goes on from there in the same turn, and a piece the stack stops short
    of its plan is planned again from where it stands.
    It never uses SRS wall kicks: a kick-free rotation is the first SRS kick
    offset, so its move repertoire is a legal subset of the game's.
  - Fair visibility: decisions use only its own committed board plus its own
    optimistic projection of it (guide §1). It never reads the meta seed
    beyond generating its OWN piece sequence (which the protocol requires
    every peer to do). Games may reveal a piece preview (meta next_count,
    0-6) that an agent MAY plan with — this one keeps its strategy one-ply
    and simply ignores its allowance, which is always legal.
  - Publishing is OPTIMISTIC by default (guide §4.3; --publish, the human
    client's MOVE PUBLISHING switch): a move batch is sent and the next move
    made at once, the commit ack handled when it comes. On its own
    competitive board — the only board this agent plays — it is the only
    writer of its cells, so a cell an un-acked batch already wrote goes out
    with no expectation (there is no teammate to guard it against, and a
    shared board's predicted sequence would only lose to the opponents'
    traffic); every other cell keeps its exact per-subject CAS. A lost batch
    drains the pipeline, refetches the committed board, vacates the strays
    the poisoned batches left, and re-plans; barriers (spawn, lock-in, gated
    transforms) settle the pipeline first so their expectations are exact.
    --publish pessimistic restores the classic one-round-trip-per-batch
    discipline.

Everything it carries as a peer, per the guide:
  presence heartbeat - join via KV CAS at the lowest free seat - roster
  announcement - ready toggle and the start rule - countdown election - its
  own engine (spawn, gravity at the level's speed, lock-in, line clears,
  garbage ledger CAS-adds + gated application, top-out) - scoring by the
  modern table, announced as line_clear events - per-player game_over events
  - the line goal - CAS batch writes with write-through - CAS-failure flashes
  - finish + archive (version 4 record, replay copy) when it wins or a line
  goal ends the game - clean teardown (un-join a game that never starts,
  leave a running open game with its piece vacated).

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
import re
import secrets
import signal
import sys
import time
from datetime import datetime, timezone

import nats
from nats.js import api as jsapi

# --------------------------------------------------------------------------
# Identity (jetris-agent-guide.md §2): <codename>-<instance>-<difficulty>.
# Bump CODENAME whenever this agent's play logic changes.
CODENAME = "example-py"
DIFFICULTY = "easy"  # one fixed strength; the label is part of the name

# Protocol constants (guide §4, gameplays §2/§7).
LOBBY_BUCKET = "JETRIS_LOBBY"
ARCHIVE_STREAM = "JETRIS_ARCHIVE"
ARCHIVE_SUBJECT = "jetris.archive"
CHAT_STREAM = "JETRIS_CHAT"
WIDTH = 10                    # competitive boards are always 10 wide
HEADROOM = 4                  # rows 0..3 are the hidden spawn headroom
REPLAY_STREAM = "JETRIS_REPLAY"
REPLAY_PREFIX = "jetris.replay."
ARCHIVE_GRACE = 5.0           # seconds from the finish before the game's resources go (guide §5)
PRESENCE_SECONDS = 5.0        # presence heartbeat interval
PRESENCE_TTL = 300.0          # per-message TTL on presence writes, 5 minutes like every seat (config.PresenceTTL, guide §5)
INVITE_TTL = 120.0            # invitations are stale after 2 minutes
MODE_COMPETITIVE = 1          # GameMeta/GameListing "mode" (integer on the wire)
START_WAIT = 600.0            # a joined game that never starts is left after this long

# Level and gravity (gameplays §7): level = 1 + lines / 10, 15 at most, from
# this player's OWN lines in competitive; a row falls every
# (0.8 - (L-1) * 0.007)^(L-1) seconds: 1000 ms at level 1, 7 ms at level 15.
MIN_LEVEL, MAX_LEVEL, LINES_PER_LEVEL = 1, 15, 10

# Pacing. Both shrink with the level, or the piece is on the stack under its
# spawn before it moves: the think pause is no longer than PAUSE_ROWS rows of
# gravity, and the step between two moves no longer than one row (and never
# under MIN_STEP).
THINK_PAUSE = 0.15
PAUSE_ROWS = 3
MOVE_STEP = 0.06
MIN_STEP = 0.005
MAX_REPLANS = 3               # re-plans of one piece before it drops where it stands

# Batch-publish headers (guide §4.3; NATS atomic batch publish).
H_BATCH_ID = "Nats-Batch-Id"
H_BATCH_SEQ = "Nats-Batch-Sequence"
H_BATCH_COMMIT = "Nats-Batch-Commit"
H_EXPECT_LAST = "Nats-Expected-Last-Subject-Sequence"
CAS_ERR_CODES = (10071, 10164)  # wrong last seq for subject (plain / batch-constant variant)

# The batch pipeline (guide §4.3): how many move batches may be in flight
# before the next one waits, and how long a commit ack may take before the
# batch counts as lost. One in flight, like the human client's Optimistic switch.
MAX_INFLIGHT = 1
ACK_TIMEOUT = 10.0

# Tetromino cell offsets [piece][orientation] -> 4 (rowOff, colOff) from the
# anchor; orientation 0 is the spawn orientation. Pieces: I O T S Z J L = 0..6.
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


def parse_rfc3339(s):
    """Parse a Go RFC3339Nano timestamp (fractional part may be 9 digits)."""
    s = re.sub(r"(\.\d{6})\d+", r"\1", s)  # trim to microseconds for Python
    return datetime.fromisoformat(s)


# --------------------------------------------------------------------------
# The piece RNG: every peer derives the same deterministic piece sequence from
# GameMeta.Seed — the standard 7-bag, or the double bag / no bag the meta's
# ``bag`` may ask for (guide §1.3). This reproduces Go's math/rand/v2 PCG +
# Fisher-Yates shuffle bit for bit (the sequence is seekable: bag k uses
# PCG(seed, k); no bag uses PCG(seed, index) for one pick).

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
        out = (out * (lo | 1)) & M64
        return out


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
    """Piece type (0..6) at the given global sequence index, dealt the way the
    game's ``bag`` rule says (guide §1.3): the standard 7-bag when absent, the
    double bag under "double" (two of each type shuffled together, fourteen at
    a time), no bag under "none" (every piece an independent uniform draw, the
    first pick off PCG(seed, index)). Anything else is the 7-bag, as the game
    reads it."""
    if bag == "none":
        return _uint64n(_PCG(seed, index), 7)
    pieces = [0, 1, 2, 3, 4, 5, 6]
    if bag == "double":
        pieces = pieces + pieces
    n = len(pieces)
    bagno, pos = index // n, index % n
    pcg = _PCG(seed, bagno)
    for i in range(n - 1, 0, -1):
        j = _uint64n(pcg, i + 1)
        pieces[i], pieces[j] = pieces[j], pieces[i]
    return pieces[pos]


# --------------------------------------------------------------------------
# Board model. `locked` holds settled cells only (dict of (r,c) -> cell dict);
# the single active piece is tracked separately as (type, orient, row, col).
# `seqs` tracks the last known stream sequence per cell subject — the CAS
# expectation for the next write to that cell (0 = never written).

def piece_cells(pt, orient, row, col):
    return [(row + dr, col + dc) for dr, dc in PIECES[pt][orient % 4]]


def can_place(locked, height, cells):
    for r, c in cells:
        if r < 0 or r >= height or c < 0 or c >= WIDTH:
            return False
        if (r, c) in locked:
            return False
    return True


def drop_row(locked, height, pt, orient, row, col):
    while can_place(locked, height, piece_cells(pt, orient, row + 1, col)):
        row += 1
    return row


def completed_rows(locked, height):
    """Full rows that can clear: every cell settled and at least one of them a
    player's. A solid garbage row is permanent; a garbage row raised with holes
    clears like any other line once the holes are filled (gameplays §4)."""
    out = []
    for r in range(height):
        cells = [locked.get((r, c)) for c in range(WIDTH)]
        if all(c is not None for c in cells) and any(not c.get("g") for c in cells):
            out.append(r)
    return out


def evaluate(locked, height):
    """Classic greedy features: fewer holes, lower stack, flatter surface."""
    heights, holes = [], 0
    for c in range(WIDTH):
        top = None
        for r in range(height):
            if (r, c) in locked:
                top = r
                break
        heights.append(0 if top is None else height - top)
        if top is not None:
            holes += sum(1 for r in range(top + 1, height) if (r, c) not in locked)
    bump = sum(abs(heights[i] - heights[i + 1]) for i in range(WIDTH - 1))
    return -10.0 * holes - 1.0 * sum(heights) - 2.0 * bump


def plan_placement(locked, height, pt, orient, row, col):
    """Enumerate (orientation, column) placements reachable from where the
    piece stands — kick-free rotations in place, counted from the orientation
    it is IN (a piece planned again mid-walk may be turned already), then
    sideways translations — score the board each would leave behind, and
    return the best as (orient, col), or None when it has nowhere to go."""
    orients = []
    for k in range(4):  # orientations reachable by successive in-place rotations
        o = (orient + k) % 4
        if not can_place(locked, height, piece_cells(pt, o, row, col)):
            break
        orients.append(o)
    best, best_score = None, None
    for o in orients:
        for direction in (-1, 1):
            c = col
            while can_place(locked, height, piece_cells(pt, o, row, c)):
                r = drop_row(locked, height, pt, o, row, c)
                after = dict(locked)
                for cell in piece_cells(pt, o, r, c):
                    after[cell] = {"o": True}
                lines = len(completed_rows(after, height))
                score = 200.0 * lines + evaluate(after, height)
                if best_score is None or score > best_score:
                    best, best_score = (o, c), score
                c += direction
                if direction == 1 and c == col:
                    break  # col was covered by the leftward sweep
    return best


# --------------------------------------------------------------------------
# Level, gravity and scoring (gameplays §7 and § Scoring, guide §4.6). Every
# engine on the board plays by the same tables; the peers never recompute our
# score, they fold the cumulative totals our line_clear events announce.

def level_of(lines):
    """The level a line total has reached: 1 at the start, one more every ten
    lines, 15 at most."""
    return min(MIN_LEVEL + max(lines, 0) // LINES_PER_LEVEL, MAX_LEVEL)


def gravity_interval(level):
    """Seconds per row at level L: (0.8 - (L-1) * 0.007)^(L-1)."""
    n = float(min(max(level, MIN_LEVEL), MAX_LEVEL) - 1)
    return (0.8 - n * 0.007) ** n


SPIN_NONE, SPIN_MINI, SPIN_FULL = 0, 1, 2


class Clear:
    """One lock's clear and everything it is valued by. This agent never
    spins (it turns at the top, shifts, drops: a rotation is never its last
    move), but an opponent's line_clear may name a T-spin (t_spin 1 Mini, 2
    full, 3 a 180 spin, which the tables value as a full one), and the
    archive's tally counts the attack it sent."""

    def __init__(self, lines=0, spin=SPIN_NONE, back_to_back=False, combo=0, perfect=False):
        self.lines, self.spin = lines, spin
        self.back_to_back, self.combo, self.perfect = back_to_back, combo, perfect

    @classmethod
    def of_event(cls, ev):
        spin = {1: SPIN_MINI, 2: SPIN_FULL, 3: SPIN_FULL}.get(ev.get("t_spin", 0), SPIN_NONE)
        return cls(ev.get("lines_cleared", 0), spin, bool(ev.get("back_to_back")),
                   ev.get("combo", 0), bool(ev.get("perfect")))

    def difficult(self):
        """A quad, or a T-spin that cleared lines: what starts and extends a
        Back-to-Back chain (only a plain single, double or triple breaks it)."""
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
        """Single 100, Double 300, Triple 500, Quad 800 (T-spin 400/800/1200/
        1600, Mini 100/200/400 for 0/1/2 lines); x1.5 Back-to-Back; +50 per
        combo count; + the perfect-clear bonus (800/1200/1800/2000 for 1-4
        lines, 3200 for a Back-to-Back quad); all times the level BEFORE the
        clear. Drop points are added apart, never multiplied."""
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
        """The garbage the clear sends: one row per line, or under the meta's
        guideline_garbage the modern table — 0/1/2/4 for a plain 1/2/3/4,
        T-spin 2/4/6, Mini 0/1; Back-to-Back +1 (Mini, T-spin single), +2
        (T-spin double, quad) or +3 (T-spin triple); a perfect clear +10."""
        if self.lines <= 0:
            return 0
        if not guideline:
            return self.lines
        n, kind = self._n_kind()
        b2b = 0
        if kind == SPIN_FULL:
            rows, b2b = (0, 2, 4, 6)[n], (0, 1, 2, 3)[n]
        elif kind == SPIN_MINI:
            rows, b2b = (0, 0, 1)[n], 1
        else:
            rows = (0, 0, 1, 2, 4)[n]
            b2b = 2 if n == 4 else 0
        if self.back_to_back and self.difficult():
            rows += b2b
        if self.perfect:
            rows += 10
        return rows


STAT_FIELDS = ("singles", "doubles", "triples", "quads", "t_spins", "mini_t_spins",
               "back_to_backs", "max_combo", "perfect_clears", "attack")


def tally(stats, clear, t_spin, guideline):
    """Count one scoring lock into a player's archive `stats` (guide §5): the
    clear by size, the spin (the event's own t_spin: a Mini that cleared three
    lines scored as a full T-spin but was a Mini), the Back-to-Back, the
    longest combo, the perfect clear and the garbage rows it sent."""
    size = {1: "singles", 2: "doubles", 3: "triples"}.get(clear.lines, "quads" if clear.lines >= 4 else None)
    if size:
        stats[size] = stats.get(size, 0) + 1
    if t_spin == 1:
        stats["mini_t_spins"] = stats.get("mini_t_spins", 0) + 1
    elif t_spin in (2, 3):
        stats["t_spins"] = stats.get("t_spins", 0) + 1
    if clear.back_to_back and clear.difficult():
        stats["back_to_backs"] = stats.get("back_to_backs", 0) + 1
    if clear.lines > 0:
        stats["max_combo"] = max(stats.get("max_combo", 0), clear.combo)
        if clear.perfect:
            stats["perfect_clears"] = stats.get("perfect_clears", 0) + 1
        stats["attack"] = stats.get("attack", 0) + clear.attack_rows(guideline)


def one_write_a_cell(cells):
    """Fold a batch to one update a cell (guide §4.3): two messages for one
    subject in an atomic batch carry the same expectation and the second can
    never match. A cell written beats a cell vacated; of two writes, the
    later."""
    out = {}
    for rc, cell in cells:
        if cell is None and out.get(rc) is not None:
            continue
        out[rc] = cell
    return list(out.items())


# --------------------------------------------------------------------------
# The agent.

class CASFailure(Exception):
    pass


class GameOver(Exception):
    """Raised inside the play loop when this player tops out."""


class Agent:
    def __init__(self, server, stem, join_id, once, auto_join, publish="optimistic"):
        self.server = server
        self.name = f"{stem}-{secrets.token_hex(2)}-{DIFFICULTY}"
        if len(self.name) > 32:
            sys.exit(f"agent name {self.name!r} exceeds 32 characters")
        self.join_id = join_id
        self.once = once
        self.auto_join = auto_join
        self.publish = publish  # "optimistic" (pipelined move batches) or "pessimistic"
        self.nc = self.js = self.kv = None
        self.listings = {}      # gameID -> listing dict (from the KV watcher)
        self.invites = {}       # gameID -> invitation dict (one KV key per game)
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
        try:  # the archive stream normally exists; ensure it like Bootstrap does
            await self.js.stream_info(ARCHIVE_STREAM)
        except Exception:
            await self.js.add_stream(
                config=jsapi.StreamConfig(name=ARCHIVE_STREAM, subjects=[ARCHIVE_SUBJECT],
                                          storage=jsapi.StorageType.FILE))
        try:  # the shared replay stream (guide §5 step 6); direct gets serve its markers
            await self.js.stream_info(REPLAY_STREAM)
        except Exception:
            await self.js.add_stream(
                config=jsapi.StreamConfig(name=REPLAY_STREAM, subjects=[REPLAY_PREFIX + ">"],
                                          storage=jsapi.StorageType.FILE, allow_direct=True))

    async def publish_presence(self):
        p = {"player_id": self.name, "name": self.name, "status": self.presence_status,
             "agent": True, "last_seen": now_rfc3339()}
        if self.current_game:
            p["game_id"] = self.current_game
        # A plain KV put carrying a per-message TTL (kv.put can't carry one),
        # so a crashed agent's entry self-deletes instead of haunting the lobby.
        await self.js.publish(f"$KV.{LOBBY_BUCKET}.players.{self.name}", json.dumps(p).encode(),
                              msg_ttl=PRESENCE_TTL)

    async def presence_loop(self):
        while not self.stopping:
            try:
                await self.publish_presence()
            except Exception as e:
                log(f"presence: {e}")
            await asyncio.sleep(PRESENCE_SECONDS)

    async def lobby_watch_loop(self):
        """Mirror the lobby KV into memory: game listings + our invitation."""
        watcher = await self.kv.watchall()
        async for entry in watcher:
            if entry is None:  # end-of-initial-data marker
                continue
            key, deleted = entry.key, entry.operation in ("DEL", "PURGE")
            if key.startswith("games."):
                gid = key[len("games."):]
                if deleted:
                    self.listings.pop(gid, None)
                else:
                    try:
                        self.listings[gid] = json.loads(entry.value)
                    except Exception:
                        pass
            elif key.startswith(f"invites.{self.name}."):
                gid = key[len(f"invites.{self.name}."):]
                if deleted:
                    self.invites.pop(gid, None)
                else:
                    try:
                        self.invites[gid] = json.loads(entry.value)
                    except Exception:
                        pass

    def fresh_invites(self):
        """Pending (fresh, not declined) invitations, oldest first. A player
        may hold one invitation per game, each under its own KV key."""
        out = []
        for gid, inv in self.invites.items():
            if inv.get("declined"):
                continue
            try:
                age = datetime.now(timezone.utc) - parse_rfc3339(inv["created_at"])
                if age.total_seconds() > INVITE_TTL:
                    continue
            except Exception:
                continue
            out.append((inv.get("created_at", ""), gid, inv))
        return [(gid, inv) for _, gid, inv in sorted(out)]

    async def consume_invite(self, game_id):
        """Accepting (joining) or dropping a stale invitation deletes its key —
        the deletion is what tells the inviter it was handled."""
        self.invites.pop(game_id, None)
        try:
            await self.kv.delete(f"invites.{self.name}.{game_id}")
        except Exception:
            pass

    async def decline_invite(self, game_id):
        """Declining REWRITES the key with declined=true (instead of deleting
        it) so the inviter sees the refusal until they dismiss it."""
        inv = self.invites.pop(game_id, None)
        if not inv:
            return
        inv["declined"] = True
        try:
            await self.kv.put(f"invites.{self.name}.{game_id}",
                              json.dumps(inv).encode())
        except Exception:
            pass

    def joinable(self, g):
        """An open competitive game with a free seat this agent may take."""
        agents = sum(1 for p in (g.get("players") or []) if p.get("agent"))
        return (g.get("mode") == MODE_COMPETITIVE
                and g.get("status") == "created"
                and not g.get("invite_only")
                and len(g.get("players") or []) < g.get("player_count", 0)
                and g.get("max_agents", 0) > agents)

    async def select_game(self):
        """Pick the next game: an explicit --join, a fresh invitation, or the
        first joinable open game. Returns (gameID, invited)."""
        if self.join_id:
            gid, self.join_id = self.join_id, None  # once
            return gid, False
        while not self.stopping:
            handled = False
            for gid, inv in self.fresh_invites():
                if inv.get("mode") == MODE_COMPETITIVE and gid in self.listings:
                    return gid, True
                if gid not in self.listings:  # game gone: drop the stale invite
                    await self.consume_invite(gid)
                else:
                    log(f"declining invitation from {inv.get('from_name')} (can't play that game)")
                    await self.decline_invite(gid)
                handled = True
            if handled:
                continue
            if self.auto_join:
                for gid, g in sorted(self.listings.items()):
                    if self.joinable(g):
                        return gid, False
            await asyncio.sleep(1.0)
        return None, False

    async def join_game(self, game_id, invited):
        """The guide §5.2 join: CAS-append ourselves to the KV listing at the
        LOWEST FREE seat (a seat a departed player freed is the next one
        taken; nobody else's moves), then publish our roster announcement to
        the game stream. Returns our seat — our player index for the whole
        game — or None if the game can't be joined."""
        while True:
            try:
                entry = await self.kv.get(f"games.{game_id}")
            except Exception:
                return None
            g = json.loads(entry.value)
            players = g.get("players") or []
            for p in players:
                if p["player_id"] == self.name:
                    return p.get("seat", 0)  # already joined
            if g.get("status") not in ("created", "starting"):
                return None  # this agent takes no seat in a running game
            if g.get("invite_only") and not invited and g.get("creator_id") != self.name:
                return None
            if not invited:  # an invitation IS the permission (bypasses the policy)
                agents = sum(1 for p in players if p.get("agent"))
                if g.get("max_agents", 0) <= 0 or agents >= g["max_agents"]:
                    return None
            taken = {p.get("seat", 0) for p in players}
            seat = next((i for i in range(g["player_count"]) if i not in taken), None)
            if seat is None:
                return None
            summary = {"player_id": self.name, "name": self.name, "ready": False,
                       "team": 0, "team_slot": 0, "agent": True, "seat": seat}
            players.append(summary)
            g["players"] = players
            # An invite game full -> starting; an open game starts on
            # readiness (toggle_ready), whatever seats stay free.
            full = (len(players) >= g["player_count"] and g.get("invite_only")
                    and g.get("status") == "created")
            if full:
                g["status"] = "starting"
            try:
                await self.kv.update(f"games.{game_id}", json.dumps(g).encode(),
                                     last=entry.revision)
            except Exception:
                await asyncio.sleep(0.05)
                continue  # CAS conflict: retry from a fresh read
            await self.js.publish(f"jetris.game.{game_id}.roster.{self.name}",
                                  json.dumps(summary).encode())
            if full:
                await self.transition_meta(game_id, "starting")
            self.presence_status, self.current_game = 1, game_id
            await self.publish_presence()
            if invited:
                await self.consume_invite(game_id)
            return seat

    @staticmethod
    def ready_to_start(g):
        """The start rule (guide §5.3): an invite game's table is ready when
        every seat is filled and everyone is ready; an open competitive
        game's when every board (every seat) has a ready player on it."""
        players = g.get("players") or []
        if not players:
            return False
        if g.get("invite_only"):
            return all(p.get("ready") for p in players) and len(players) >= g.get("player_count", 0)
        ready = {p.get("seat", 0) for p in players if p.get("ready")}
        return all(seat in ready for seat in range(g.get("player_count", 0)))

    async def toggle_ready(self, game_id):
        """CAS our ready flag; True when OUR write met the start rule, so WE
        run the countdown: in an invite game the toggle that completes the
        set, in an open game the one write that moves the listing from
        created to starting (a toggle that finds it starting is not
        elected)."""
        while True:
            try:
                entry = await self.kv.get(f"games.{game_id}")
            except Exception:
                return False
            g = json.loads(entry.value)
            if g.get("status") == "in_progress":
                return False
            players = g.get("players") or []
            for p in players:
                if p["player_id"] == self.name:
                    p["ready"] = True
            g["players"] = players
            ready = self.ready_to_start(g)
            elected = ready and bool(g.get("invite_only"))
            if ready and not g.get("invite_only") and g.get("status") == "created":
                g["status"] = "starting"
                elected = True
            try:
                await self.kv.update(f"games.{game_id}", json.dumps(g).encode(),
                                     last=entry.revision)
            except Exception:
                await asyncio.sleep(0.05)
                continue
            return elected

    async def unjoin_game(self, game_id):
        """Walk away (guide §5.7): CAS-remove our seat from the listing — a
        game that never started (a "starting" roster the start rule no
        longer holds goes back to "created"), or a running OPEN game, whose
        seat is the next joiner's — then purge our roster announcement so
        nobody discovers a ghost opponent. An invite game's seat is kept for
        us once it has started."""
        while True:
            try:
                entry = await self.kv.get(f"games.{game_id}")
            except Exception:
                return
            g = json.loads(entry.value)
            is_open = not g.get("invite_only")
            status = g.get("status")
            if status not in ("created", "starting") and not (is_open and status == "in_progress"):
                return
            if not is_open:
                try:
                    meta, _ = await self.fetch_meta(game_id)
                    if meta["status"] not in ("created", "starting"):
                        return
                except Exception:
                    pass
            players = g.get("players") or []
            kept = [p for p in players if p["player_id"] != self.name]
            if len(kept) == len(players):
                return
            g["players"] = kept
            if status == "starting" and not self.ready_to_start(g):
                g["status"] = "created"
            try:
                await self.kv.update(f"games.{game_id}", json.dumps(g).encode(),
                                     last=entry.revision)
            except Exception:
                await asyncio.sleep(0.05)
                continue
            try:
                await self.js.purge_stream(f"JETRIS_GAME_{game_id}",
                                           subject=f"jetris.game.{game_id}.roster.{self.name}")
            except Exception:
                pass
            log(f"left game {game_id}")
            return

    async def set_listing_status(self, game_id, status):
        """Mirror the status the meta reached onto the listing (CAS), where
        every lobby reads that the game is on."""
        for _ in range(5):
            try:
                entry = await self.kv.get(f"games.{game_id}")
            except Exception:
                return
            g = json.loads(entry.value)
            if g.get("status") not in ("created", "starting"):
                return  # there already, or past it
            g["status"] = status
            try:
                await self.kv.update(f"games.{game_id}", json.dumps(g).encode(),
                                     last=entry.revision)
                return
            except Exception:
                await asyncio.sleep(0.05)

    async def fetch_meta(self, game_id):
        raw = await self.js.get_last_msg(f"JETRIS_GAME_{game_id}",
                                         f"jetris.game.{game_id}.meta", direct=True)
        return json.loads(raw.data), raw.seq

    async def transition_meta(self, game_id, status):
        """CAS the meta to a new status; never regress a completed game."""
        for _ in range(5):
            try:
                meta, seq = await self.fetch_meta(game_id)
            except Exception:
                return False
            if meta["status"] in ("finished", "archived", "cancelled") and \
               status not in ("archived",):
                return False
            if meta["status"] == status:
                return True
            meta["status"] = status
            if status == "in_progress":
                meta["started_at"] = now_rfc3339()
            if status == "finished":
                meta["finished_at"] = now_rfc3339()
            try:
                await self.js.publish(f"jetris.game.{game_id}.meta",
                                      json.dumps(meta).encode(),
                                      headers={H_EXPECT_LAST: str(seq)})
                return True
            except Exception:
                await asyncio.sleep(0.05)
        return False

    async def run_countdown(self, game_id):
        subject = f"jetris.game.{game_id}.countdown"
        for i in range(5, 0, -1):
            await self.js.publish(subject, json.dumps({"seconds": i}).encode())
            await asyncio.sleep(1.0)
        await self.js.publish(subject, json.dumps({"seconds": 0}).encode())
        await asyncio.sleep(0.7)
        if await self.transition_meta(game_id, "in_progress"):
            await self.set_listing_status(game_id, "in_progress")

    # ---- the wire: atomic CAS batches to our own cell subjects -----------

    async def publish_batch(self, game, cells, cas):
        """Publish cell updates as ONE atomic batch (guide §4.3). `cells` is a
        list of ((row, col), cell-dict-or-None); None vacates (publishes {}).
        Cells are ordered active → locked → empty so a relocating piece never
        transiently vanishes on observers' ordered consumers. With cas=True
        each message carries the per-subject expected-last-sequence; a mismatch
        drops the whole batch (CASFailure). On success the per-cell sequences
        advance by write-through: batch messages get consecutive stream
        sequences ending at the commit ack's."""
        def category(cell):
            if cell and cell.get("a"):
                return 0
            if cell and cell.get("o"):
                return 1
            return 2
        ordered = sorted(one_write_a_cell(cells), key=lambda e: (category(e[1]), e[0][0], e[0][1]))
        n = len(ordered)
        if n == 1:  # a batch of one is just a plain (optionally CAS) publish
            (r, c), cell = ordered[0]
            payload = json.dumps({k: v for k, v in (cell or {}).items() if v}).encode()
            headers = {H_EXPECT_LAST: str(game.seqs.get((r, c), 0))} if cas else None
            resp = await self.nc.request(game.cell_subject(r, c), payload,
                                         timeout=5, headers=headers)
            body = json.loads(resp.data) if resp.data else {}
            if body.get("error"):
                if body["error"].get("err_code") in CAS_ERR_CODES:
                    raise CASFailure(body["error"].get("description", "cas"))
                raise RuntimeError(f"publish: {body['error']}")
            game.seqs[(r, c)] = body["seq"]
            return
        batch_id = secrets.token_hex(11)
        for i, ((r, c), cell) in enumerate(ordered):
            subject = game.cell_subject(r, c)
            payload = json.dumps({k: v for k, v in (cell or {}).items() if v}).encode()
            headers = {H_BATCH_ID: batch_id, H_BATCH_SEQ: str(i + 1)}
            if cas:
                headers[H_EXPECT_LAST] = str(game.seqs.get((r, c), 0))
            last = i == n - 1
            if last:
                headers[H_BATCH_COMMIT] = "1"
            if i == 0 or last:  # first (flow control) and commit are requests
                resp = await self.nc.request(subject, payload, timeout=5, headers=headers)
                body = json.loads(resp.data) if resp.data else {}
                if body.get("error"):
                    if body["error"].get("err_code") in CAS_ERR_CODES:
                        raise CASFailure(body["error"].get("description", "cas"))
                    raise RuntimeError(f"batch publish: {body['error']}")
                if last:
                    commit_seq = body["seq"]
            else:
                await self.nc.publish(subject, payload, headers=headers)
        for i, ((r, c), _cell) in enumerate(ordered):  # write-through
            game.seqs[(r, c)] = commit_seq - (n - 1 - i)

    async def publish_batch_pipelined(self, game, cells, flash_cells):
        """Send one CAS move batch WITHOUT awaiting its commit ack (guide
        §4.3 — the optimistic discipline the contract allows) and return
        whether it went out. A cell an un-acked batch already wrote carries
        NO expectation (its sequence is unknown until that ack, and on our
        own competitive board no one else writes it); every other cell its
        exact per-subject CAS. The whole batch — commit included —
        is published on the calling flow, so the order of commits on the wire
        is the order of the calls; a background task consumes the ack from a
        reply inbox: on success the ACTUAL sequences write through, on a lost
        CAS race (or a missing ack) the pipeline is marked BROKEN and the
        caller settles (drain + repair + re-plan). At MAX_INFLIGHT batches in
        flight the next one waits for a slot."""
        def category(cell):
            if cell and cell.get("a"):
                return 0
            if cell and cell.get("o"):
                return 1
            return 2
        ordered = sorted(one_write_a_cell(cells), key=lambda e: (category(e[1]), e[0][0], e[0][1]))
        n = len(ordered)
        if n == 0:
            return True
        async with game.pipe_cond:
            while game.inflight >= MAX_INFLIGHT and not game.pipe_broken:
                await game.pipe_cond.wait()
            if game.pipe_broken:
                return False
            batch_id = secrets.token_hex(11)
            keys = [rc for rc, _cell in ordered]
            for i, ((r, c), cell) in enumerate(ordered):
                payload = json.dumps({k: v for k, v in (cell or {}).items() if v}).encode()
                headers = {}
                if n > 1:
                    headers[H_BATCH_ID], headers[H_BATCH_SEQ] = batch_id, str(i + 1)
                if not game.inflight_cells.get((r, c)):
                    headers[H_EXPECT_LAST] = str(game.seqs.get((r, c), 0))
                if i == n - 1:
                    if n > 1:
                        headers[H_BATCH_COMMIT] = "1"
                    inbox = self.nc.new_inbox()
                    ack_sub = await self.nc.subscribe(inbox)
                    await self.nc.publish(game.cell_subject(r, c), payload,
                                          reply=inbox, headers=headers)
                else:
                    await self.nc.publish(game.cell_subject(r, c), payload, headers=headers)
            for rc in keys:
                game.inflight_cells[rc] = game.inflight_cells.get(rc, 0) + 1
            game.inflight += 1
        task = asyncio.create_task(self._await_commit(game, keys, flash_cells, ack_sub))
        game.ack_tasks.add(task)
        task.add_done_callback(game.ack_tasks.discard)
        return True

    async def _await_commit(self, game, keys, flash_cells, ack_sub):
        """Resolve one pipelined batch: fold the commit ack in (write-through
        of the ACTUAL sequences — the batch's messages get consecutive stream
        sequences ending at the commit's) or break the pipeline on a loss."""
        seq, lost, err = 0, False, None
        try:
            resp = await ack_sub.next_msg(timeout=ACK_TIMEOUT)
            body = json.loads(resp.data) if resp.data else {}
            if body.get("error"):
                lost = True
                if body["error"].get("err_code") not in CAS_ERR_CODES:
                    err = body["error"]
            else:
                seq = body["seq"]
        except Exception as exc:
            lost, err = True, exc
        finally:
            try:
                await ack_sub.unsubscribe()
            except Exception:
                pass
        async with game.pipe_cond:
            game.inflight -= 1
            for rc in keys:
                game.inflight_cells[rc] -= 1
                if game.inflight_cells[rc] <= 0:
                    del game.inflight_cells[rc]
            if not lost:
                for i, rc in enumerate(keys):
                    s = seq - (len(keys) - 1 - i)
                    if s > game.seqs.get(rc, 0):
                        game.seqs[rc] = s
            else:
                first = not game.pipe_broken
                game.pipe_broken = True
                if err:
                    log(f"pipelined batch: {err}")
                elif first:  # the loss itself was a CAS race: flash it
                    await game.flash(flash_cells)
            game.pipe_cond.notify_all()

    async def publish_gated_batch(self, game, txn, cells):
        """Publish one BULK TRANSFORM (garbage application or line-clear
        collapse) as a single gated atomic batch: message 1 is the board's txn
        register carrying a per-subject CAS expectation — the exactly-once
        gate — and every cell after it is NoCAS (the transform overrides
        in-flight moves; a stale gate atomically rejects the WHOLE batch and
        nothing is stored). Cells keep the active → locked → empty order. On
        success the txn/cell sequences advance by write-through."""
        def category(cell):
            if cell and cell.get("a"):
                return 0
            if cell and cell.get("o"):
                return 1
            return 2
        ordered = sorted(one_write_a_cell(cells), key=lambda e: (category(e[1]), e[0][0], e[0][1]))
        n = len(ordered) + 1  # + the txn register message
        batch_id = secrets.token_hex(11)
        txn_payload = json.dumps({k: v for k, v in txn.items() if v or k == "applied"}).encode()
        headers = {H_BATCH_ID: batch_id, H_BATCH_SEQ: "1",
                   H_EXPECT_LAST: str(game.txn_seq)}
        if n == 1:
            headers[H_BATCH_COMMIT] = "1"
        resp = await self.nc.request(game.txn_subject(), txn_payload, timeout=5, headers=headers)
        body = json.loads(resp.data) if resp.data else {}
        if body.get("error"):
            if body["error"].get("err_code") in CAS_ERR_CODES:
                raise CASFailure(body["error"].get("description", "cas"))
            raise RuntimeError(f"gated batch: {body['error']}")
        commit_seq = body.get("seq", 0)
        for i, ((r, c), cell) in enumerate(ordered):
            payload = json.dumps({k: v for k, v in (cell or {}).items() if v}).encode()
            headers = {H_BATCH_ID: batch_id, H_BATCH_SEQ: str(i + 2)}
            if i == len(ordered) - 1:
                headers[H_BATCH_COMMIT] = "1"
                resp = await self.nc.request(game.cell_subject(r, c), payload,
                                             timeout=5, headers=headers)
                body = json.loads(resp.data) if resp.data else {}
                if body.get("error"):
                    if body["error"].get("err_code") in CAS_ERR_CODES:
                        raise CASFailure(body["error"].get("description", "cas"))
                    raise RuntimeError(f"gated batch: {body['error']}")
                commit_seq = body["seq"]
            else:
                await self.nc.publish(game.cell_subject(r, c), payload, headers=headers)
        # Write-through: the txn is message 1 of n, cells follow.
        game.txn_seq = commit_seq - (n - 1)
        game.txn_applied = txn["applied"]
        for i, ((r, c), _cell) in enumerate(ordered):
            game.seqs[(r, c)] = commit_seq - (n - 1 - (i + 1))

    # ---- the replay archive (guide §5 step 6) ----------------------------
    #
    # After the record is published and before the game stream is deleted,
    # the whole game stream is copied into the shared JETRIS_REPLAY stream
    # under jetris.replay.<gameID>.<original tail>, each copy carrying its
    # ORIGINAL timestamp in a Jetris-Ts header, then a .done marker LAST. A
    # replay is kept while its game is in the keep set: the top 10 of its
    # bucket (mode, with/without agents), the 25 most recent games, or
    # pinned (a pins.<gameID> key in the lobby KV). Every archiver cuts the
    # same set from the same records, and purges the displaced replays
    # FIRST.

    REPLAY_TOP_N, REPLAY_RECENT_N = 10, 25

    @staticmethod
    def _seq_ts(msg):
        """A consumed message's stream sequence and ORIGINAL timestamp
        (integer nanoseconds), off its $JS.ACK reply subject (the short form,
        or the long one with a domain and an account hash)."""
        t = msg.reply.split(".")
        if len(t) == 9:
            return int(t[5]), int(t[7])
        return int(t[7]), int(t[9])

    @staticmethod
    def _rank_key(rec):
        """What a replay ranks by: the best player's score (desc), the
        shorter game, the newer finish, the game ID."""
        best = max([0] + [p.get("score", 0) for p in rec.get("players") or []])
        dur = (rec["_fin"] - rec["_start"]).total_seconds() if rec["_start"] and rec["_fin"] else 0.0
        fin = rec["_fin"].timestamp() if rec["_fin"] else 0.0
        if rec.get("mode") == 0:  # cooperative: the shared total
            best = rec.get("total_score", 0)
        elif rec.get("mode") == 2 and rec.get("team_scores"):  # teams: the best team
            best = max(0, max(rec["team_scores"]))
        return (-best, max(dur, 0.0), -fin, rec.get("game_id", ""))

    async def _archive_records(self):
        """Every archive record (one per game ID), drained off the archive
        stream up to the last sequence it holds now."""
        last = (await self.js.stream_info(ARCHIVE_STREAM)).state.last_seq
        recs = {}
        if not last:
            return recs
        sub = await self.js.subscribe(ARCHIVE_SUBJECT, stream=ARCHIVE_STREAM, ordered_consumer=True)
        deadline = time.monotonic() + 10.0
        try:
            while time.monotonic() < deadline:
                try:
                    msg = await sub.next_msg(timeout=deadline - time.monotonic())
                except Exception:
                    break
                try:
                    rec = json.loads(msg.data)
                    rec["_start"] = parse_rfc3339(rec["started_at"]) if rec.get("started_at") else None
                    rec["_fin"] = parse_rfc3339(rec["finished_at"]) if rec.get("finished_at") else None
                    if rec.get("game_id"):
                        recs[rec["game_id"]] = rec
                except Exception:
                    pass
                if self._seq_ts(msg)[0] >= last:
                    break
        finally:
            await sub.unsubscribe()
        return recs

    async def _pinned_replays(self):
        pinned = set()
        watcher = await self.kv.watch("pins.>", ignore_deletes=True, meta_only=True)
        try:
            while True:
                e = await watcher.updates(timeout=5.0)
                if e is None:  # the current keys are all in
                    break
                pinned.add(e.key[len("pins."):])
        finally:
            await watcher.stop()
        return pinned

    async def _replay_ids(self):
        """The games whose replay is complete: one .done marker subject each."""
        info = await self.js.stream_info(REPLAY_STREAM, subjects_filter=REPLAY_PREFIX + "*.done")
        return [subj[len(REPLAY_PREFIX):-len(".done")] for subj in (info.state.subjects or {})]

    async def archive_replay(self, record):
        """Apply the retention policy for the record we JUST published, then
        copy our game. Best-effort: a failed copy is purged again and the game
        simply has no replay."""
        gid = record["game_id"]
        try:
            recs = await self._archive_records()
        except Exception as e:
            log(f"replay {gid}: can't read the archive records: {e}")
            return
        mine = dict(record, _start=parse_rfc3339(record["started_at"]),
                    _fin=parse_rfc3339(record["finished_at"]))
        recs[gid] = mine  # ours, whether or not the drain caught it yet
        try:
            pinned = await self._pinned_replays()
        except Exception:
            # Pins unreadable: purge NOTHING — the purge is the irreversible step.
            pinned = None
        keep = set()
        buckets = {}
        for r in recs.values():
            agents = any(p.get("agent") for p in r.get("players") or [])
            buckets.setdefault((r.get("mode"), agents), []).append(r)
        for b in buckets.values():
            keep.update(r["game_id"] for r in sorted(b, key=self._rank_key)[:self.REPLAY_TOP_N])
        recent = sorted(recs.values(), key=lambda r: (-(r["_fin"].timestamp() if r["_fin"] else 0.0),
                                                      r["game_id"]))
        keep.update(r["game_id"] for r in recent[:self.REPLAY_RECENT_N])
        if pinned is not None:
            keep |= pinned
            try:
                for old in await self._replay_ids():
                    if old in recs and old not in keep:
                        await self.js.purge_stream(REPLAY_STREAM, subject=f"{REPLAY_PREFIX}{old}.>")
            except Exception as e:
                log(f"replay {gid}: displacement: {e}")
        try:
            await self._copy_game_to_replay(gid)
            log(f"replay {gid}: archived")
        except Exception as e:
            log(f"replay {gid}: {e or type(e).__name__}")
            try:
                await self.js.purge_stream(REPLAY_STREAM, subject=f"{REPLAY_PREFIX}{gid}.>")
            except Exception:
                pass

    async def _copy_game_to_replay(self, gid):
        """Republish every game-stream message: payload verbatim, original
        headers dropped (their CAS expectations reference the dying stream),
        every ack checked; the marker goes last, once every copy landed."""
        stream = f"JETRIS_GAME_{gid}"
        last = (await self.js.stream_info(stream)).state.last_seq
        if not last:
            raise RuntimeError("empty game stream")
        prefix = f"jetris.game.{gid}."
        sub = await self.js.subscribe(prefix + ">", stream=stream, ordered_consumer=True)
        pending, copied = [], 0
        try:
            while True:
                msg = await sub.next_msg(timeout=10.0)
                sseq, ts = self._seq_ts(msg)
                tail = msg.subject[len(prefix):]
                if msg.subject.startswith(prefix) and tail:
                    pending.append(await self.js.publish_async(
                        f"{REPLAY_PREFIX}{gid}.{tail}", msg.data or b"", headers={"Jetris-Ts": str(ts)}))
                    copied += 1
                if len(pending) >= 512 or sseq >= last:
                    for f in pending:
                        await asyncio.wait_for(f, timeout=10.0)  # raises a failed publish's error
                    pending.clear()
                if sseq >= last:
                    break
        finally:
            for f in pending:
                f.cancel()
            await sub.unsubscribe()
        await self.js.publish(f"{REPLAY_PREFIX}{gid}.done",
                              json.dumps({"game_id": gid, "msgs": copied}).encode())

    # ---- one game --------------------------------------------------------

    async def play(self, game_id, player_idx):
        game = Game(self, game_id, player_idx)
        try:
            return await game.run()
        finally:
            self.presence_status, self.current_game = 0, ""
            try:
                await self.publish_presence()
            except Exception:
                pass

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
                    if invited:  # unsatisfiable invitation: decline, don't loop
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
            try:  # clean teardown: free the presence entry
                await self.kv.delete(f"players.{self.name}")
            except Exception:
                pass
            await self.nc.drain()


class Game:
    """One competitive game: this class IS the engine for our own board."""

    def __init__(self, agent, game_id, player_idx):
        self.a = agent
        self.id = game_id
        self.idx = player_idx
        self.locked = {}          # (r,c) -> settled cell dict
        self.seqs = {}            # (r,c) -> last stream seq (CAS expectation)
        self.piece = None         # [type, orient, row, col] while one is falling
        self.piece_idx = 0
        # Our own scoring (guide §4.6): cumulative points and lines, the
        # Back-to-Back chain and the run of consecutive clearing locks.
        self.score = 0
        self.lines = 0
        self.b2b = False
        self.combo_run = 0
        self.guideline = False    # meta guideline_garbage: the modern attack table
        self.line_goal = 0        # meta line_goal: the first board to clear this many lines wins
        self.goal_decided = False
        self.goal_won = False
        self.goal_winner = ""
        # Gravity's schedule: when the next row falls (monotonic seconds).
        self.next_gravity = 0.0
        # What every player's events told us (theirs folded as deltas of
        # their cumulative totals; ours counted as we score): the archive
        # record's per-player figures and stats.
        self.totals = {}          # pid -> (total_score, total_lines) from their events
        self.pieces = {}          # pid -> the highest piece_count their events announced
        self.stats = {}           # pid -> the record's stats tally
        self.results = {}         # pid -> their game_over event
        self.out_at = {}          # pid -> when the stream stamped their game_over
        self.eliminated = set()   # player IDs seen in game_over events
        self.had_rivals = False   # the roster held an opponent once (an open game's may go)
        self.lock = asyncio.Lock()  # serializes board mutations + publishes
        self.started = asyncio.Event()
        self.ended = asyncio.Event()  # set when meta goes finished/archived or stream dies
        self.dead = False         # we topped out
        self.meta = None
        self.roster = []
        # Garbage protocol registers (guide §4.4): rows OWED to this board
        # (attackers CAS-add our garbage register) vs rows APPLIED (recorded in
        # our txn register, whose per-subject CAS gates every bulk transform).
        self.garbage_owed = 0
        self.garbage_by = 0
        self.txn_applied = 0
        self.txn_seq = 0          # txn register's last stream seq — the gate expectation
        # The batch pipeline (guide §4.3): move batches in flight, the cells
        # they wrote (no exact expectation until their acks), and whether a
        # batch was lost (broken until the repair). pipe_cond wakes settlers
        # and slot-waiters; ack_tasks keeps the resolver tasks alive.
        self.inflight = 0
        self.inflight_cells = {}  # (r,c) -> in-flight write count
        self.pipe_broken = False
        self.pipe_cond = asyncio.Condition()
        self.ack_tasks = set()

    def cell_subject(self, r, c):
        return f"jetris.game.{self.id}.player.{self.a.name}.playfield.cell.{r}.{c}"

    def garbage_subject(self, player=None):
        return f"jetris.game.{self.id}.player.{player or self.a.name}.playfield.garbage"

    def txn_subject(self):
        return f"jetris.game.{self.id}.player.{self.a.name}.playfield.txn"

    # ---- consumers -------------------------------------------------------

    async def meta_loop(self):
        try:
            sub = await self.a.js.subscribe(f"jetris.game.{self.id}.meta",
                                            stream=f"JETRIS_GAME_{self.id}",
                                            ordered_consumer=True)
            async for msg in sub.messages:
                meta = json.loads(msg.data)
                self.meta = meta
                if meta["status"] == "in_progress":
                    self.started.set()
                if meta["status"] in ("finished", "archived", "cancelled"):
                    self.ended.set()
        except Exception:
            self.ended.set()  # stream deleted → the game is gone

    async def events_loop(self):
        """Events live on per-kind, per-player subjects (events.<kind>.<pid>)
        so per-subject retention can never trim one player's event with
        another's. Garbage is NOT an event — it arrives via the garbage
        register (garbage_loop below)."""
        try:
            sub = await self.a.js.subscribe(f"jetris.game.{self.id}.events.>",
                                            stream=f"JETRIS_GAME_{self.id}",
                                            ordered_consumer=True)
            async for msg in sub.messages:
                ev = json.loads(msg.data)
                kind, pid = ev.get("kind"), ev.get("player_id")
                if kind == "line_clear":
                    self.fold(ev)
                    self.check_line_goal(ev)
                elif kind == "game_over":
                    try:  # where the player's time played ends (the record's stats)
                        self.out_at[pid] = msg.metadata.timestamp
                    except Exception:
                        pass
                    self.fold(ev)  # its totals: the player's last points
                    self.eliminated.add(pid)
                    if pid != self.a.name:
                        self.results[pid] = ev
        except Exception:
            self.ended.set()

    def fold(self, ev):
        """Fold another player's cumulative totals (a line_clear's, or the
        ones a game_over carries) as deltas against the last seen from them:
        a line_clear that moves them is one lock for their tally, one that
        moves nothing a replay of one counted."""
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
            tally(self.stats.setdefault(pid, {}), Clear.of_event(ev), ev.get("t_spin", 0), self.guideline)

    def check_line_goal(self, ev):
        """On every line_clear consumed off the ordered stream (our own echo
        included), the same point in every engine: once the sender's board
        has cleared the meta's line_goal the game is decided — its player
        wins — and every player finishes it (guide §5)."""
        if self.line_goal <= 0 or self.goal_decided:
            return
        pid = ev.get("player_id")
        lines = self.lines if pid == self.a.name else self.totals.get(pid, (0, 0))[1]
        if lines < self.line_goal:
            return
        self.goal_decided, self.goal_won, self.goal_winner = True, pid == self.a.name, pid
        log(f"line goal reached by {pid}: {'we win' if self.goal_won else 'we lose'}")
        self.ended.set()

    async def garbage_loop(self):
        """Watch our garbage register — the cumulative rows OWED to this
        board, CAS-added by attackers — and apply the deficit. The register
        is a monotonic total, so a trimmed intermediate value or a missed
        message is subsumed by the next one."""
        try:
            sub = await self.a.js.subscribe(self.garbage_subject(),
                                            stream=f"JETRIS_GAME_{self.id}",
                                            ordered_consumer=True)
            async for msg in sub.messages:
                reg = json.loads(msg.data) if msg.data else {}
                self.garbage_owed = max(self.garbage_owed, reg.get("total", 0))
                self.garbage_by = reg.get("by", 0)
                if self.garbage_owed > self.txn_applied and not self.dead:
                    await self.apply_owed_garbage()
        except Exception:
            pass

    async def refresh_registers(self):
        """Reload both registers from the stream (after a lost gate race or a
        board resync)."""
        for subject, apply in ((self.txn_subject(), "txn"), (self.garbage_subject(), "owed")):
            try:
                raw = await self.a.js.get_last_msg(f"JETRIS_GAME_{self.id}", subject, direct=True)
                body = json.loads(raw.data) if raw.data else {}
                if apply == "txn":
                    self.txn_seq = raw.seq
                    self.txn_applied = body.get("applied", 0)
                else:
                    self.garbage_owed = max(self.garbage_owed, body.get("total", 0))
                    self.garbage_by = body.get("by", self.garbage_by)
            except Exception:
                if apply == "txn":
                    self.txn_seq, self.txn_applied = 0, 0

    # ---- our engine ------------------------------------------------------

    @property
    def height(self):
        return 24  # 4 headroom + 20 visible, the same board in every mode

    def gravity_now(self):
        """Seconds per row at our level: our OWN lines' in competitive."""
        return gravity_interval(level_of(self.lines))

    def active_cells(self):
        return piece_cells(*self.piece) if self.piece else []

    def active_cell_payload(self, pt, orient, row, col):
        return {"t": pt, "a": True, "r": orient, "ar": row, "ac": col}

    async def publish_piece_move(self, new):
        """CAS-batch the diff between the current active cells and `new`
        (type, orient, row, col). Optimistic (the default): the batch is sent
        and we move on — a loss surfaces later and settles the pipeline.
        Pessimistic (--publish pessimistic): block on the ack; a dropped
        write flashes and resyncs."""
        old = set(self.active_cells())
        cells = [((r, c), self.active_cell_payload(*new)) for r, c in piece_cells(*new)]
        cells += [((r, c), None) for r, c in old - set(piece_cells(*new))]
        if self.a.publish != "pessimistic":
            if not await self.a.publish_batch_pipelined(self, cells, sorted(old)):
                await self.settle()
                return False
            self.piece = list(new)  # the optimistic projection; acks reconcile
            return True
        try:
            await self.a.publish_batch(self, cells, cas=True)
        except CASFailure:
            await self.flash(old)
            await self.resync()
            return False
        self.piece = list(new)
        return True

    async def settle(self):
        """The barrier (guide §4.3): return once no batch is in flight and,
        if one was lost meanwhile, the board is repaired — so the caller's
        write (a spawn, a lock-in, a gated transform) is computed from
        converged state with exact expectations. True = a repair ran and the
        caller should re-plan."""
        async with self.pipe_cond:
            while self.inflight:
                await self.pipe_cond.wait()
            if not self.pipe_broken:
                return False
            self.pipe_broken = False
        await self.repair()
        return True

    async def settle_for_lock(self, pos):
        """settle() before an authoritative lock-in; True = re-plan instead
        of locking (a repair ran, or the piece is no longer where the lock
        decision left it)."""
        if await self.settle():
            return True
        return self.piece is None or tuple(self.piece) != tuple(pos)

    async def repair(self):
        """Recover from a lost pipelined batch (guide §4.3): refetch the
        committed board — adopting the stream's truth wholesale, our piece
        included — and vacate every STRAY cell the batches poisoned behind
        the loss left committed: cells carrying our active piece at an anchor
        the adopted piece no longer stands at."""
        for _ in range(3):
            snap = await self.resync()
            own = set(piece_cells(*self.piece)) if self.piece else set()
            strays = [(rc, None) for rc, cell in snap.items()
                      if cell.get("a") and rc not in own]
            if not strays:
                return
            try:
                await self.a.publish_batch(self, strays, cas=True)
                log(f"pipeline repaired: {len(strays)} stray cell(s) vacated")
                return
            except CASFailure:
                continue  # the board moved under the repair: refetch, retry
        log("repair: gave up after 3 attempts — the next resync converges")

    async def flash(self, cells):
        """Broadcast a CAS-failure flash so spectators see the dropped write
        (core NATS, never the stream — guide §4.3)."""
        payload = {"pi": self.idx, "tm": 0, "c": [[r, c] for r, c in cells]}
        await self.a.nc.publish(f"jetris.flash.{self.id}.{self.a.name}",
                                json.dumps(payload).encode())

    async def resync(self):
        """After a dropped CAS write, refetch our own board from the stream to
        recover the true cell contents and sequences. Returns the snapshot it
        adopted, {(r,c): cell-dict} (the repair scans it for strays)."""
        self.locked, self.seqs, self.piece = {}, {}, None
        snap = {}
        for r in range(self.height):
            for c in range(WIDTH):
                try:
                    raw = await self.a.js.get_last_msg(f"JETRIS_GAME_{self.id}",
                                                       self.cell_subject(r, c), direct=True)
                except Exception:
                    continue
                self.seqs[(r, c)] = raw.seq
                cell = json.loads(raw.data) if raw.data else {}
                snap[(r, c)] = cell
                if cell.get("a"):
                    self.piece = [cell.get("t", 0), cell.get("r", 0),
                                  cell.get("ar", 0), cell.get("ac", 0)]
                elif cell.get("o"):
                    self.locked[(r, c)] = cell
        return snap

    async def spawn(self):
        await self.settle()  # barrier: exact expectations, converged board
        if self.piece:
            # A live piece survived (adopted by a repair): resume it instead
            # of spawning over it — the caller re-plans from where it stands.
            if not self.next_gravity:
                self.next_gravity = time.monotonic() + self.gravity_now()
            return time.monotonic()
        pt = piece_at(self.meta["seed"], self.piece_idx, self.meta.get("bag", ""))
        row, col = 2, (WIDTH - 4) // 2
        cells = piece_cells(pt, 0, row, col)
        if not can_place(self.locked, self.height, cells):
            raise GameOver()  # spawn blocked by settled cells: top-out
        new = (pt, 0, row, col)
        payload = [((r, c), self.active_cell_payload(*new)) for r, c in cells]
        try:
            await self.a.publish_batch(self, payload, cas=True)
            self.piece = list(new)
        except CASFailure:
            await self.flash(cells)
            await self.resync()
        self.next_gravity = time.monotonic() + self.gravity_now()
        return time.monotonic()

    async def lock_piece(self, dest, fell=0):
        """Authoritative NoCAS: settle the piece at `dest`, then run line
        clears and the scoring, the piece-index bump, all per the guide.
        `fell` is how many rows the hard drop took it (two points a cell;
        nothing when gravity landed it)."""
        pt = self.piece[0]
        old = set(self.active_cells())
        dest_cells = piece_cells(pt, dest[1], dest[2], dest[3])
        cells = [((r, c), self.locked_payload(pt)) for r, c in dest_cells]
        cells += [((r, c), None) for r, c in old - set(dest_cells)]
        await self.a.publish_batch(self, cells, cas=False)
        for rc in dest_cells:
            self.locked[rc] = self.locked_payload(pt)
        self.piece = None

        done = completed_rows(self.locked, self.height)
        if not done or not await self.clear_rows(done, fell):
            await self.score_lock(0, fell, [])  # no line: the drop's points, and the combo ends
        self.piece_idx += 1
        await self.bump_meta_piece_idx()

    def locked_payload(self, pt):
        cell = {"o": True, "t": pt}
        if self.idx:
            cell["pi"] = self.idx
        return cell

    async def clear_rows(self, rows, fell):
        """Collapse completed rows as a GATED transform (guide §4.4): the txn
        register gates the batch, so a garbage application racing this clear
        can never be clobbered by a stale collapse — the loser recomputes from
        fresh state. Then score the clear, announce it, and CAS-add the attack
        to every surviving opponent's garbage register. False when nothing
        was cleared after all."""
        cleared, cleared_rows = 0, []
        for attempt in range(3):
            if attempt > 0:
                # Lost the gate (our own garbage application landed between
                # detection and publish): converge and re-detect.
                await self.refresh_registers()
                await self.resync()
                rows = completed_rows(self.locked, self.height)
                if not rows:
                    return False
            new = {}
            removed = set(rows)
            shift = 0
            for r in range(self.height - 1, -1, -1):
                if r in removed:
                    shift += 1
                    continue
                for c in range(WIDTH):
                    if (r, c) in self.locked:
                        new[(r + shift, c)] = self.locked[(r, c)]
            diff = []
            for r in range(self.height):
                for c in range(WIDTH):
                    if new.get((r, c)) != self.locked.get((r, c)):
                        diff.append(((r, c), new.get((r, c))))
            txn = {"applied": self.txn_applied, "op": "clear", "by": self.idx}
            try:
                await self.a.publish_gated_batch(self, txn, diff)
            except CASFailure:
                continue
            self.locked = new
            cleared, cleared_rows = len(rows), sorted(rows)
            break
        if not cleared:
            return False
        clear = await self.score_lock(cleared, fell, cleared_rows)
        rows = clear.attack_rows(self.guideline)
        if rows:
            await self.bump_victim_ledgers(rows)
        return True

    async def score_lock(self, lines, fell, cleared_rows):
        """Score the lock that just settled by the modern table (guide §4.6):
        the clear at the level BEFORE it (the run of consecutive clearing
        locks is the combo, a quad extends the Back-to-Back chain and a plain
        clear breaks it, an empty board after it is a perfect clear) plus the
        hard drop's two points a cell. A lock that clears nothing ends the
        combo and leaves the chain alone; in competitive only a clear is
        announced (a drop's points ride on the next event)."""
        level = level_of(self.lines)
        clear = Clear()
        if lines > 0:
            self.combo_run += 1
            clear = Clear(lines, combo=self.combo_run - 1, perfect=not self.locked)
            clear.back_to_back = self.b2b and clear.difficult()
            self.b2b = clear.difficult()
        else:
            self.combo_run = 0
        pts = clear.points(level) + 2 * max(fell, 0)
        self.score += pts
        self.lines += lines
        if lines > 0:
            tally(self.stats.setdefault(self.a.name, {}), clear, 0, self.guideline)
            log(f"cleared {lines} line(s): +{pts}, score {self.score}, level {level_of(self.lines)}")
            await self.publish_line_clear(clear, pts, cleared_rows)
        return clear

    async def publish_line_clear(self, clear, pts, cleared_rows):
        """Announce a clear with our CUMULATIVE totals (receivers fold
        deltas, so a trimmed intermediate event is subsumed), the cleared
        rows' pre-collapse indices and the clear's names."""
        ev = {"kind": "line_clear", "player_id": self.a.name, "player_idx": self.idx,
              "lines_cleared": clear.lines, "cleared_rows": cleared_rows, "score": pts,
              "team": 0, "total_score": self.score, "total_lines": self.lines,
              # our pieces so far, the locking one included
              "piece_count": self.piece_idx + 1}
        if clear.back_to_back:
            ev["back_to_back"] = True
        if clear.combo > 0:
            ev["combo"] = clear.combo
        if clear.perfect:
            ev["perfect"] = True
        try:
            await self.a.js.publish(f"jetris.game.{self.id}.events.line_clear.{self.a.name}",
                                    json.dumps(ev).encode())
        except Exception as e:
            log(f"line_clear: {e}")

    async def bump_victim_ledgers(self, lines):
        """The attack: CAS-add `lines` to every surviving opponent's garbage
        register. The register is a cumulative total, so simultaneous
        attackers' adds serialize on the per-subject expectation and converge
        to the exact sum — an attack can never be lost."""
        for p in self.roster:
            pid = p["player_id"]
            if pid == self.a.name or pid in self.eliminated:
                continue
            subject = self.garbage_subject(pid)
            for _ in range(20):
                total, seq = 0, 0
                try:
                    raw = await self.a.js.get_last_msg(f"JETRIS_GAME_{self.id}",
                                                       subject, direct=True)
                    body = json.loads(raw.data) if raw.data else {}
                    total, seq = body.get("total", 0), raw.seq
                except Exception:
                    pass  # never written: expect 0
                payload = json.dumps({"total": total + lines, "by": self.idx}).encode()
                try:
                    resp = await self.a.nc.request(subject, payload, timeout=5,
                                                   headers={H_EXPECT_LAST: str(seq)})
                    body = json.loads(resp.data) if resp.data else {}
                    if not body.get("error"):
                        break
                    if body["error"].get("err_code") not in CAS_ERR_CODES:
                        log(f"ledger bump {pid}: {body['error']}")
                        break
                    # Lost the add race to another attacker: refresh, re-add.
                except Exception as exc:
                    log(f"ledger bump {pid}: {exc}")
                    break

    async def bump_meta_piece_idx(self):
        """Best-effort: mirror our piece cursor into the meta (informational)."""
        try:
            meta, seq = await self.a.fetch_meta(self.id)
            meta["piece_idx"] = self.piece_idx
            await self.a.js.publish(f"jetris.game.{self.id}.meta",
                                    json.dumps(meta).encode(),
                                    headers={H_EXPECT_LAST: str(seq)})
        except Exception:
            pass  # racing writers are fine; this field is advisory

    async def apply_owed_garbage(self):
        """Apply the outstanding deficit (owed − applied) as ONE gated cascade
        transform: shift the stack up, fill the bottom with adversarial rows
        (punched with the game's garbage_holes — the same columns on every row
        of the raise), keep the falling piece at its position unless the
        risen stack overlaps it — then lift it the MINIMUM amount that clears
        the conflict, and top out if it's pushed off the board. Locked cells
        shoved past row 0 mean the whole board is full: also a top-out. The
        txn register (message 1 of the batch, per-subject CAS) makes the
        application exactly-once across duplicate signals and replays."""
        async with self.lock:
            await self.settle()  # barrier: the gated batch needs exact expectations
            for attempt in range(3):
                n = self.garbage_owed - self.txn_applied
                if n <= 0 or self.dead:
                    return
                causer_idx = self.garbage_by
                garbage = {"o": True, "t": 1, "g": True}
                if causer_idx:
                    garbage["pi"] = causer_idx
                # The game's garbage_holes (meta; absent = 0 = solid rows):
                # empty cells in every raised row — one random column set for
                # the whole raise, or one per row when random_garbage_holes is
                # set — always leaving adversarial cells in the row.
                meta = self.meta or {}
                hole_count = min(max(int(meta.get("garbage_holes", 0)), 0), 4, WIDTH - 1)
                per_row = bool(meta.get("random_garbage_holes"))
                holes = set(random.sample(range(WIDTH), hole_count))
                board_full = any(r < n for r, _c in self.locked)
                new = {}
                for (r, c), cell in self.locked.items():
                    if r - n >= 0:
                        new[(r - n, c)] = cell
                for i, r in enumerate(range(self.height - n, self.height)):
                    if per_row and i > 0:
                        holes = set(random.sample(range(WIDTH), hole_count))
                    for c in range(WIDTH):
                        if c not in holes:
                            new[(r, c)] = garbage
                old_wire = {rc: self.locked.get(rc) for rc in set(self.locked) | set(new)}
                new_piece, squeezed = self.piece, False
                if self.piece:
                    squeezed = True
                    k = 0
                    while True:
                        cand = [self.piece[0], self.piece[1], self.piece[2] - k, self.piece[3]]
                        cand_cells = piece_cells(*cand)
                        if min(r for r, _c in cand_cells) < 0:
                            break  # off the top: squeezed out
                        if can_place(new, self.height, cand_cells):
                            new_piece, squeezed = cand, False
                            break
                        k += 1
                diff = [(rc, cell) for rc, cell in
                        ((rc, new.get(rc)) for rc in old_wire) if cell != old_wire[rc]]
                if self.piece:
                    old_active = set(self.active_cells())
                    if squeezed:
                        diff += [((r, c), None) for r, c in old_active if (r, c) not in new]
                    elif new_piece != self.piece:
                        new_cells = set(piece_cells(*new_piece))
                        diff += [((r, c), self.active_cell_payload(*new_piece)) for r, c in new_cells]
                        diff += [((r, c), None) for r, c in old_active - new_cells
                                 if (r, c) not in new]
                txn = {"applied": self.garbage_owed, "op": "shrink", "by": self.idx}
                if squeezed:
                    txn["topped"] = [self.idx]
                if board_full:
                    txn["full"] = True
                try:
                    await self.a.publish_gated_batch(self, txn, diff)
                except CASFailure:
                    # A replayed signal lost the gate: converge and re-check.
                    await self.refresh_registers()
                    await self.resync()
                    continue
                self.locked = new
                if squeezed:
                    self.piece = None
                elif self.piece:
                    self.piece = new_piece
                log(f"garbage: +{n} row(s) from player {causer_idx}")
                if squeezed or board_full:
                    self.dead = True  # the play loop raises GameOver on its next step
                return

    # ---- outcome ---------------------------------------------------------

    async def publish_game_over(self):
        """Per-player subject: our one game_over can never be trimmed by
        another player's events. It carries our cumulative totals (the points
        of our last locks may never have been announced) and the level our
        lines reached. Nothing can stand in for it: retried past a blip."""
        ev = {"kind": "game_over", "player_id": self.a.name, "player_idx": self.idx,
              "score": self.score, "level": level_of(self.lines), "piece_count": self.piece_idx,
              "team": 0, "total_score": self.score, "total_lines": self.lines}
        for attempt in range(5):
            try:
                await self.a.js.publish(
                    f"jetris.game.{self.id}.events.game_over.{self.a.name}",
                    json.dumps(ev).encode())
                return
            except Exception as e:
                log(f"game_over: attempt {attempt + 1} failed: {e}")
                await asyncio.sleep((attempt + 1) * 0.25)

    async def archive(self):
        """We finished the game: transition finished→archived (CAS elects
        one archiver), publish the ArchiveRecord at once, archive the replay,
        then — 5 s after the finish, so every peer has seen the final events
        — delete the game's resources. Guide §5.5: don't disconnect until
        this is done."""
        finished = time.monotonic()
        try:
            meta, seq = await self.a.fetch_meta(self.id)
        except Exception:
            return
        if meta["status"] != "finished":
            return
        meta["status"] = "archived"
        try:
            await self.a.js.publish(f"jetris.game.{self.id}.meta",
                                    json.dumps(meta).encode(),
                                    headers={H_EXPECT_LAST: str(seq)})
        except Exception:
            return  # someone else won the archive CAS
        started_at = meta.get("started_at") or meta["created_at"]
        finished_at = meta.get("finished_at") or now_rfc3339()
        record = {
            # version 4: levels as the game shows them (1 at the start),
            # every player's score their own locks' total, a stats tally each
            "version": 4,
            "game_id": self.id, "mode": MODE_COMPETITIVE,
            "player_count": meta["player_count"],
            "players": self.player_results(meta.get("started_at"), finished_at),
            "started_at": started_at,
            "finished_at": finished_at,
            "winning_team": -1,
            "boards": await self.board_pictures(),
        }
        if self.line_goal > 0:
            record["line_goal"] = self.line_goal
        try:
            await self.a.js.publish(ARCHIVE_SUBJECT, json.dumps(record).encode())
        except Exception as e:
            log(f"archive publish: {e}")
            return  # an unlisted game is never ranked: no replay, stream left for cleanup
        await self.a.archive_replay(record)
        wait = ARCHIVE_GRACE - (time.monotonic() - finished)
        if wait > 0:
            await asyncio.sleep(wait)
        try:
            await self.a.js.delete_stream(f"JETRIS_GAME_{self.id}")
        except Exception:
            pass
        try:
            await self.a.kv.delete(f"games.{self.id}")
        except Exception:
            pass
        try:
            await self.a.js.purge_stream(CHAT_STREAM,
                                         subject=f"jetris.chat.{self.id}")
        except Exception:
            pass
        log(f"archived game {self.id}")

    def player_results(self, started_at, finished_at):
        """The record's `players`: each one's own totals (ours as we scored
        them, a topped-out player's from their game_over, a survivor's from
        their last line_clear), verdict and stats tally — played_ms from the
        start to the stream's stamp on their game_over, or to the finish."""
        try:
            started = parse_rfc3339(started_at) if started_at else None
            finished = parse_rfc3339(finished_at)
        except Exception:
            started = finished = None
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
            r = {"player_id": pid, "score": score, "piece_count": pieces,
                 "level": level_of(lines)}
            if lines:
                r["lines"] = lines
            stats = {k: v for k, v in self.stats.get(pid, {}).items() if v}
            if started and finished:
                played = int(max(((self.out_at.get(pid) or finished) - started).total_seconds(), 0) * 1000)
                if played:
                    stats["played_ms"] = played
            r["stats"] = stats
            if self.goal_decided:
                if pid == self.goal_winner:
                    r["winner"] = True
            elif pid not in self.eliminated:
                r["winner"] = True
            if p.get("agent"):
                r["agent"] = True
            out.append(r)
        return out

    async def board_pictures(self):
        """Sparse per-player snapshots of the visible region (rows 4..end),
        fetched from the stream BEFORE it is deleted; row 0 = first visible."""
        pics = []
        ids = sorted(p["player_id"] for p in self.roster)
        for i, pid in enumerate(ids):
            cells = []
            fetches = [(r, c, self.a.js.get_last_msg(
                f"JETRIS_GAME_{self.id}",
                f"jetris.game.{self.id}.player.{pid}.playfield.cell.{r}.{c}",
                direct=True))
                for r in range(HEADROOM, self.height) for c in range(WIDTH)]
            for r, c, fut in fetches:
                try:
                    raw = await fut
                except Exception:
                    continue
                if raw.data and raw.data != b"{}":
                    cells.append({"r": r - HEADROOM, "c": c,
                                  "d": json.loads(raw.data)})
            pics.append({"label": pid, "idx": i, "w": WIDTH,
                         "h": self.height - HEADROOM, "cells": cells})
        return pics

    # ---- the play loop ---------------------------------------------------

    def refresh_roster(self):
        """The roster is who the listing seats now: an open game's seats may
        come and go, and a board nobody holds any more is out. The listing's
        last roster is kept once the archiver deletes it."""
        players = (self.a.listings.get(self.id) or {}).get("players")
        if players:
            self.roster = [dict(p) for p in players]
            if any(p["player_id"] != self.a.name for p in self.roster):
                self.had_rivals = True

    async def run(self):
        meta, _ = await self.a.fetch_meta(self.id)
        self.meta = meta
        self.piece_idx = meta.get("piece_idx", 0)
        self.guideline = bool(meta.get("guideline_garbage"))
        self.line_goal = max(int(meta.get("line_goal", 0) or 0), 0)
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
            # A game that never fills or readies must not wedge the agent:
            # past START_WAIT, or when we are stopped, walk away cleanly.
            deadline = time.monotonic() + START_WAIT
            while not self.started.is_set():
                if self.ended.is_set():
                    return None  # cancelled before it started
                if self.a.stopping or time.monotonic() > deadline:
                    log(f"game {self.id} never started: un-joining")
                    await self.a.unjoin_game(self.id)
                    return None
                try:
                    await asyncio.wait_for(self.started.wait(), timeout=0.5)
                except asyncio.TimeoutError:
                    pass
            self.refresh_roster()  # the roster may have filled after our snapshot
            log("game started")
            won = await self.play_pieces()
            if self.a.stopping and not self.ended.is_set() and not self.dead:
                await self.leave_running()
                return False
            if won or self.goal_decided:
                # A winner finishes the game; a goal-ended one is finished by
                # every player alike (the CAS makes it idempotent).
                await self.transition_finished_and_archive()
            else:
                await self.wait_for_end()
            return won
        finally:
            for t in tasks:
                t.cancel()

    async def leave_running(self):
        """Stopped mid-game (guide §5.7): FIRST vacate our own falling piece
        (gated, like every transform of our board), THEN free the seat — in
        an open game; an invite game's seat is kept for us to rejoin."""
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
                # The think pause, never longer than PAUSE_ROWS rows of
                # gravity: the clock runs through it.
                await asyncio.sleep(min(THINK_PAUSE, PAUSE_ROWS * self.gravity_now()))
                replans = 0
                while self.piece is not None and not self.ended.is_set() and not self.a.stopping:
                    if self.dead:
                        raise GameOver()
                    # Planned from where gravity has the piece by now: the
                    # walk starts there, and what the stack walls off from
                    # there is out of reach.
                    pt, o, row, col = self.fallen_at(time.monotonic())
                    plan = plan_placement(self.locked, self.height, pt, o, row, col)
                    if plan is None:
                        raise GameOver()
                    if await self.execute(plan, final=replans >= MAX_REPLANS):
                        break  # locked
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
                await self.transition_finished_and_archive()  # simultaneous draw
            return False

    def win_check(self):
        """Every other board out — topped out or, in an open game, its seat
        gone — and ours standing; or the line goal decided in our favour."""
        if self.goal_decided:
            return self.goal_won
        others = {p["player_id"] for p in self.roster} - {self.a.name}
        return (others <= self.eliminated if others else self.had_rivals) and not self.dead

    def fallen_at(self, at):
        """The piece as gravity will have it at the instant `at`: down the
        rows the clock owes by then, as far as the stack lets it."""
        pt, o, row, col = self.piece
        if at >= self.next_gravity:
            owed = 1 + int((at - self.next_gravity) / self.gravity_now())
            while owed > 0 and can_place(self.locked, self.height, piece_cells(pt, o, row + 1, col)):
                row, owed = row + 1, owed - 1
        return pt, o, row, col

    async def execute(self, plan, final=False):
        """Drive the piece to (orient, col), then hard-drop and lock it. Each
        turn first pays the rows gravity owes — several at once when the
        level is faster than the turns — as ONE batch, and the walk goes on
        from where the piece fell to in the SAME turn, so a fast level never
        keeps it from walking. True once the piece has locked (or is gone);
        False to plan again from where it stands: the stack or a garbage
        raise stopped it short of the plan (with `final`, it drops where it
        stands instead)."""
        target_o, target_c = plan
        while True:
            if self.dead:
                raise GameOver()
            if self.ended.is_set() or self.a.stopping:
                return True
            async with self.lock:
                if self.pipe_broken:
                    # A pipelined batch was lost: drain, repair, re-plan.
                    await self.settle()
                    return False
                if self.piece is None:
                    return True  # a shrink squeezed the piece away
                pt, o, row, col = self.piece
                now = time.monotonic()
                if now >= self.next_gravity:
                    step = self.gravity_now()
                    owed = min(1 + int((now - self.next_gravity) / step), self.height)
                    self.next_gravity += owed * step
                    r = row
                    while owed > 0 and can_place(self.locked, self.height, piece_cells(pt, o, r + 1, col)):
                        r, owed = r + 1, owed - 1
                    if r > row:
                        if not await self.publish_piece_move((pt, o, r, col)):
                            return False  # lost on the wire: the board is re-adopted, re-plan
                        row = r
                    elif (o, col) == (target_o, target_c) or final:
                        # Resting on the stack: lock where it stands.
                        if await self.settle_for_lock((pt, o, row, col)):
                            return False
                        await self.lock_piece((pt, o, row, col))
                        return True
                    else:
                        return False  # resting short of its plan: plan again from here
                if o != target_o:
                    nxt = (pt, (o + 1) % 4, row, col)
                elif col != target_c:
                    nxt = (pt, o, row, col + (1 if target_c > col else -1))
                else:
                    if await self.settle_for_lock((pt, o, row, col)):
                        return False
                    dest_r = drop_row(self.locked, self.height, pt, o, row, col)
                    await self.lock_piece((pt, o, dest_r, col), fell=dest_r - row)
                    return True
                if not can_place(self.locked, self.height, piece_cells(*nxt)):
                    if not final:
                        return False  # blocked (the board changed under us): plan again
                    if await self.settle_for_lock((pt, o, row, col)):
                        return False
                    dest_r = drop_row(self.locked, self.height, pt, o, row, col)
                    await self.lock_piece((pt, o, dest_r, col), fell=dest_r - row)
                    return True
                if not await self.publish_piece_move(nxt):
                    return False
            # The move step: never longer than a row of the level takes.
            await asyncio.sleep(max(min(MOVE_STEP, self.gravity_now()), MIN_STEP))

    async def transition_finished_and_archive(self):
        if await self.a.transition_meta(self.id, "finished"):
            await self.archive()
        self.ended.set()

    async def wait_for_end(self):
        """We lost: linger until the winner archives (meta terminal or the
        stream disappears), so our seat and consumers wind down cleanly."""
        try:
            await asyncio.wait_for(self.ended.wait(), timeout=120)
        except asyncio.TimeoutError:
            pass


# --------------------------------------------------------------------------

def selftest():
    """Offline conformance checks: RNG parity with the Go implementation and
    basic geometry sanity. The expected sequences below were generated by the
    repo's Go rng package (internal/rng) for the given seeds."""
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
    # The bag rule (meta ``bag``, guide §1.3): the double bag and no bag, the
    # same fixtures internal/rng's TestBagFixtures pins.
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
    # Level and gravity (gameplays §7): 1-based, 15 at most, 1 s down to 7 ms.
    assert [level_of(n) for n in (0, 9, 10, 139, 140, 1000)] == [1, 1, 2, 14, 15, 15]
    assert abs(gravity_interval(1) - 1.0) < 1e-9 and 0.006 < gravity_interval(15) < 0.008
    # The modern scoring and attack tables (guide §4.6, §4.4).
    assert Clear(1).points(1) == 100 and Clear(4).points(3) == 2400
    assert Clear(4, back_to_back=True).points(1) == 1200
    assert Clear(2, combo=2).points(2) == 2 * (300 + 100)
    assert Clear(4, back_to_back=True, perfect=True).points(1) == 1200 + 3200
    assert [Clear(n).attack_rows(True) for n in range(5)] == [0, 0, 1, 2, 4]
    assert Clear(4, back_to_back=True).attack_rows(True) == 6
    assert Clear(1, perfect=True).attack_rows(True) == 10 and Clear(3).attack_rows(False) == 3
    # One write a cell: a cell written beats a cell vacated.
    assert one_write_a_cell([((5, 5), None), ((5, 5), {"a": True}), ((5, 5), None)]) == [((5, 5), {"a": True})]
    # A piece wedged in a turned orientation still has its placements: an I
    # standing in a one-wide shaft, where orientation 0 cannot be.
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
