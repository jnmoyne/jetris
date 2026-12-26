"""Games without a server, around a stub agent."""

import asyncio
import random

from python_mk2 import consts
from python_mk2.blackboard import CLAIM_VERSION, PHASE_PLANNED, Claim, Coordinator
from python_mk2.difficulty import difficulty_tuning
from python_mk2.game import Game
from python_mk2.rules import MIN_EXTRA_COLUMNS
from python_mk2.shared import shared_height, shared_width
from python_mk2.wire import WireCell, dumps, parse_event, player_summary
from python_mk2.workers import PlanPool


class StubAgent:
    """What a Game reads of its agent, with nothing behind it."""

    def __init__(self, name="me"):
        self.name = name
        self.pub = consts.PUB_OPTIMISTIC
        self.tn = difficulty_tuning("hard")
        self.rng = random.Random(1)
        self.trace = False
        self.soft_drop = False
        self.well = "auto"
        self.coordinate = True
        self.wait = 600.0
        self.stop_ev = asyncio.Event()
        self.tasks = set()
        self.listings = {}
        self.plan_pool = PlanPool(0)
        self.nc = self.js = self.kv = None
        self.bb_bucket = "JETRIS_BLACKBOARD"
        self.bb = None

    def stop(self):
        self.stop_ev.set()

    def stopping(self):
        return self.stop_ev.is_set()


def make_game(name="me", idx=0, **attrs):
    """A Game with the given attributes set, cooperative by default."""
    g = Game(StubAgent(name), "g", idx)
    g.mode = consts.MODE_COOPERATIVE
    for k, v in attrs.items():
        setattr(g, k, v)
    return g


def sweep_test_game(seats):
    """A crew's board of `seats` seats."""
    g = make_game()
    g.player_count, g.seats_on_pf, g.extra = seats, seats, MIN_EXTRA_COLUMNS
    g.w, g.h = shared_width(seats, MIN_EXTRA_COLUMNS), shared_height(seats, 0)
    g.spawn_c = g.spawn_column([])
    return g


def path_test_game():
    """A crew's board of two seats (14 columns)."""
    g = sweep_test_game(2)
    g.roster = [seat("me", 0), seat("peer", 1)]
    g.spawn_c = g.spawn_column(g.present_slots(g.roster))
    return g


def coord_test_game():
    """The same, coordinated."""
    g = path_test_game()
    g.coord = Coordinator(board="crew", key="g.crew.0", watch="g.crew.*")
    return g


def seat(player_id, seat_no=0, team=0, team_slot=0):
    return player_summary(player_id, "", seat=seat_no, team=team, team_slot=team_slot)


def event(**fields):
    """A game event with every field present, as the consumers hand it on."""
    return parse_event(dumps(fields))


def fill_row(g, r, *except_cols):
    for c in range(g.w):
        if c not in except_cols:
            g.locked[(r, c)] = WireCell(o=True, t=1)


def lock_column(g, col, from_row):
    for r in range(from_row, g.h):
        g.locked[(r, col)] = WireCell(o=True, t=1)


def planned(seat_no, piece, typ, rot, col, rev):
    return Claim(v=CLAIM_VERSION, seat=seat_no, piece=piece, type=typ, rot=rot, col=col, phase=PHASE_PLANNED,
                 eta_ms=150, rev=rev)
