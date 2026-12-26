"""One connected peer: the lobby's plumbing (presence, the listings, invitations,
joining and hosting games), and the game it plays when it joins one."""

import asyncio
import random
import re
import secrets
import time
import uuid
from contextlib import suppress
from dataclasses import dataclass
from datetime import datetime, timezone

import nats
import nats.errors
from nats.js import api

from . import aio, jsx, natsctx, replay, serverlog
from .blackboard import ensure_blackboard
from .consts import (ARCHIVE_STREAM, ARCHIVE_SUBJECT, BLACKBOARD_BUCKET, INVITE_TTL, LOBBY_BUCKET,
                     MODE_COMPETITIVE, MODE_COOPERATIVE, MODE_TEAMS, PRESENCE_EVERY, PRESENCE_TTL,
                     game_stream_name, meta_subject)
from .difficulty import MAX_NEXT_COUNT, difficulty_tuning
from .game import Game
from .rng import bag_label, normalize_bag
from .rules import (MAX_GARBAGE_HOLES, MIN_SURVIVAL_HOLES, extra_columns, extra_rows,
                    normalize_survival, normalize_team_count, team_names)
from .wire import dumps, log, now_rfc, o_bool, o_int, o_str, parse_rfc, player_summary, players_of, to_obj
from .workers import PlanPool

MAX_GAME_NAME_LEN = 24  # characters

_ERR_STREAM_NAME_IN_USE = 10058


@dataclass
class ConnChoice:
    """How to reach the server: its URL, or else a NATS context."""

    server: str = ""
    context: str = ""   # "" = the selected one
    user: str = ""      # with server
    password: str = ""  # with server


@dataclass
class Hosting:
    """What kind of game --create hosts. The counts are clamped by create_game."""

    game_name: str = ""        # the game's ID too; "" = a UUID. Made by game_name()
    mode: int = MODE_COMPETITIVE
    players: int = 2           # seats, per TEAM in teams mode
    teams: int = 2
    extra_cols: int = 4        # shared boards: columns per seat beyond the first
    max_agents: int = 0        # agent seats, per team in teams mode (<=0 = all)
    next: int = MAX_NEXT_COUNT
    holes: int = 0             # per garbage row (0 = solid, permanent rows)
    random: bool = False       # every garbage row draws its own hole columns, not every raise
    guideline: bool = False    # attacks of 0/1/2/4 rows for 1/2/3/4 lines
    hold: bool = False         # for the humans: this agent never holds
    split: bool = False        # shared boards: deal the piece types out between the seats
    bag: str = ""              # a rng.BAG_* kind
    extra_rows: int = 0        # shared boards: rows per seat beyond the first
    line_goal: int = 0         # 0 = until top out
    single: bool = False       # cooperative: score every seat on its own
    survival: str = ""         # cooperative: the rising floor's tier, "" = none
    pause_alone: bool = False  # agents left without company wait for some
    seed: int = 0              # the piece seed if seed_set, else the clock's
    seed_set: bool = False
    host_only: bool = False    # create the game and wait it out without a seat


def game_name(s):
    """Cut what the user typed to what a stream name, a subject token and a KV key all
    take, a game's name being its ID. "" with nothing usable in it."""
    return re.sub(r"[^A-Za-z0-9_]+", "-", s).strip("-")[:MAX_GAME_NAME_LEN].rstrip("-")


# ---- the lobby's rules (pure) ---------------------------------------------


def agents_among(players):
    return sum(1 for p in players if p["agent"])


def team_shape(g):
    """A listing's (team count, team size)."""
    count = normalize_team_count(o_int(g, "team_count"))
    size = o_int(g, "team_size")
    return count, size if size > 0 else o_int(g, "player_count") // count


def pick_team(g, want, policy):
    """The team to join: the one the invitation names (want >= 0), else the least
    populated with room. With policy set the team also needs a free AGENT seat
    (max_agents caps each team's agents, guide §2): an invitation is the permission.
    -1 when no team has a seat for us."""
    count, size = team_shape(g)
    teams = [[p for p in players_of(g) if p["team"] == t] for t in range(count)]
    open_teams = [t for t, members in enumerate(teams) if len(members) < size
                  and (not policy or agents_among(members) < o_int(g, "max_agents"))]
    if 0 <= want < count:
        return want if want in open_teams else -1
    return min(open_teams, key=lambda t: len(teams[t]), default=-1)


def joinable(g):
    """Whether an uninvited agent may take a seat (guide §2): an open game takes
    joiners before it starts and while it runs, but not during the countdown."""
    players = players_of(g)
    if (o_str(g, "status") not in ("created", "in_progress") or o_bool(g, "invite_only")
            or len(players) >= o_int(g, "player_count")):
        return False
    if o_int(g, "mode") == MODE_TEAMS:
        return pick_team(g, -1, True) >= 0
    return o_int(g, "max_agents") > agents_among(players)


def free_seat(g, team):
    """The lowest free seat of a listing and its slot, in teams mode of the given
    team, as every lobby assigns them (guide §5.2). None when full."""
    taken = {p["seat"] for p in players_of(g)}
    if o_int(g, "mode") == MODE_TEAMS:
        _, size = team_shape(g)
        return next(((team * size + slot, slot) for slot in range(size) if team * size + slot not in taken), None)
    return next(((seat, 0) for seat in range(o_int(g, "player_count")) if seat not in taken), None)


def ready_to_start(g):
    """The start rule (guide §5.3): an invite game's table must be full and ready; an
    open game needs a ready player on every playfield, whoever else is not ready."""
    players = players_of(g)
    ready = [p for p in players if p["ready"]]
    if o_bool(g, "invite_only"):
        return len(ready) == len(players) >= max(o_int(g, "player_count"), 1)
    mode = o_int(g, "mode")
    if mode == MODE_TEAMS:
        return {p["team"] for p in ready}.issuperset(range(team_shape(g)[0]))
    if mode == MODE_COMPETITIVE:
        return {p["seat"] for p in ready}.issuperset(range(o_int(g, "player_count")))
    return bool(ready)


def _bool(v):
    return "true" if v else "false"


def _url_str(url):
    """A server's URL without its credentials."""
    return f"{url.scheme}://{url.netloc.rpartition('@')[2]}" if url else "?"


def _event(kind, game_id, player_id):
    return dumps({"kind": kind, "game_id": game_id, "player_id": player_id, "time": now_rfc()})


# ---- the agent ----------------------------------------------------------------


class Agent:
    """One connected peer: lobby plumbing plus the game loop it runs when it
    joins."""

    def __init__(self, conn, stem, difficulty, join_id="", once=False, auto_join=False, host=None,
                 wait=600.0, pub=0):
        """Raises ValueError for a name the protocol does not take."""
        name = f"{stem}-{secrets.token_hex(2)}-{difficulty}"
        if len(name) > 32:
            raise ValueError(f'agent name "{name}" exceeds 32 characters')
        self.conn = conn
        self.name = name
        self.difficulty = difficulty
        self.tn = difficulty_tuning(difficulty)
        self.pub = pub             # how moves are published: consts.PUB_*
        self.join_id = join_id
        self.invite_team = -1      # the team the current invitation names (-1 = none)
        self.host = host           # create this game first, then play it
        self.wait = wait           # seconds for a joined game to start before un-joining
        self.once = once
        self.auto_join = auto_join
        self.coordinate = True     # with teammate agents, through the blackboard
        self.trace = False
        self.soft_drop = False     # never hard-drop
        self.well = "auto"         # keep a column open for four-row clears: "auto" (not in survival games), "on", "off"

        self.nc = None
        self.js = None
        self.bucket = LOBBY_BUCKET  # tests use private buckets
        self.kv = None
        self.bb_bucket = BLACKBOARD_BUCKET
        self.bb = None              # the blackboard, None while there is none

        self.listings = {}  # gameID -> listing
        self.invites = {}   # gameID -> our invitation

        self.presence_status = 0
        self.current_game = ""
        self.game = None    # the game being played, which follows its listing's roster

        self.rng = random.Random()
        self.stop_ev = asyncio.Event()
        self.conn_err = None  # why the connection closed for good
        self._tasks = set()
        self.plan_pool = PlanPool()

    def stop(self):
        self.stop_ev.set()

    def stopping(self):
        return self.stop_ev.is_set()

    async def sleep(self, seconds):
        """Sleep, unless the agent stops first: False then."""
        return await aio.wait_any([self.stop_ev], seconds) < 0

    # ---- connection & lobby ------------------------------------------------

    async def connect(self):
        async def on_disconnected():
            if not self.stopping():
                log.info("nats: disconnected; reconnecting in the background")

        async def on_reconnected():
            log.info("nats: reconnected to %s", _url_str(self.nc.connected_url))

        async def on_error(err):
            # Errors are noise while reconnecting: every attempt and consumer raises one.
            if not self.stopping() and self.nc is not None and self.nc.is_connected:
                log.info("nats: %s", err)

        async def on_closed():
            # With unlimited reconnects only a fatal error closes the client: stop, and
            # let run report it.
            if not self.stopping():
                self.conn_err = (self.nc.last_error if self.nc else None) or nats.errors.ConnectionClosedError()
                self.stop()

        async def dial(**kwargs):
            # The first connection fails fast; once made, it is kept for good.
            nc = await nats.connect(name=self.name, error_cb=on_error, disconnected_cb=on_disconnected,
                                    reconnected_cb=on_reconnected, closed_cb=on_closed,
                                    max_reconnect_attempts=1, reconnect_time_wait=0, **kwargs)
            nc.options["max_reconnect_attempts"] = -1
            nc.options["reconnect_time_wait"] = 2
            return nc

        if self.conn.server:
            auth = {"user": self.conn.user, "password": self.conn.password} if self.conn.user else {}
            self.nc = await dial(servers=[u.strip() for u in self.conn.server.split(",") if u.strip()], **auth)
            self.js = self.nc.jetstream()
        else:
            try:
                settings = natsctx.resolve(self.conn.context)
                self.nc = await dial(**settings.connect_kwargs)
            except Exception as e:
                raise ConnectionError(f'connect via NATS context "{self.conn.context}": '
                                      f"{e} (pass --server or --context)") from e
            self.js = self.nc.jetstream(domain=settings.js_domain or None)
        self.kv = await self.ensure_lobby_bucket()
        try:
            await self.js.stream_info(ARCHIVE_STREAM)
        except jsx.NotFoundError:
            await self.js.add_stream(api.StreamConfig(
                name=ARCHIVE_STREAM, subjects=[ARCHIVE_SUBJECT], storage=api.StorageType.FILE))
        await serverlog.ensure_log_stream(self)
        await replay.ensure_replay_stream(self)
        if self.coordinate:
            try:
                self.bb = await ensure_blackboard(self.js, self.bb_bucket)
            except Exception as e:  # a server too old for per-key TTLs
                log.info("blackboard %s: %s: playing uncoordinated", self.bb_bucket, e)
                self.coordinate = False

    async def ensure_lobby_bucket(self):
        return await jsx.ensure_kv(self.js, self.bucket, api.StorageType.FILE, PRESENCE_TTL)

    async def publish_presence(self):
        """Write our presence with its TTL: an agent that dies leaves none behind."""
        p = {"player_id": self.name, "name": self.name, "status": self.presence_status,
             "agent": True, "last_seen": now_rfc()}
        if self.current_game:
            p["game_id"] = self.current_game
        await jsx.kv_put_ttl(self.nc, self.bucket, "players." + self.name, dumps(p), PRESENCE_TTL)

    async def set_presence(self, status, game):
        self.presence_status, self.current_game = status, game
        with suppress(Exception):  # the next tick retries
            await self.publish_presence()

    async def presence_loop(self):
        while True:
            # While reconnecting a publish could only sit out its ack timeout.
            if self.nc.is_connected:
                try:
                    await self.publish_presence()
                except Exception as e:
                    log.info("presence: %s", e)
            if not await self.sleep(PRESENCE_EVERY):
                return

    async def lobby_watch(self, w):
        """Mirror the lobby KV's listings and our invitations into memory, for the life
        of the agent: the watcher survives a reconnect."""

        async def stop_with_agent():
            await self.stop_ev.wait()
            await w.stop()

        stopper = asyncio.create_task(stop_with_agent())
        mirrors = {"games.": self.listings, f"invites.{self.name}.": self.invites}
        try:
            async for e in w.updates():
                if e is None:  # the initial values are in
                    continue
                key, value, _rev, op = e
                o = None if op in (jsx.KV_DEL, jsx.KV_PURGE) else to_obj(value)
                for prefix, mirror in mirrors.items():
                    if not key.startswith(prefix):
                        continue
                    if o is None:
                        mirror.pop(key.removeprefix(prefix), None)
                    else:
                        mirror[key.removeprefix(prefix)] = o
                if o is not None and self.game is not None and key == "games." + self.game.id:
                    self.game.on_roster(players_of(o))
        finally:
            stopper.cancel()
            await w.stop()

    def fresh_invites(self):
        """The invitations neither declined nor stale, as (gameID, invitation), oldest
        first."""
        now = datetime.now(timezone.utc)
        fresh = []
        for gid, o in self.invites.items():
            created = parse_rfc(o_str(o, "created_at"))
            if not o_bool(o, "declined") and created and (now - created).total_seconds() <= INVITE_TTL:
                fresh.append((gid, o))
        return sorted(fresh, key=lambda v: o_str(v[1], "created_at"))

    async def consume_invite(self, game_id):
        """Delete an invitation, which tells the inviter it was handled."""
        self.invites.pop(game_id, None)
        with suppress(Exception):
            await self.kv.delete(f"invites.{self.name}.{game_id}")

    async def decline_invite(self, game_id):
        """Mark an invitation declined, for the inviter to see and dismiss."""
        o = self.invites.pop(game_id, None)
        if o is not None:
            with suppress(Exception):
                await self.kv.put(f"invites.{self.name}.{game_id}", dumps({**o, "declined": True}))

    async def select_game(self):
        """The next game to join: --join's, --create's, a fresh invitation's, or with
        --auto-join the first joinable open one. Returns (gameID, invited), or
        ("", False) when stopping."""
        if self.join_id:
            gid, self.join_id = self.join_id, ""
            return gid, False
        if self.host is not None:
            host, self.host = self.host, None  # once
            try:
                gid = await self.create_game(host)
            except Exception as e:
                log.info("create game: %s", e)
                return "", False
            if not host.host_only:
                return gid, False
            await self.host_only_wait(gid)
            if self.once:
                return "", False
        while not self.stopping():
            invites = self.fresh_invites()
            for gid, o in invites:
                if gid in self.listings:
                    self.invite_team = o_int(o, "team") if "team" in o else -1
                    return gid, True
                await self.consume_invite(gid)  # the game is gone
            if invites:
                continue  # one may have come meanwhile
            if self.auto_join:
                # Oldest first, so that every scanning agent converges on the same game.
                for gid in sorted(self.listings, key=lambda i: (o_str(self.listings[i], "created_at"), i)):
                    if joinable(self.listings[gid]):
                        return gid, False
            await self.sleep(1.0)
        return "", False

    async def _listing(self, game_id):
        """A game's listing and its revision. Raises when there is none."""
        entry = await self.kv.get("games." + game_id)
        return to_obj(entry.value), entry.revision

    async def _update_listing(self, game_id, g, revision):
        """CAS the listing. False when it has moved, after a pause: read it again."""
        try:
            await self.kv.update("games." + game_id, dumps(g), last=revision)
            return True
        except Exception:
            await asyncio.sleep(0.05)
            return False

    async def join_game(self, game_id, invited):
        """Take a seat in the listing (CAS, guide §5.2) and announce it on the roster.
        Returns the seat, -1 if there is none for us."""
        while not self.stopping():
            try:
                g, revision = await self._listing(game_id)
            except Exception:
                return -1
            players = players_of(g)
            for p in players:
                if p["player_id"] == self.name:
                    return p["seat"]
            status, invite_only = o_str(g, "status"), o_bool(g, "invite_only")
            if invite_only and not invited and o_str(g, "creator_id") != self.name:
                return -1
            # An invite game's roster is frozen once it starts.
            if status not in ("created", "starting") and (invite_only or status != "in_progress"):
                return -1
            if status == "in_progress":
                # The listing says so until the archiver deletes it: the meta tells whether
                # the game is over.
                with suppress(Exception):
                    meta, _ = await self.fetch_meta(game_id)
                    if o_str(meta, "status") in ("finished", "archived", "cancelled"):
                        return -1
            # The agent policy (guide §2), checked inside the CAS loop so that racing agents
            # never over-fill it. An invitation is the permission.
            max_agents, seats = o_int(g, "max_agents"), o_int(g, "player_count")
            if len(players) >= seats or (not invited and max_agents <= 0):
                return -1
            team = 0
            if o_int(g, "mode") == MODE_TEAMS:
                team = pick_team(g, self.invite_team if invited else -1, not invited)
                if team < 0:
                    return -1
            elif not invited and agents_among(players) >= max_agents:
                return -1
            free = free_seat(g, team)
            if free is None:
                return -1
            seat, slot = free
            summary = player_summary(self.name, self.name, seat=seat, team=team, team_slot=slot, agent=True)
            g["players"] = [*players, summary]
            # A full invite game starts; an open one on readiness (toggle_ready).
            full = invite_only and status == "created" and len(players) + 1 >= seats
            if full:
                g["status"] = "starting"
            if not await self._update_listing(game_id, g, revision):
                continue
            try:
                await jsx.js_publish(self.nc, f"jetris.game.{game_id}.roster.{self.name}", dumps(summary))
            except Exception as e:
                log.info("roster publish: %s", e)
            if full:
                await self.transition_meta(game_id, "starting")
            await self.set_presence(1, game_id)
            if invited:
                await self.consume_invite(game_id)
            return seat
        return -1

    async def create_game(self, h):
        """Host a new game (guide §5): its stream, its meta, its lobby listing and the
        game.created event. The caller joins it like any other player. Returns the game's
        ID; raises when it cannot be created."""
        teams, competitive = h.mode == MODE_TEAMS, h.mode == MODE_COMPETITIVE
        if teams:
            team_count, team_size = normalize_team_count(h.teams), max(h.players, 1)
            players = team_count * team_size
        else:
            team_count = team_size = 0
            players = max(h.players, 2 if competitive else 1)  # a competitive game needs an opponent
        policy_seats = team_size or players
        max_agents = h.max_agents if 0 < h.max_agents <= policy_seats else policy_seats
        next_count = min(max(h.next, 0), MAX_NEXT_COUNT)
        holes = min(max(h.holes, 0), MAX_GARBAGE_HOLES)
        guideline, goal = h.guideline, max(h.line_goal, 0)
        survival = normalize_survival(h.survival) if h.mode == MODE_COOPERATIVE else ""
        if survival:
            # Its rows must be clearable, nothing attacks anybody, and it runs until the
            # floor wins (gameplays §2).
            holes, guideline, goal = max(holes, MIN_SURVIVAL_HOLES), False, 0
        random_holes = h.random and holes > 0
        seed = h.seed if h.seed_set else time.time_ns()

        # Creating a stream is idempotent for an identical config, as two games of one
        # name have: the claim on the name is the meta publish, at expected sequence 0.
        game_id = h.game_name or str(uuid.uuid4())
        try:
            # The whole history is kept: ordered consumers never skip a trimmed write, and
            # spectators replay the game from its start (guide §4.1).
            await self.js.add_stream(api.StreamConfig(
                name=game_stream_name(game_id),
                subjects=["jetris.game." + game_id + ".>"],
                allow_atomic=True,
                allow_direct=True,
                storage=api.StorageType.MEMORY,
                retention=api.RetentionPolicy.LIMITS,
            ))
        except Exception as e:
            if h.game_name and getattr(e, "err_code", None) == _ERR_STREAM_NAME_IN_USE:
                raise RuntimeError(f"a game called {game_id} already exists") from e
            raise RuntimeError(f"create stream: {e}") from e

        # What the meta and the listing both carry: a setting at its default is left out,
        # as every client does.
        settings = {
            "team_count": team_count,
            "team_size": team_size,
            "team_names": team_names(team_count) if teams else None,
            "extra_columns": 0 if competitive else extra_columns(h.extra_cols),
            "garbage_holes": holes,
            "random_garbage_holes": random_holes,
            "guideline_garbage": guideline,
            "hold": h.hold,
            "split_pieces": h.split and not competitive and policy_seats > 1,
            "bag": normalize_bag(h.bag),
            "extra_rows": 0 if competitive else extra_rows(h.extra_rows),
            "line_goal": goal,
            "scoring": "individual" if h.single and h.mode == MODE_COOPERATIVE and players > 1 else "",
            "survival": survival,
        }
        settings = {k: v for k, v in settings.items() if v}
        base = {"game_id": game_id, "mode": h.mode, "status": "created", "player_count": players,
                "creator_id": self.name, "next_count": next_count, **settings}
        try:
            _, conflict = await self.meta_publish(
                game_id, {**base, "seed": seed, "created_at": now_rfc(), "piece_idx": 0}, 0)
        except Exception as e:
            raise RuntimeError(f"publish meta: {e}") from e
        if conflict:
            raise RuntimeError(f"a game called {game_id} already exists" if h.game_name
                               else f"game id {game_id} already has a meta")

        listing = {**base, "max_agents": max_agents, "players": [], "created_at": now_rfc()}
        if h.pause_alone:
            listing["agents_pause_alone"] = True
        try:
            await self.kv.put("games." + game_id, dumps(listing))
        except Exception as e:
            raise RuntimeError(f"write listing: {e}") from e
        with suppress(Exception):  # a courtesy: lobbies discover the game from the KV
            await self.nc.publish("jetris.lobby.event.game.created", _event("game.created", game_id, self.name))

        teams_shape = f" in {team_count} teams of {team_size}" if teams else ""
        policy = f"max {max_agents} agents" + " per team" * teams + ", pausing when alone" * h.pause_alone
        mode_name = {MODE_COOPERATIVE: "cooperative", MODE_COMPETITIVE: "competitive", MODE_TEAMS: "teams"}[h.mode]
        log.info("created %s game %s for %d players%s (%s, next %d, garbage holes %d, random %s, "
                 "modern garbage %s, hold %s, %s, seed %d): waiting for opponents",
                 mode_name, game_id, players, teams_shape, policy, next_count, holes, _bool(random_holes),
                 _bool(h.guideline), _bool(h.hold), bag_label(h.bag), seed)
        return game_id

    async def host_only_wait(self, game_id):
        """Wait in the lobby until the listing of the game we host for others is gone. It
        reaches our mirror a moment after the create."""
        log.info("hosting %s without a seat: waiting for it to be played out", game_id)
        seen, started = False, False
        first_look = time.monotonic()
        while not self.stopping():
            listing = self.listings.get(game_id)
            if listing is not None:
                seen = True
                if not started and o_str(listing, "status") == "in_progress":
                    started = True
                    log.info("game %s started with %d player(s)", game_id, len(players_of(listing)))
            elif seen or time.monotonic() - first_look > 10.0:
                log.info("game %s is over (its listing is gone)", game_id)
                return
            await self.sleep(0.5)

    async def unjoin_game(self, game_id):
        """Give our seat up (guide §5.6): out of the listing, a full "starting" roster
        going back to "created", and off the roster subject. An invite game's roster is
        frozen once play begins, which the meta tells."""
        while not self.nc.is_closed:
            try:
                g, revision = await self._listing(game_id)
            except Exception:
                break
            invite_only, status = o_bool(g, "invite_only"), o_str(g, "status")
            if status not in ("created", "starting") and (invite_only or status != "in_progress"):
                return
            if invite_only:
                with suppress(Exception):
                    meta, _ = await self.fetch_meta(game_id)
                    if o_str(meta, "status") not in ("created", "starting"):
                        return
            players = players_of(g)
            g["players"] = [p for p in players if p["player_id"] != self.name]
            if len(g["players"]) == len(players):
                break
            if status == "starting" and not ready_to_start(g):
                g["status"] = "created"
            if not await self._update_listing(game_id, g, revision):
                continue
            with suppress(Exception):
                await self.js.purge_stream(game_stream_name(game_id),
                                           subject=f"jetris.game.{game_id}.roster.{self.name}")
            with suppress(Exception):
                await self.nc.publish("jetris.lobby.event.game.left", _event("game.left", game_id, self.name))
            break
        await self.set_presence(0, "")

    async def toggle_ready(self, game_id):
        """Set our ready flag (CAS). Returns whether this very write met the start rule:
        then WE run the countdown."""
        while not self.stopping():
            try:
                g, revision = await self._listing(game_id)
            except Exception:
                return False
            if o_str(g, "status") == "in_progress":
                return False
            g["players"] = players_of(g)
            for p in g["players"]:
                if p["player_id"] == self.name:
                    p["ready"] = True
            elected = ready_to_start(g)
            if not o_bool(g, "invite_only"):
                # An open game's rule stays met: the write that moves the listing on is the
                # one elected.
                elected = elected and o_str(g, "status") == "created"
                if elected:
                    g["status"] = "starting"
            if await self._update_listing(game_id, g, revision):
                return elected
        return False

    async def fetch_meta(self, game_id):
        """The game's meta and its sequence. Raises when there is none."""
        raw = await jsx.get_last_msg(self.js, game_stream_name(game_id), meta_subject(game_id))
        return to_obj(raw.data), raw.seq

    async def transition_meta(self, game_id, status):
        """CAS-advance the meta to a new status, never out of a finished game."""
        for _ in range(5):
            try:
                meta, seq = await self.fetch_meta(game_id)
            except Exception as e:
                log.info("transition %s to %s: fetch meta: %s", game_id, status, e)
                await asyncio.sleep(0.25)
                continue
            cur = o_str(meta, "status")
            if cur in ("finished", "archived", "cancelled") and status != "archived":
                return False
            if cur == status:
                return True
            meta["status"] = status
            if status == "in_progress":
                meta["started_at"] = now_rfc()
            if status == "finished":
                meta["finished_at"] = now_rfc()
            with suppress(Exception):
                _, conflict = await self.meta_publish(game_id, meta, seq)
                if not conflict:
                    return True
            await asyncio.sleep(0.05)
        return False

    async def meta_publish(self, game_id, meta, expect_last):
        """Publish the meta behind a CAS on its sequence: (seq, conflict)."""
        return await jsx.cas_request(self.nc, meta_subject(game_id), dumps(meta),
                                     {jsx.H_EXPECT_LAST: str(expect_last)})

    async def run_countdown(self, game_id):
        """Publish the 5 -> 0 countdown, then start the game."""

        async def tick(seconds):
            with suppress(Exception):
                await jsx.js_publish(self.nc, f"jetris.game.{game_id}.countdown", dumps({"seconds": seconds}))

        for i in range(5, 0, -1):
            await tick(i)
            if not await self.sleep(1.0):
                return
        await tick(0)
        await asyncio.sleep(0.7)
        if await self.transition_meta(game_id, "in_progress"):
            with suppress(Exception):
                meta, _ = await self.fetch_meta(game_id)
                await serverlog.journal(self, serverlog.LOG_GAME_STARTED, game_id, o_int(meta, "mode"),
                                        o_int(meta, "player_count"))
            await self.set_listing_status(game_id, "in_progress")

    async def run(self):
        """Connect, keep our presence and the lobby mirror, and play the games selected.
        Raises when the connection cannot be made, or closes for good."""
        try:
            await self.connect()
            lobby = await jsx.KvWatch.start(self.kv, ">")
        except BaseException:
            if self.nc is not None and not self.nc.is_closed:
                self.stop()
                with suppress(Exception):
                    await self.nc.close()
            raise
        log.info("%s connected to %s", self.name, _url_str(self.nc.connected_url))
        await self.set_presence(0, "")
        aio.spawn(self._tasks, self.presence_loop())
        aio.spawn(self._tasks, self.lobby_watch(lobby))
        try:
            while not self.stopping():
                game_id, invited = await self.select_game()
                if not game_id:
                    break
                idx = await self.join_game(game_id, invited)
                if idx < 0:
                    if invited:
                        await self.decline_invite(game_id)
                    await self.sleep(1.0)
                    continue
                log.info("joined game %s as player %d", game_id, idx)
                won = await self.play_game(game_id, idx)
                log.info("game %s over: %s", game_id, "won" if won else "lost")
                if self.once:
                    break
        finally:
            with suppress(Exception):
                await asyncio.wait_for(self.kv.delete("players." + self.name), timeout=3.0)
            self.stop()  # so that on_closed does not take our own close for a loss
            self.plan_pool.close()
            for task in list(self._tasks):
                task.cancel()
            await asyncio.gather(*self._tasks, return_exceptions=True)
            with suppress(Exception):
                await self.nc.drain()
        if self.conn_err is not None:
            raise ConnectionError(f"NATS connection closed: {self.conn_err}")

    async def play_game(self, game_id, idx):
        self.game = Game(self, game_id, idx)
        try:
            won = await self.game.run()
        finally:
            self.game = None
        await self.set_presence(0, "")
        return won

    async def set_listing_status(self, game_id, status):
        """Mirror the meta's status onto the listing, unless it is as far already."""
        for _ in range(5):
            try:
                g, revision = await self._listing(game_id)
            except Exception:
                return
            if o_str(g, "status") not in ("created", "starting"):
                return
            g["status"] = status
            if await self._update_listing(game_id, g, revision):
                return
