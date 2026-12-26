"""One game's account of the agent's traffic and of what coordinating cost: the
log's `stats:` line at the end of the game, which scripts/bench-mk2.sh reads.
"""

import time
from dataclasses import dataclass, field
from datetime import datetime

from .consts import MODE_COMPETITIVE, MODE_COOPERATIVE, MODE_TEAMS
from .wire import log


@dataclass
class CoordStats:
    cas_losses: int = 0       # dropped writes, counted where they flash
    walk_waits: int = 0       # waits on a teammate's falling piece
    walk_wait_ms: int = 0
    deferred_spawns: int = 0  # by a foreign piece on our spawn box
    deferred_ms: int = 0
    spawn_unblocks: int = 0   # stale spawn blockers vacated
    idle_vacates: int = 0     # idle or seatless foreign pieces vacated
    lock_retries: int = 0     # on a shared board
    locks_dropped: int = 0    # given up, the piece re-planned
    claims_yielded: int = 0   # re-planned for an earlier overlapping claim
    dep_waits: int = 0        # drops held for an earlier claim to land
    dep_wait_ms: int = 0
    echo_timeouts: int = 0    # claims played uncoordinated: their echo never came
    reach_cols: int = 0       # columns from our spawn point to each landing, summed
    stand_locks: int = 0      # locked away from the planned column: the lock delay ran out
    hurries: int = 0          # think pauses cut short by a teammate waiting on us
    intents_made: int = 0     # next-piece placements announced, first in line only
    intents_kept: int = 0     # of those, the ones the piece was played at
    holes_made: int = 0       # covered cells our locks added, as the board stood at the lock
    holes_planned: int = 0    # of those, the ones the plans expected
    replans: dict = field(default_factory=dict)  # by reason
    started: float = 0.0      # monotonic

    def note_replan(self, reason):
        """Caller holds mu."""
        self.replans[reason] = self.replans.get(reason, 0) + 1


class StatsMixin:
    def stats_line(self):
        """The game's account in one line whose format scripts/bench-mk2.sh
        parses. Caller holds mu."""
        mode = {MODE_COOPERATIVE: "coop", MODE_COMPETITIVE: "competitive", MODE_TEAMS: "teams"}.get(self.mode, "")
        shared = self.score
        if self.mode == MODE_COOPERATIVE:
            shared = self.shared_score
        elif self.mode == MODE_TEAMS and 0 <= self.team < len(self.team_scores):
            shared = self.team_scores[self.team]
        st = self.st
        replans = ",".join(f"{k}:{st.replans[k]}" for k in sorted(st.replans)) or "none"
        duration = time.monotonic() - st.started if st.started else 0.0
        reach = st.reach_cols / self.piece_idx if self.piece_idx > 0 else 0.0
        quads = self.stats_for(self.a.name).quads
        return (f"stats: game={self.id} mode={mode} seat={self.idx} coordinate={str(self.coord is not None).lower()} "
                f"pieces={self.piece_idx} lines={self.lines} score={self.score} shared_score={shared} "
                f"cas_losses={st.cas_losses} walk_waits={st.walk_waits}/{st.walk_wait_ms}ms "
                f"deferred_spawns={st.deferred_spawns}/{st.deferred_ms}ms spawn_unblocks={st.spawn_unblocks} "
                f"idle_vacates={st.idle_vacates} lock_retries={st.lock_retries} locks_dropped={st.locks_dropped} "
                f"replans={replans} claims_yielded={st.claims_yielded} dep_waits={st.dep_waits}/{st.dep_wait_ms}ms "
                f"echo_timeouts={st.echo_timeouts} reach={reach:.1f} quads={quads} stand_locks={st.stand_locks} "
                f"hurries={st.hurries} intents={st.intents_kept}/{st.intents_made} "
                f"holes={st.holes_made}/{st.holes_planned} duration={duration:.1f}s")

    def trace(self, fmt, *args):
        """Log one step of a piece's lifecycle when --trace is on."""
        if self.a.trace:
            stamp = datetime.now().strftime("%H:%M:%S.%f")
            log.info("%s seat %d piece %d: " + fmt, stamp, self.idx, self.piece_idx, *args)
