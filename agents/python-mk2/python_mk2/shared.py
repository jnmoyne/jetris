"""What the shared boards of cooperative and teams games add to game.py
(jetris-gameplays.md §3/§5, guide §4)."""

import time
from contextlib import suppress

from . import aio, jsx
from .consts import HEADROOM, MODE_COMPETITIVE, MODE_COOPERATIVE, MODE_TEAMS
from .coord import REPLAN_COLLAPSE
from .path import Active
from .pieces import SPAWN_COL, WIDTH, piece_cells
from .rng import piece_set_for
from .rules import extra_rows, normalize_team_count
from .scoring import PlayerStats
from .wire import (EMPTY_CELL, CASError, CellUpd, dumps, event_clear, log, merge_cells, moved_cells, o_bool, o_int,
                   parse_cell, to_obj)

# A shared board's extra rows go at the bottom, so the spawn rows and the top-out
# rule are the same on every board.
STANDARD_HEIGHT = HEADROOM + 20

# How many seconds a transform's batch is taken to be still arriving.
TRANSFORM_OPEN_FOR = 2.0

# The level and the speed curve (gameplays §7), the same in every mode.
MIN_LEVEL = 1
MAX_LEVEL = 15
LINES_PER_LEVEL = 10


def shared_width(seats, extra):
    return WIDTH + max(seats - 1, 0) * extra


def shared_height(seats, extra):
    return STANDARD_HEIGHT + max(seats - 1, 0) * extra_rows(extra)


def team_letter(t):
    """A team index as every screen shows it: A, B, C, …"""
    return chr(ord("A") + t) if 0 <= t < 26 else str(t)


def level_of(lines):
    return min(MIN_LEVEL + max(lines, 0) // LINES_PER_LEVEL, MAX_LEVEL)


def gravity_interval(level):
    """Seconds per row at a level: (0.8 − (L − 1) × 0.007)^(L − 1), 1 s at level 1
    down to 7 ms at level 15."""
    n = min(max(level, MIN_LEVEL), MAX_LEVEL) - 1
    return (0.8 - n * 0.007) ** n


def parse_cell_subject(subject):
    """(row, col) off a …playfield.cell.<r>.<c> subject, or None."""
    r, _, c = subject.partition(".playfield.cell.")[2].partition(".")
    try:
        return int(r), int(c)
    except ValueError:
        return None


class SharedMixin:
    def teams(self):
        return normalize_team_count(self.team_count)

    def team_size(self):
        return self.player_count // self.teams()

    def level(self):
        """The level of this seat's own lines in competitive, the whole board's in
        cooperative, the OWN team's in teams."""
        if self.mode == MODE_COOPERATIVE:
            return level_of(self.total_lines)
        if self.mode == MODE_TEAMS:
            return level_of(self.team_lines[self.team])
        return level_of(self.lines)

    def gravity_now(self):
        return gravity_interval(self.level())

    def shared(self):
        return self.mode != MODE_COMPETITIVE

    def gated(self):
        """Whether the board's transforms go through the txn gate: a team's, and
        the crew's while its floor rises."""
        return self.mode == MODE_TEAMS or (self.mode == MODE_COOPERATIVE and bool(self.survival))

    def note_transform_batch(self, txn, batch_id, last):
        """Follow a teammate's transform onto our view, a message at a time: its
        batch opens with the txn register (txn) and is whole once its last message
        is folded (last). In between, our view is of neither board. Caller holds
        mu."""
        if txn and last:
            self.transform_open = ""  # a register alone in its batch
        elif txn:
            self.transform_open, self.transform_open_at = batch_id, time.monotonic()
        elif last and batch_id == self.transform_open:
            self.transform_open = ""

    def transform_in_part(self):
        """Whether our view holds a teammate's transform in part: no lock is
        decided on it. Caller holds mu."""
        return bool(self.transform_open) and time.monotonic() - self.transform_open_at < TRANSFORM_OPEN_FOR

    def shared_blocked(self, cells):
        """Whether another player's falling piece holds any of the cells: a
        transient obstacle, which never locks a piece or tops it out."""
        return not self.others_act.keys().isdisjoint(cells)

    def can_move(self, cells):
        return self.can_place(cells) and not self.shared_blocked(cells)

    def drop_row_shared(self, a):
        """The hard-drop row honoring other players' pieces (a piece never locks
        on a falling one: it waits)."""
        row = a.row
        while self.can_move(piece_cells(a.pt, a.orient, row + 1, a.col)):
            row += 1
        return row

    async def handle_board_msg(self, m):
        """Fold one delivered board message. Our own echoes are no-ops (the write
        recorded their sequences); a newer cell may move even OUR piece, when
        another player's transform shifted it."""
        subject, seq = m.subject, m.metadata.sequence.stream
        self.note_stream_seq(seq)
        # The batch says when a transform has arrived whole.
        hdrs = m.headers or {}
        batch_id, batch_end = hdrs.get(jsx.H_BATCH_ID, ""), bool(hdrs.get(jsx.H_BATCH_COMMIT))
        if subject.endswith(".playfield.garbage"):
            reg = to_obj(m.data)
            async with self.mu:
                self.fold_garbage_register(reg, seq)
                need = self.garbage_owed > self.txn_applied and not self.dead
            if need and (self.mode == MODE_TEAMS or self.survival):
                # Any member alive may apply it: the txn gate admits one.
                aio.spawn(self.tasks, self.apply_owed_garbage())
            if self.survival:
                # Ours or a crewmate's, a raise re-arms the clock.
                self.survival_kick.set()
            return
        if subject.endswith(".playfield.txn"):
            t = to_obj(m.data)
            async with self.mu:
                if seq > self.txn_seq:
                    self.txn_seq = seq
                    self.note_transform_batch(True, batch_id, batch_end)
                    self.txn_applied = max(self.txn_applied, o_int(t, "applied"))
                    topped = t.get("topped")
                    if isinstance(topped, list) and self.idx in topped:
                        # A garbage cascade pushed our piece off the top.
                        self.dead = True
                        self.piece = None
                    if o_bool(t, "full"):
                        self.dead = True  # locked rows past the top: the whole board is out
            return
        at = parse_cell_subject(subject)
        if at is None:
            return
        wc = parse_cell(m.data) or EMPTY_CELL
        async with self.mu:
            self.note_transform_batch(False, batch_id, batch_end)
            self.fold_cell(at, wc, seq)

    def fold_cell(self, at, wc, seq):
        """Fold one delivered cell. Caller holds mu."""
        if seq <= self.seqs.get(at, 0):
            return  # our own write-through, or older
        self.seqs[at] = seq
        if wc.a:
            self.locked.pop(at, None)
            p = Active(wc.t, wc.r, wc.ar, wc.ac)
            if not self.shared() or wc.pi == self.idx:
                self.own_act[at] = p
                self.others_act.pop(at, None)
                self.peer_cells.pop(at, None)
                self.adopt_own_piece(p)
            else:
                self.own_act.pop(at, None)
                self.others_act[at] = wc.pi
                self.others_piece[wc.pi] = p
                self.note_peer_cell(at, wc, seq, time.monotonic())
            return
        self.own_act.pop(at, None)
        self.drop_owner(at)
        if wc.o:
            self.locked[at] = wc
        else:
            self.locked.pop(at, None)

    def adopt_own_piece(self, p):
        """Adopt p as our piece when another player's transform has moved it there.

        Only once the stream holds it WHOLE: a stale collapse can leave a partial
        copy, and adopting that would orphan the real piece as a ghost. And never
        with batches of ours in flight, whose echoes only catch up with our
        projection. The cells left behind are strays (stray_own_cells). Caller
        holds mu."""
        if self.inflight > 0 or self.piece == p:
            return
        if any(self.own_act.get(c) != p for c in p.cells()):
            return
        was = self.piece
        self.piece = p
        if was is None:
            return
        if p.row > was.row and p == was._replace(row=p.row):
            # A clear collapsed rows under it: the plan moves down with it.
            self.plan_shift += p.row - was.row
        else:
            # The rows the plan was made on are gone.
            self.request_replan(REPLAN_COLLAPSE)

    def drop_owner(self, at):
        """Forget another player's cell, and their piece with the last of them.
        Caller holds mu."""
        self.peer_cells.pop(at, None)
        pi = self.others_act.pop(at, None)
        if pi is not None and pi not in self.others_act.values():
            self.others_piece.pop(pi, None)

    def completed_rows_shared(self):
        """The completed rows no falling piece crosses."""
        return [r for r in self.completed_rows() if not self.shared_blocked((r, c) for c in range(self.w))]

    def clear_projection(self, rows):
        """The post-clear board: the settled map collapsed, and every other
        player's falling piece shifted down with the stack, by owner."""
        removed = set(rows)
        new_locked = {}
        shift = 0
        for r in range(self.h - 1, -1, -1):
            if r in removed:
                shift += 1
                continue
            for c in range(self.w):
                cc = self.locked.get((r, c))
                if cc is not None:
                    new_locked[(r + shift, c)] = cc
        # Down by the cleared rows below it: none can cross it.
        moved = {}
        for pi, p in sorted(self.others_piece.items()):
            bottom = max(r for r, _ in p.cells())
            moved[pi] = p._replace(row=p.row + sum(r > bottom for r in rows))
        return new_locked, moved

    async def collapse_rows(self, rows):
        """Take completed rows out, every other player's piece coming down with the
        stack, and return how many went. A teammate's move or lock meanwhile rejects
        the batch, and it is made again on the refetched board. Caller holds mu."""
        for attempt in range(5 if self.shared() and not self.gated() else 3):
            if attempt > 0:
                await self.refresh_registers()
                await self.resync()
                rows = self.completed_rows_shared()
                if not rows:
                    return 0
            new_locked, moved = self.clear_projection(rows)
            diff = self.diff_cells(new_locked)
            for pi, to in moved.items():
                diff += moved_cells(self.others_piece[pi], to, pi, new_locked)
            try:
                await self.publish_transform("clear", merge_cells(diff))
            except CASError:
                self.trace("clear of rows %s: attempt %d lost its CAS", rows, attempt + 1)
                continue
            except Exception as e:
                log.info("clear: %s", e)
                return 0
            self.locked = new_locked
            self.others_piece.update(moved)
            self.reindex_others()
            return len(rows)
        log.info("clear: gave up on rows %s", rows)
        return 0

    def reindex_others(self):
        """Rebuild the cell→owner map from the per-owner pieces, and the cells'
        idle clocks with it, since our own echoes are not folded. Caller holds
        mu."""
        self.others_act = {c: pi for pi, p in self.others_piece.items() for c in p.cells()}
        self.rebuild_peer_cells(time.monotonic())

    async def publish_line_clear(self, c, pts, rows):
        """Announce a lock that scored, with our CUMULATIVE totals: receivers fold
        the deltas, so a lost event costs nothing."""
        ev = {
            "kind": "line_clear", "player_id": self.a.name, "player_idx": self.idx,
            "lines_cleared": c.lines, "cleared_rows": rows, "score": pts,
            "team": self.team, "total_score": self.score, "total_lines": self.lines,
            "piece_count": self.piece_idx + 1,  # the index advances after the lock
        }
        if c.back_to_back:
            ev["back_to_back"] = True
        if c.combo > 0:
            ev["combo"] = c.combo
        if c.perfect:
            ev["perfect"] = True
        with suppress(Exception):
            await jsx.js_publish(self.a.nc, f"jetris.game.{self.id}.events.line_clear.{self.a.name}", dumps(ev))

    async def fold_line_clear(self, ev):
        """Fold another player's cumulative totals (a line_clear's, or its
        game_over's) into the shared or team scoreboards."""
        pid = ev["player_id"]
        if pid == self.a.name:
            return  # already folded at publish time
        async with self.mu:
            last = self.sender_totals.get(pid, (0, 0))
            ds, dl = ev["total_score"] - last[0], ev["total_lines"] - last[1]
            if ds < 0 or dl < 0:
                return
            self.sender_totals[pid] = (ev["total_score"], ev["total_lines"])
            # An event that moves no total is a replay: nothing to tally.
            self.sender_pieces[pid] = max(self.sender_pieces.get(pid, 0), ev["piece_count"])
            if ev["kind"] == "line_clear" and (ds > 0 or dl > 0):
                self.stats_for(pid).tally(event_clear(ev), ev["t_spin"], self.mode != MODE_COOPERATIVE,
                                          self.guideline)
            self.sender_teams[pid] = ev["team"]
            if self.mode == MODE_COOPERATIVE:
                # Scored per seat, the crew shares lines (the level) but not points.
                if not self.individual:
                    self.shared_score += ds
                self.total_lines += dl
            elif self.mode == MODE_TEAMS and 0 <= ev["team"] < len(self.team_scores):
                self.team_scores[ev["team"]] += ds
                self.team_lines[ev["team"]] += dl

    def stats_for(self, pid):
        """A seat's tally. Caller holds mu."""
        return self.sender_stats.setdefault(pid, PlayerStats())

    def team_dead(self, t):
        """Whether every member of team t is out. Caller holds mu."""
        members = [p["player_id"] for p in self.roster if p["team"] == t]
        if not members:
            return self.had_rivals  # every member has left an open game
        return all(self.eliminated.get(m) for m in members)

    def others_dead(self):
        """Whether every team but ours is out: we have won. Caller holds mu."""
        return all(t == self.team or self.team_dead(t) for t in range(self.teams()))

    def winning_team(self):
        """The team that reached the line goal, else the one team standing, or -1
        while there is no such team. Caller holds mu."""
        if self.goal_decided:
            return self.goal_team
        alive = [t for t in range(self.teams()) if not self.team_dead(t)]
        return alive[0] if len(alive) == 1 else -1

    def next_garbage_target(self):
        """The team our next attack lands on: attacks rotate over the opponents still
        standing. Caller holds mu."""
        n = self.teams()
        for _ in range(n - 1):
            t = (self.team + 1 + self.attack_rotor % (n - 1)) % n
            self.attack_rotor += 1
            if not self.team_dead(t):
                break
        return t

    async def vacate_own_piece(self):
        """Take our piece off the board on the way out, behind the txn gate so that a
        racing raise cannot resurrect it: left behind it is an obstacle nobody can
        lock against. Caller holds mu."""
        await self.settle_pipeline()
        max_attempts = 10
        for attempt in range(max_attempts):
            if attempt > 0:
                await self.resync()
                await self.refresh_registers()
            if self.piece is None:
                return
            try:
                await self.publish_transform("vacate", [CellUpd(c) for c in self.own_active_cells()])
            except CASError:
                continue
            except Exception as e:
                log.info("vacate: %s", e)
            self.piece = None
            return
        log.info("vacate: gave up after %d attempts, the dead piece may linger until the next board transform",
                 max_attempts)
        self.piece = None

    async def wait_for_verdict(self):
        """Wait until one team is left (or our own is out), and return whether it
        is ours. The winning side archives."""
        deadline = time.monotonic() + 600.0
        while True:
            async with self.mu:
                enemy_dead = self.others_dead()
                own_dead = self.team_dead(self.team)
            if enemy_dead:
                await self.transition_finished_and_archive()
                return True
            if own_dead:
                await self.wait_for_end()
                return False
            which = await aio.wait_any([self.ended, self.a.stop_ev], 0.5)
            if which == 0:
                async with self.mu:
                    return self.others_dead()
            if which == 1 or time.monotonic() >= deadline:
                return False

    def my_slot(self):
        """This seat's slot on its playfield."""
        return self.team_slot if self.mode == MODE_TEAMS else self.idx

    def spawn_column(self, present):
        """Our spawn column among the slots PRESENT on our playfield."""
        return self.spawn_column_for(self.my_slot(), present)

    def spawn_column_for(self, slot, present):
        """Where a slot's pieces spawn (gameplays §3/§5): the slots present, in
        order, are one extra-columns step apart and centred on the board. A slot
        the roster lacks counts as present; with no roster at all every seat is."""
        seats = self.seats_on_pf
        if seats <= 1:
            return SPAWN_COL
        ranked = {s for s in present if 0 <= s < seats}
        if not ranked or not 0 <= slot < seats:
            return max(slot, 0) * self.extra + SPAWN_COL
        ranked = sorted(ranked | {slot})
        # The empty seats' columns are split evenly to either side.
        base = (seats - len(ranked)) * self.extra // 2
        return base + ranked.index(slot) * self.extra + SPAWN_COL

    def present_slots(self, roster):
        """The slots a roster seats on our playfield."""
        if self.mode == MODE_COOPERATIVE:
            return sorted(p["seat"] for p in roster)
        if self.mode == MODE_TEAMS:
            return sorted(p["team_slot"] for p in roster if p["team"] == self.team)
        return []

    def redeal_locked(self, present):
        """In a split-pieces game, deal the seven types among the slots PRESENT and
        take our rank's ration (no roster: every slot, the deal at creation).
        Returns whether it changed. Caller holds mu."""
        if not self.split or self.seats_on_pf <= 1:
            return False
        slots = sorted({s for s in present if 0 <= s < self.seats_on_pf})
        if slots and slots == self.present_pf:
            return False
        self.present_pf = slots or None
        slots = slots or list(range(self.seats_on_pf))
        rank = slots.index(self.my_slot()) if self.my_slot() in slots else 0  # not in the deal: the first ration
        self.ration = piece_set_for(self.meta_seed, len(slots), rank)
        return True

    def playfield_lines_locked(self, ev):
        """The lines cleared so far on the playfield of ev's sender. Caller holds
        mu."""
        if self.mode == MODE_COOPERATIVE:
            return self.lines + sum(t[1] for t in self.sender_totals.values())
        if self.mode == MODE_TEAMS:
            own = self.lines if ev["team"] == self.team else 0
            return own + sum(t[1] for pid, t in self.sender_totals.items() if self.sender_teams[pid] == ev["team"])
        if ev["player_id"] == self.a.name:
            return self.lines
        return self.sender_totals.get(ev["player_id"], (0, 0))[1]

    async def check_line_goal(self, ev):
        """End the game once a line_clear (our own echo included) takes its sender's
        playfield to the line goal (guide §5)."""
        if self.line_goal <= 0:
            return
        async with self.mu:
            if self.goal_decided or self.playfield_lines_locked(ev) < self.line_goal:
                return
            self.goal_decided = True
            self.goal_by, self.goal_team = ev["player_id"], ev["team"]
            if self.mode == MODE_COOPERATIVE:
                self.goal_won = not self.individual or self.individual_winner_locked()
            elif self.mode == MODE_TEAMS:
                self.goal_won = ev["team"] == self.team
            else:
                self.goal_won = ev["player_id"] == self.a.name
            log.info("line goal reached by %s's playfield: %s", ev["player_id"],
                     "we win" if self.goal_won else "we lose")
            self.mark_ended()
