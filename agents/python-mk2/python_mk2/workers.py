"""Worker processes for the planner's lookahead: a deep plan is one independent
search per placement in the beam (planner.plan_roots), which side by side fit in
a think pause. Without workers the searches run in a thread, one by one."""

import os
import signal
from concurrent.futures import ProcessPoolExecutor
from contextlib import suppress

from .planner import PLAN_BEAM
from .wire import log


def _worker_init():
    # A terminal's Ctrl-C reaches the whole process group; the agent shuts the
    # workers down itself.
    signal.signal(signal.SIGINT, signal.SIG_IGN)


def _ready():
    """Nothing to do: the worker importing this module is the warm-up."""


class PlanPool:
    """The lookahead workers, started on first use. workers < 0 picks one per
    placement in the beam, as far as the cores allow; 0 is no pool."""

    def __init__(self, workers=-1):
        if workers < 0:
            workers = min(PLAN_BEAM, (os.cpu_count() or 1) - 1)
        self.workers = workers if workers >= 2 else 0
        self._pool = None

    def get(self):
        """The executor for lookahead jobs, None for no pool."""
        if self.workers == 0:
            return None
        if self._pool is None:
            try:
                self._pool = ProcessPoolExecutor(max_workers=self.workers, initializer=_worker_init)
            except Exception as e:
                self.failed(e)
        return self._pool

    def warm(self):
        pool = self.get()
        if pool is None:
            return
        try:
            for _ in range(self.workers):
                pool.submit(_ready)
        except Exception as e:
            self.failed(e)

    def failed(self, err):
        """The pool broke or would not start: plan in-process from here on."""
        if self.workers:
            log.info("planner workers: %r, planning in-process", err)
        self.workers = 0
        self.close()

    def close(self):
        pool, self._pool = self._pool, None
        if pool is not None:
            with suppress(Exception):
                pool.shutdown(wait=False, cancel_futures=True)
