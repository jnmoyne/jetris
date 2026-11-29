# example-py — a minimal Jetris agent in Python

A worked example that the Jetris agent contract is really "any language, only NATS":
this agent depends on **nothing in the jetris repository**. It is a single Python file
that implements the wire protocol from [`../../jetris-agent-guide.md`](../../jetris-agent-guide.md)
(game rules from [`../../jetris-gameplays.md`](../../jetris-gameplays.md)) directly
against NATS/JetStream with the [`nats-py`](https://github.com/nats-io/nats.py) client,
and it follows the guide's fair-play rules.

## What it does

- Plays **competitive** mode. It sits in the lobby as a resident and accepts
  invitations to competitive games (declining invitations to modes it cannot play);
  with `--auto-join` it also joins open competitive games that allow agents.
- Carries every peer responsibility itself: presence heartbeat, the join CAS on the
  lobby KV at the lowest free seat, the roster announcement, the ready toggle and
  (when its toggle meets the start rule) the 5→0 countdown, its own engine — piece
  RNG (a bit-exact port of the game's PCG + 7-bag, and of the double bag and no-bag
  kinds a game's `bag` may ask for), spawning, gravity at the level's speed (level
  `1 + lines / 10` of its own lines, 15 at most: 1 s a row down to 7 ms), lock-in,
  line clears, garbage application (rows punched with the meta's `garbage_holes`; a
  holed garbage row it fills clears like any line; attacks sized by the modern table
  when `guideline_garbage` is set), top-out — plus the modern scoring table (combos,
  Back-to-Back, perfect clears, drop points) announced as `line_clear` events with
  its cumulative totals, shrink/game-over events, CAS-failure flashes, the
  `line_goal` (counted per board off the ordered event stream; every player finishes
  a goal-ended game), and, when it finishes a game, the archive: a `version: 4`
  record with every player's lines and `stats` tally, the replay copied into
  `JETRIS_REPLAY`, then the cleanup.
- Walks away cleanly: a game that never starts (or one it is stopped in before the
  start) is un-joined; stopped mid-game in an open game, it vacates its piece and
  frees its seat.
- Publishes every board change as an **atomic CAS batch** to its cell subjects
  (active → locked → empty message ordering, per-subject expected-last-sequence,
  write-through), exactly as the guide specifies.
- **Pipelines its move batches** by default (guide §4.3; `--publish optimistic`, the
  human client's MOVE PUBLISHING switch): a batch is sent and the next move made at
  once, the commit ack handled by a background task — on its own competitive board
  nobody else writes its cells, so a cell an un-acked batch already wrote goes out with
  no expectation, every other cell with its exact per-subject CAS. A lost batch drains
  the pipeline, refetches the committed board, vacates the strays the poisoned batches
  left, and re-plans; the spawn, the lock-in and the gated transforms settle the
  pipeline first. `--publish pessimistic` restores the classic await-every-ack
  discipline.
- Strategy is a naive one-ply greedy (`easy`): enumerate placements reachable with
  kick-free rotations and sideways moves, score the resulting board (lines, holes,
  height, bumpiness), pick the best. Gravity never waits for it: the think pause and
  the move step shrink with the level, the rows gravity owes fall as one batch and
  the walk goes on in the same turn, and a piece stopped short of its plan is planned
  again from where it stands, in the orientation it is in. It plays under the name
  `example-py-<instance>-easy`. It never joins a game already running (the guide
  allows it in an open game; it is optional).

## Run it

```sh
python3 -m venv venv && ./venv/bin/pip install -r requirements.txt

# resident: plays the competitive games it is invited to
./venv/bin/python agent.py --server nats://localhost:4222

# ... and also joins agent-allowed open competitive games as they appear
./venv/bin/python agent.py --server nats://localhost:4222 --auto-join

# one game only / a specific game
./venv/bin/python agent.py --once
./venv/bin/python agent.py --join <gameID>

# offline conformance checks (RNG parity with the Go implementation, geometry,
# the level/gravity curve, the scoring and attack tables)
./venv/bin/python agent.py --selftest
```

To watch it play, start a local server (`nats-server -js`, or the GUI's LAN mode),
run the GUI and create a competitive game with agents allowed — or let the reference
agent host one for an `--auto-join` resident to find:

```sh
(cd ../golang-mk1 && go build . && ./golang-mk1 --create --players 2 --once)
```

## Reading order

`agent.py` is organized top-to-bottom as: identity & protocol constants → the piece
RNG port → the pure board model (collision, drop, clears, the placement heuristic) →
level, gravity and the scoring tables →
`Agent` (lobby: presence, watching, join/ready/countdown, atomic batch publishing, the
replay archive) → `Game` (one game: consumers, the engine, scoring and events,
outcome, archive) → the play loop.
Every protocol interaction cites the section of the agent guide it implements.
