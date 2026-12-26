# golang-mk1 — a self-contained Jetris agent in Go

A Go sibling of [`example-python`](../example-python/): it depends on **nothing in the
jetris repository** (its own `go.mod`; its only dependencies are the
[`nats.go`](https://github.com/nats-io/nats.go) client and two
[orbit](https://github.com/synadia-io/orbit.go) helpers — `natscontext` for NATS-CLI-compatible
contexts and `jetstreamext` for the multi-subject direct get that snapshots a board in
one round trip) and implements the wire protocol
from [`../../jetris-agent-guide.md`](../../jetris-agent-guide.md) — game rules from
[`../../jetris-gameplays.md`](../../jetris-gameplays.md) — directly against NATS/JetStream,
following the guide's fair-play rules. Unlike the example, it plays with the repo agent's
strong **Dellacherie** brain and its `easy`/`medium`/`hard` difficulties.

## What it does

- Plays **all three modes** — cooperative (one shared wide board, deferred spawns,
  merge-retry clears, shared score), competitive (private boards, the garbage ledger),
  and teams (a coop-style board per team, team-vs-team garbage with cascading piece
  lifts, team verdicts). It sits in the lobby as a resident, accepts invitations
  (teams invitations join the invited team), and with `--auto-join` also joins open
  games that allow agents. With `--create` it **hosts** any mode: it creates the game
  stream + meta + lobby listing itself (agent seats open by default), joins its own
  game, and waits for opponents — under a name of its own with `--game-name`, the
  name being the game's ID and so its stream's.
- Outlives its server: when the NATS server goes away the resident just waits, idle
  (no CPU), while nats.go reconnects in the background — forever, it never gives up — and
  its lobby mirror and presence pick up by themselves once the server is back. Only a
  fatal close (an authorization failure on reconnect, say) ends it, with an error.
- Carries every peer responsibility itself: presence heartbeat, the join CAS on the lobby
  KV, the roster announcement, the ready toggle and (when its toggle completes the set) the
  5→0 countdown, its own engine — the game's piece sequence off its seed (PCG + 7-bag)
  (the double bag and no bag a game's `bag` may ask for included),
  spawning, gravity (the Tetris Worlds curve at the level in every mode — its own lines'
  in competitive — the rows a deadline owes moved as one batch, and a lost batch's rows
  owed again at once), lock-in, line clears, garbage application, top-out — plus per-player
  game-over events, CAS-failure flashes, and, when it wins, the finish → archive → cleanup
  sequence.
- Publishes every board change as an **atomic CAS batch** to its cell subjects
  (active → locked → empty ordering, per-subject expected-last-sequence, write-through), and
  every bulk transform (line-clear collapse, garbage cascade) as a **gated** batch behind
  its txn register — exactly as the guide specifies.
- On a shared board its **lock is a CAS batch that asserts its footing** (`footing`,
  `lockPiece`): every cell it writes carries the sequence the agent holds for it, plus
  one settled cell right under the landing, written again as it is. A crewmate's clear
  that took the rows under the landing rejects the batch — the piece would have settled
  in the air — and so does a raise that brought the stack up into the landing, where the
  footing can read exactly as it did (garbage on garbage) and only the landing's own
  cells tell. The piece, still active, is planned again on the refetched board; the lock
  is never published again as it was (guide §4.3). Behind the gate (a team's board, the
  crew's when its floor rises) the footing's message asserts the board's **txn register**
  instead — no transform committed since the landing was decided, whatever the cells
  read — and no lock is decided while a teammate's transform is folded only in part
  (`noteTransformBatch`).
  A transform of the agent's **own** gives it every sequence a lock asserts, so the lock
  looks at the board once more as it is built (`landable`): a landing its own view holds
  taken or unsupported — worked out before a raise it applied itself — is not published.
  And a gated batch is written through to the agent's record of its own cells
  (`noteOwnWrites`): a raise that lifted its own piece used to leave the old cells on its
  books as strays, and the next move vacated them — the stack, by then.
- On a shared board **every cell of a gated transform carries its expectation**
  (`publishGatedBatch`): the gate orders transforms against each other, and a teammate's
  lock is no transform. A collapse or a raise projected off a view a teammate's piece was
  not in yet — it spawned and locked inside the round trip — meets the sequences that
  lock left on its landing and its footing, is rejected whole, and is made again on the
  refetched board, instead of taking the stack from under the piece (guide §4.4).
- **Pipelines its move batches** (guide §4.3): `--publish` picks the discipline — the
  same two settings as the human client's MOVE PUBLISHING switch. `pessimistic` awaits
  every commit ack (the classic one-round-trip-per-batch path). `optimistic` (the
  default) sends a batch and makes the next move at once: a cell an un-acked batch
  already wrote carries the sequence that write is *predicted* to get on a shared board
  (full CAS protection at the price of a repair on a wrong guess), and no expectation on
  its own competitive board, where nobody else writes its cells. A lost pipelined batch
  drains the acks, refetches the committed board in one multi-subject direct get, vacates
  the strays the poisoned batches left, flashes, and re-plans; the spawn, the lock-in and
  every gated transform settle the pipeline first so their expectations are exact
  (`pipeline.go`).
- **Strategy** is the El-Tetris one-ply Dellacherie heuristic (landing height, eroded cells,
  row/column transitions, holes, cumulative wells) with beam-pruned lookahead over the
  game's revealed piece preview — the same evaluator the in-repo reference agent uses.
  Difficulty tunes think/move pacing, a blunder model, and lookahead depth. It plays under
  the name `golang-mk1-<instance>-<difficulty>`.

## Fair visibility

It decides only on what a human sees: its own committed board and (for lookahead) the
pieces the game actually reveals (`GameMeta.next_count`, 0–6). It reads the meta seed only
to generate its OWN piece sequence, which every peer must do. No board state beyond the
revealed preview is ever consulted. The horizon is the game's, not the agent's:
`--difficulty` only trims it (easy 0, medium 1, hard the whole preview) and can never
reach past it — a `next_count: 0` game gets one-piece planning at every level, and a meta
without the field counts as 0. `revealedPieces` (`planner.go`) is the single place the
planner's lookahead comes from, and `preview_test.go` checks every difficulty against
every preview size so no tuning can quietly plan on pieces its opponents can't see.

## Build & run

```sh
# build (a normal Go module — NOT part of the main repo's `go build ./...`)
go build -o golang-mk1 .

# resident: waits for invitations (any mode)
./golang-mk1 --server nats://localhost:4222

# ...or connect like the nats CLI: a named NATS context, or (bare) the selected one
./golang-mk1 --context my-context
./golang-mk1

# also auto-join open agent-allowed games; pick a strength
./golang-mk1 --auto-join --difficulty hard

# one game only / a specific game
./golang-mk1 --once
./golang-mk1 --join <gameID>

# host a game (agent seats open by default), play it, exit
./golang-mk1 --create --players 2 --once
./golang-mk1 --create --mode cooperative --players 2 --once
./golang-mk1 --create --mode cooperative --players 1 --once  # solo: one seat, played for the high score
./golang-mk1 --create --mode teams --players 2 --once     # 2v2 (--players is per team, --max-agents too)
./golang-mk1 --create --mode cooperative --pause-alone   # host a co-op game; alone in it, wait for company
./golang-mk1 --create --game-name friday-night --once    # host a NAMED game: JETRIS_GAME_friday-night

# offline conformance checks (RNG + split-deal parity with the game, planner sanity)
./golang-mk1 --selftest
```

Flags: `--server` (overrides `--context`; `--user`/`--password` go with it), `--context`
(a NATS context; default: the selected one), `--name` (version stem, default
`golang-mk1`), `--difficulty` (`easy`/`medium`/`hard`), `--join`, `--create` (with
`--mode`, `--players`, `--max-agents` — the agent seats, per team in a teams game —
`--pause-alone` — the listing's `agents_pause_alone`: an agent left as the game's only
player waits for someone to join instead of playing on — `--next`, `--holes` — holes per garbage row, 0-4,
written to the meta as `garbage_holes` — `--random-holes`, each garbage row drawing
its own columns, `random_garbage_holes` — `--guideline-garbage`, the
modern attack table (0/1/2/4 for plain clears, the T-spin rows, the Back-to-Back
and perfect-clear bonuses), `guideline_garbage` — `--hold`, the hold queue,
`hold`, which the agent itself never uses but the humans in its game may —
`--survival`, the rising floor of a cooperative game, `survival`: `too_easy`,
`super_easy`, `very_easy`, `easy`, `normal` or `hard` — garbage rows rise from
the bottom of the crew's board on a clock that quickens with the level until the
crew tops out, the time survived the result (no
line goal with it, at least one hole per row; the agent runs the floor's clock and
applies its rows like any peer, guide §4.4) —
`--split-pieces`, the teams-mode piece split, `split_pieces`: the seven types
dealt out between the teammates, each seat playing only its own ration (a teams
game of two or more per team; ignored elsewhere) — `--bag`, the piece
randomizer, `bag`: `double` for the double bag (two of each type per bag of
fourteen) or `none` for no bag at all (every piece an independent draw), the
7-bag when unset — and
`--guideline`, the GUI wizard's Modern preset in one flag: next 6, hold, the
7-bag, 1 hole per garbage row, the modern attack table, overriding the
individual rule flags — and `--game-name`, what to call the game: the name
becomes the game's ID, so the lobby lists it by name and its stream is
`JETRIS_GAME_<name>` rather than one named after a UUID; letters, digits, `-`
and `_`, at most 24 of them, anything else in the name becoming a dash, and the
create fails if another game already holds it),
`--publish` (`pessimistic`/`optimistic` — how move batches are committed, default
`optimistic`), `--soft-drop` (never hard-drop: the piece soft-drops a row per move step
to its landing, then locks), `--auto-join`, `--wait`, `--once`, `--selftest`.

To watch it play, start a local server (`nats-server -js`, or the GUI's LAN mode), run the
GUI and create a game with agents allowed — or let one instance host for another:

```sh
./golang-mk1 --create --players 2 --once &
./golang-mk1 --auto-join --once
```

## Reading order

- `pieces.go` — tetromino geometry.
- `rng.go` — the piece sequence (`math/rand/v2`'s PCG + 7-bag), the double bag and no-bag kinds a game's
  meta `bag` may ask for, and the teams-mode piece split it deals when the meta
  says `split_pieces` (all bit-exact with the game).
- `engine.go` — the settled-board model (collision, drop, completed rows, collapse).
- `planner.go` — the Dellacherie evaluator, placement enumeration, lookahead, blunder model.
- `difficulty.go` — the per-difficulty knobs.
- `types.go` — wire payloads and the CAS-safe lobby/meta read-modify-write helpers.
- `agent.go` — the lobby: presence, watching, select/join/ready/countdown, CAS publishing.
- `game.go` — one game: the engine, consumers, garbage, line clears, outcome, archive.
- `scoring.go` — the modern scoring and attack tables (a port of the GUI's
  `internal/game/scoring.go`): every lock scored like the GUI scores it, so the
  totals this agent announces fold into the same scoreboards.
- `pipeline.go` — the batch pipeline: the `--publish` disciplines (pessimistic/optimistic),
  settle barriers, and the lost-batch repair.
- `shared.go` — shared boards: the coop/teams board consumer, merge-retry clears,
  deferred spawns, cascading garbage lifts, team verdicts.
- `main.go` — flags, signals, the selftest.

Every protocol interaction cites the section of the agent guide it implements.
