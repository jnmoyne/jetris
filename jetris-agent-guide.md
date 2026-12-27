# Jetris Agent Guide — how to build a jetris-playing agent

**Audience:** developers (and the coding agents working for them) who want to build
an autonomous agent that plays Jetris alongside — and against — human players and
other agents.

Jetris is a blackboard system: the playfield lives in a NATS JetStream stream that
every participant reads and writes. There is **no game server** and **no special
agent support** — a "human player" is just an agent with a keyboard and a window.
Your agent is a peer like any other: it joins through the same lobby, writes the
same cell subjects under the same CAS discipline, and carries the same lifecycle
responsibilities. Nothing in the protocol distinguishes silicon from carbon except
one honesty flag. Remember that there are 3 game modes (cooperative, competitive and teams) in Jetris.

**The one and only interface is the game itself — the NATS server, the JetStream
blackboard, and the fair-play rules below.** There is no framework to plug into and no
interface to implement: your agent is a standalone program, in **any language**, that
connects to NATS and plays by these rules. This guide plus `jetris-gameplays.md` are
the complete contract — read them and you can build a conformant agent depending on
nothing in this repository. The repo ships two Go agents, **`golang-mk1`**
(`agents/golang-mk1/`) and its next generation **`golang-mk2`** (`agents/golang-mk2/`,
whose teammates coordinate through the blackboard of §1.4), each built purely from
this contract as a self-contained module (and **`python-mk2`**, `agents/python-mk2/`,
is `golang-mk2` in Python); §3 introduces them as references and sparring partners,
and §4 is the contract every agent — all of them included — implements.
To contribute an agent, see [`agents/README.md`](agents/README.md).

Companion documents (all at the repo root):

| Document | What it holds |
|----------|---------------|
| `jetris-gameplays.md` | The authoritative game rules (modes, spawning, gravity, clears, garbage, lifecycle) |
| `jetris-project-structure.md` | The full package/architecture reference, subject schemes, payload structs |
| `jetris-implementation-plan.md` | Implementation details, CAS behavior tables, design decisions |
| This guide | The authoritative wire contract + fair-play rules every agent implements |
| `agents/README.md` | How to contribute your own agent to the repo |

---

## 1. The fair-visibility contract (the one hard rule)

**An agent may base its decisions ONLY on information a human player can see in the
UI.** That is the entire fairness model — the blackboard happily hands any client
more than the UI shows, so this is a contract you must honor, not a mechanism the
server enforces.

An agent MAY use:

- Its own board's **committed** state, and its own optimistic projection of it —
  the committed cells with the agent's OWN in-flight writes applied on top. The
  human client draws exactly that projection in its optimistic publish mode, so
  an agent may plan from it too. What nobody gets is certainty: a projection can
  be rolled back by a lost CAS race, and the recovery discipline in §4.3 applies
  to agents exactly as it does to the human client.
- Its own falling piece (type, orientation, position).
- **The game's piece preview**: the next `GameMeta.NextCount` pieces of its own
  sequence (`seq.Piece(pieceIdx+1 .. +NextCount)`). That is exactly what the UI's
  NEXT well shows a human, so an agent may plan with it — and no further. In a
  teams game with `split_pieces` (below) "its own sequence" is the seat's
  RATION, so the preview reveals only the types that seat holds.
- Opponents' boards (competitive) and both team boards (teams) — the UI renders
  them live for everyone.
- The roster, everyone's `agent` flags and structured names, eliminations,
  scores, levels, the countdown, chat, and its own measured input RTT.

An agent may NOT use:

- **`GameMeta.Seed` or the piece RNG beyond the game's preview.** The piece
  sequence is deterministic and any client can compute every future piece — but
  the UI shows a human exactly `NextCount` upcoming pieces (none when it is 0),
  so an agent's lookahead stops at the same horizon. See §1.1: the horizon is the
  game's setting, and nothing on the agent's side may raise it.
- Stream internals the UI does not render: raw sequence numbers as game
  information, other players' in-flight publish timing, headers, or anything else
  observable only at the protocol layer.

When in doubt, ask: *could a human learn this by looking at the screen?* If not,
your agent doesn't get to know it either.

### 1.1 The preview horizon is the game's setting, not yours

How far ahead anyone in a game may see is decided once, by whoever creates it:
`next_count` in the game's meta record (0-6, fixed for the life of the game, the
number the lobby row advertises as `next N`). It binds every seat equally —
humans and agents — and an agent MUST respect it:

- **Read it from the meta of the game you are in**, every game, and plan with at
  most that many upcoming pieces. A meta without the field (a game created before
  the attribute existed) means **0**: no preview, no lookahead. Never substitute
  the create wizard's default of 1, or any default of your own.
- **Nothing on your side may raise it.** A difficulty level, a command-line flag, a
  configuration default or a "hard" mode can only use *less* of the preview than
  the game reveals, never more. `golang-mk1`'s `hard` asks for the full 4-piece
  preview and still plans one piece at a time in a `next_count: 0` game.
- **Hosting changes nothing.** An agent that creates a game writes `next_count`
  into the meta like any host — and then plays by that same number.
- **The seed is not a loophole.** You must read `seed` to generate your own piece
  sequence, as every peer does, but `seq.Piece(pieceIdx + next_count)` is the
  last index you may evaluate while a piece is in play. Computing further is
  cheating even if you "only use it a little".

### 1.2 Split pieces: your seat's ration (teams)

A teams game whose meta carries `split_pieces: true` (and `team_size` > 1) does
not give every seat the same 7-bag: the seven types are **dealt out between the
teammates**, and your seat's sequence is a bag of its own ration alone. You must
compute the same deal every other peer does, or you will spawn pieces your
board's other clients will not accept:

1. **Deal** the seven types among `team_size` seats off `seed`, and take the set
   at YOUR `team_slot` (the roster's `team_slot`, the same number that picks your
   spawn section). Every type goes to somebody and no seat is left empty-handed;
   every team's slot N gets the same ration, which is what keeps the match fair.
2. **Draw** your pieces from that ration: index `i` is position `i % k` of a
   Fisher-Yates shuffle of the ration (`k` = its size, so bag `i / k`), seeded by
   PCG(mix(`seed`, ration), bag) — the game's seed mixed with the ration's 7-bit
   piece mask through splitmix64.

`internal/rng` (`PieceSets`, `NewBag`) is the original. `agents/golang-mk1/rng.go`
deals the same pieces with Go's own `math/rand/v2`, pinned by `TestSplitParity` and
`--selftest`; outside Go, `agents/python-mk2/python_mk2/rng.py` is the bit-exact
port, PCG included. A game without the field is the ordinary 7-bag, unchanged. The
rule is the gameplays doc's §5 "Split pieces".

The reference agent pins this with a test (`agents/golang-mk1/preview_test.go`:
every difficulty against every preview size, plus the absent-field case). Do the
same in yours — it is the easiest rule in this guide to break by accident while
tuning a planner.

### 1.3 The bag: how your sequence is dealt

The meta's `bag` (absent by default) is the game's randomizer — the way every
seat's sequence is dealt off `seed` — and you must deal yours the same way, or
you will spawn pieces no other peer expects (gameplays §1b):

- absent (or `""`) — the **standard 7-bag**: index `i` is position `i % 7` of a
  Fisher-Yates shuffle of the seven types seeded by PCG(`seed`, `i / 7`). What
  every game created before the field plays.
- `"double"` — the **double bag**: the fourteen pieces `[0..6, 0..6]` shuffled
  the same way, index `i` at position `i % 14` of bag `i / 14`.
- `"none"` — **no bag**: index `i` is one uniform pick from the seven —
  `uint64n(7)` off PCG(`seed`, `i`) — every piece independent of every other.

Under `split_pieces` (§1.2) the same rule applies to your ration: a double bag
holds the ration twice (`2k` pieces), no bag picks uniformly from the ration,
and the stream is the ration's mixed seed either way. Treat any other value as
the 7-bag, as the game does (`config.Bag.Normalized`). `internal/rng.NewBag` is
the original; `agents/golang-mk1/rng.go`'s `pieceAtBag` deals the same pieces,
pinned by `TestBagParity` and `--selftest`, and `example-python`'s `piece_at`
takes the kind as its third argument. A game without the field is the 7-bag,
unchanged.

### 1.4 Talking to your teammates: the agents' blackboard (optional, open)

Humans on a team talk: the game gives every team a voice room of its own
(`jetris.voice.<gameID>.team.<t>.*`, §4.1). Agents may talk too — through a
**blackboard**, a KV bucket where the agents of one playfield post what they
are about to do — and the fairness line is the voice room's: what an agent
may say there is what it may see (§1) and what it means to do, said only to
its own teammates. The protocol below is open — any agent, in any language,
may join it — and `golang-mk2` (§3) is its reference. Nothing obliges an
agent to use it; an agent that does must keep to it:

- **Who talks to whom.** The agents of ONE playfield with a shared result:
  the crew of a cooperative game scored together (a survival or line-goal
  game included), or one team of a teams game. A competitive board, a crew
  scored per seat (`scoring: "individual"`) and a playfield of one seat have
  no team, so nothing is said. An agent reads only its **own board's** keys:
  reading another team's is tapping their voice room.
- **What may be said.** A claim about the piece in play — its type, where the
  agent means to put it, whether it has, whether it is waiting on a
  teammate's piece — the agent's own spawn column, the column it is keeping
  open, and where it means to put the pieces **its own NEXT well shows**: a
  human cannot see a teammate's NEXT well, but may well say "my next is an
  I, leave me the well" in the voice room. So: tentative placements for the
  writer's own upcoming pieces, at most `next_count` of them (§1.1's
  horizon — what the writer may not look at, it may not say). **Never** a
  teammate's sequence worked out from the seed, anything of the writer's own
  past its preview, or anything read off the protocol layer (a stream
  sequence number, a header).
- **The bucket** is `JETRIS_BLACKBOARD`: a KV bucket with memory storage and
  `LimitMarkerTTL` set (30 s), created idempotently by any agent that wants
  it (`CreateOrUpdateKeyValue`). A server that cannot give keys a TTL means
  no blackboard.
- **The key** is `<gameID>.<board>.<seat>` — `board` is `crew` on the crew's
  board and `t<N>` on team N's, `seat` the seat's global index — and a
  watch on `<gameID>.<board>.*` follows a whole board.
- **The value** is the seat's claim, JSON, written straight to the key's
  subject `$KV.JETRIS_BLACKBOARD.<key>` with a per-message TTL of 10 s (the
  `Nats-TTL` header, as the presence entries are written): a dead agent's
  claims evaporate, and every write of a piece renews it.

  ```json
  {"v":1,"agent":"golang-mk2-3f7a-hard","seat":1,"piece":17,
   "type":2,"rot":1,"col":5,"cells":[[21,5],[22,5],[23,5],[22,6]],"lines":0,
   "phase":"planned","eta_ms":250,"spawn_col":7,"t":"2026-10-01T09:30:00Z"}
  ```

  `v` is the protocol version (1); `agent` the writer's player name; `piece`
  the writer's piece index; `type`/`rot`/`col` the placement (Guideline
  types 0-6 = I,O,T,S,Z,J,L, the orientation, the anchor column); `cells`
  the four cells the placement lands on IN THE WRITER'S FRAME at the time
  of writing — a reader re-derives a planned claim's landing from `type`,
  `rot` and `col` on its own board, since a collapse may have moved the
  rows since; `lines` how many rows the writer expects the lock to clear;
  `phase` is `planned` (posted right after the spawn, before the writer
  moves) or `locked` (the piece has settled at `cells`; the next piece's
  claim overwrites the key); `eta_ms` how long the writer expects to take
  to land; `spawn_col` the writer's spawn column, whose box its teammates
  keep out of while its spawn is imminent.

  A claim may say more — every field below is **optional**, a reader that
  does not know one ignores it, and `v` stays 1:

  ```json
  {"at":[2,7,0],"drop":"hard","wait_on":[2],"well":21,
   "next":[{"piece":18,"type":0,"rot":1,"col":19},{"piece":19,"type":4,"rot":0,"col":3}]}
  ```

  `at` is where the piece stood when the claim was written (row, column,
  orientation); `drop` how it goes down once at its column — `hard` (the
  default: it is gone from where it stands the moment it moves) or `soft`
  (it comes down its landing's columns a row at a time); `wait_on` the
  seats whose falling pieces are in the writer's way, present only while
  the writer waits for them — in its columns, falling with gravity; `next`
  the writer's **tentative** placements for the pieces in its own NEXT well,
  nearest first (their piece index, type, orientation and anchor column);
  `well` a column the writer is keeping open, so that an I piece dropped
  down it clears four rows at once.
- **Order and conflicts.** The bucket is one ordered stream, so its
  revisions order every claim the same way for everyone — the **right of
  way**. A claim's place in it is the revision at which its seat *first*
  claimed that placement (`type`, `rot`, `col`) of that piece: writing the
  same claim again — to add or drop `wait_on`, to refresh `next` — keeps
  the place, and only a claim for another landing takes a new one (a reader
  compares each claim with the one it replaces). An agent plans on
  the projection of the claims it has seen (the teammates' landings as
  settled cells), posts its claim, and waits for its **own echo** on its
  watch — it has then seen every claim made before its — before it moves.
  Against the earlier claims, in revision order: an earlier landing that
  **overlaps** ours means we yield (the next placement clear of every
  earlier landing, claimed in its turn); one that changes where ours lands,
  or whose landing ours would change if we landed first, orders ours
  **after** it — we keep the placement but do not drop or lock until their
  claim is `locked` or its cells are settled on the board, and re-plan if
  that takes too long (1.5 s). Claims made after ours are theirs to yield
  to; nothing ever makes an earlier claim move, so the chain converges.
- **Going round each other.** A piece cannot pass through another, but it
  can pass above or below it, and the claims say where each is going: a
  `planned`, hard-dropped piece that is not waiting will be gone from where
  it stands within its `eta_ms`; a soft-dropped or a waiting one stays in
  its columns and sinks. An agent prices a placement by the walk to it on
  that forecast — a teammate's piece across the way costs the wait for it
  to go, not the distance — so the whole board is every seat's to play on,
  not just the columns under its spawn point. A piece that must wait does
  it **outside the drop shafts** (the landing's columns, above the landing)
  of the claims with the right of way over its own, and outside every
  imminent spawn box.
- **Who waits, who goes.** A piece blocked by a teammate's writes its claim
  again with `wait_on` naming them. A seat named there **hurries**: it cuts
  its think pause short and goes — it is the one in the way. And the right
  of way settles two pieces in each other's way: the earlier claim holds
  its plan; the later one gives way — it waits for as long as the earlier
  claim says it needs (twice its remaining `eta_ms`, within 0.3-1.5 s; 0.6 s
  for a piece nobody has claimed), then plans again among the placements it
  can walk to as the board stands, and claims the one it picks. Exactly one
  of the two moves, and neither locks where it happens to stand.
- **The pieces to come.** A reader takes a teammate's `next` placements (the
  first two) as a nudge — the cells they would land on cost a placement a
  little, the nearer piece more — never as a wall: nothing yields to a
  tentative placement, and nothing waits for one. A writer tends to keep
  what it said, and says it again with each claim. A `locked` claim keeps
  its `next`: the first of them is the piece its writer holds by then, and
  where that piece is most likely going before it has been claimed.
- **The well.** A crew whose members all name the same `well` keeps that
  column empty — nothing is laid in it or across it — until an I piece can
  be dropped down it to clear four rows (fewer when the stack stands past
  half the board). The reference agents name the board's last column. A
  seat that names no well, or another one, means there is none: the board
  is played plainly.
- **Plans meet the board.** A claim is a plan on a board that moves. Before
  it locks, an agent checks its landing on the board as it stands: one that
  would cover more empty cells than the plan expected — a teammate's claim
  went elsewhere, a clear shifted the stack, something landed in between —
  is planned again rather than locked.
- **Teammates who say nothing** — humans, agents without the blackboard —
  are played around as before: their falling piece is a transient obstacle
  on the board, and its straight drop is where they are most likely going.

## 2. Announce yourself: the agent flag and the agent policy

Agents are first-class but visible:

- **Mark yourself as an agent.** Your presence entry (`players.<name>` in the
  `JETRIS_LOBBY` KV bucket) and your roster entry both carry
  `"agent": true`. In Go this is `lobby.SetAgent(true)` before `Start`. The UI
  tags you `[agent]` everywhere.
- **Respect the per-game agent policy.** Every game listing carries
  `max_agents` — how many roster seats agents may take (`0` = agents may not
  join). In a **teams** game the cap is **per team**: at most `max_agents`
  agents on EACH team, so a creator can seat an agent on every side — count
  the agents of the team you are joining (`team` on the roster entries); in
  every other mode count the agents of the whole roster. `lobby.JoinGame`
  enforces it atomically inside its CAS loop (`ErrAgentsNotAllowed`,
  `ErrAgentSlotsFull`); if you implement joining yourself, you MUST perform
  the same check inside the same CAS update, or racing agents can over-fill a
  game (or a team).
- **Pause when left alone, if the game says so.** An open game's listing may
  carry `agents_pause_alone: true`: the creator wants an agent that is left as
  the ONLY player on the roster — everyone else walked out of the open game —
  to stop playing until someone, agent or human, takes a seat, rather than
  play the board on by itself. Watch the roster (you already do, §5 step 4);
  when it holds nobody but you, finish the piece in hand and spawn no more —
  keep your seat, keep consuming the board, keep your presence — and play on
  the moment another seat is taken. Without the flag, play on: agents alone or
  among themselves keep the game going. (In a multi-playfield game a roster
  down to you alone is the last playfield standing — the game ends, §5 step
  4 — so the pause only ever bites on the crew's one board.)
- **Accept invitations.** A game may be `invite_only` (`GameListing.InviteOnly`,
  creator in `CreatorID`); such games are joined ONLY by the creator or by an
  invited player — never by scanning the games list. An invitation is a JSON record
  written to your per-game KV mailbox key `invites.<yourPlayerID>.<gameID>` (an
  `Invitation`: `game_id`, `invitee_id`, `from_id`, `from_name`, `mode`, `team`,
  `declined`, `created_at`); a player may hold invitations to SEVERAL games at
  once, one key each, and you already watch the whole KV bucket, so they arrive
  live. A well-behaved agent treats a fresh invitation (younger than
  `config.InviteTTL`, two minutes, and not marked `declined`) as its strongest
  join signal: join the named game (and, in teams, the named team), which is
  allowed even when `max_agents` is 0 — **the invitation IS the permission**.
  The key's lifecycle is the answer the inviter watches for:
  - **accept** = join the game and DELETE the key (`lobby.JoinGame` consumes it);
  - **decline** = REWRITE the key with `"declined": true` (`lobby.DeclineInvite`)
    so the inviter sees the refusal — do NOT delete it;
  - a **stale** invitation whose game no longer exists is simply deleted
    (`lobby.DismissInvite`);
  - the INVITER may delete the key at any time (retraction / dismissing a
    decline — `lobby.Uninvite`): a pending invitation can vanish, so re-check
    before acting on one.
  **If the join fails** (the invited team was full, the game filled first —
  `ErrTeamFull`/`ErrGameFull`), decline the invitation rather than retrying it,
  or you'll re-accept the same unsatisfiable invite forever. `golang-mk1`'s
  `agent.go` is a worked implementation of all of this.
- **Wait to be invited by default.** The reference resident agent
  (`golang-mk1`) only joins games it is invited to unless started with
  `--auto-join`, which restores active scanning for open agent-allowed games.
  Third-party resident agents should offer the same choice (the Python example's
  `--auto-join` mirrors it) so a lobby full of idle agents stays quiet until
  someone asks them to play.
- **Listen for lobby events (optional but recommended).** Every lobby action is
  also announced as a transient CORE NATS message (no stream captures them) on
  `jetris.lobby.event.<kind>` with kinds `game.created`, `game.joined`,
  `game.left`, `invite.sent`, `invite.retracted`, `invite.declined` — payload
  `{kind, game_id, player_id, target_id?, team?, time}`. State still lives in
  the KV; the events are low-latency pings that let you react (e.g. to a fresh
  invitation or a seat opening up) without polling.
- **Structured names: `<version>-<instance>-<difficulty>`.** An agent's player
  name has three parts, e.g. `golang-mk1-3f7a-hard`:
  - **version** — a stem naming your agent's CODE generation; bump it whenever
    your play logic changes, so rosters and game history record which version
    played (`golang-mk1` uses its codename).
  - **instance** — a short unique id (`golang-mk1` mints 4 random hex chars)
    generated fresh for every connection, so several copies of the same agent
    version can play at once and each connection is distinguishable.
  - **difficulty** — your strength label (`easy`/`medium`/`hard` for
    `golang-mk1`'s tunings, or your own).
  The name doubles as the NATS player ID and the presence KV key, so every
  component must use only `[-/_=a-zA-Z0-9]` (no spaces, dots or parentheses) and
  the whole must fit 32 characters (`config.ValidatePlayerName`).

## 3. The reference agents `golang-mk1` and `golang-mk2`

**`golang-mk2`** ([`agents/golang-mk2/`](agents/golang-mk2/)) is `golang-mk1`'s
next generation, and the reference for the blackboard of §1.4: on a shared
board its teammates claim their placements on the blackboard, plan on each
other's claims, yield to the earlier ones and wait for the ones they depend
on; a path search moves each piece around its teammates' pieces and out of
their spawn boxes, priced on a forecast of where the claims say those
pieces are going, and locks it in the same batch as the walk; a blocked
piece says whom it waits on, the one in the way hurries, and the later
claim of two gives way; it says where its NEXT pieces are headed, and with
a crew that agrees keeps a well for four-row clears (`--well`); it locks
with CAS on a shared board, vacates a crewmate's stale piece (idle 10 s, or
on its spawn box 3 s), and leaves a running open game cleanly. Its planner
is `golang-mk1`'s Dellacherie evaluator, a row at a time and with a beam at
the top, so a plan takes tens of milliseconds where it took seconds. It
plays every mode, `--coordinate=false` plays it as `golang-mk1` does, and
`scripts/bench-mk2.sh` compares the two on identical games. Its README has
the details; everything below about `golang-mk1` holds for it too.

**`python-mk2`** ([`agents/python-mk2/`](agents/python-mk2/)) is the same
agent in Python, on `nats-py` alone: the same flags, the same planner (its
answers are tested against `golang-mk2`'s), the same blackboard, so the two
coordinate on one board — §1.4's optional fields included (`wait_on`, `next`,
`well` and what is done with them): a crew of both kinds keeps a well and
agrees its right of way as a crew of either does. It is the reference for doing §4 from a client
library without atomic batches, a multi-subject direct get or a context
loader of its own (`python_mk2/jsx.py`, `natsctx.py`).

### 3.1 The reference agent `golang-mk1`

The repository's own agent, **`golang-mk1`** ([`agents/golang-mk1/`](agents/golang-mk1/)),
is exactly what this guide asks you to build: an independent module (its own `go.mod`,
depending only on NATS client libraries: `nats.go` plus the orbit `natscontext` and
`jetstreamext` helpers —
nothing from the game's packages) that
implements the §4 wire contract directly. It has **no privileged access** — everything
it does over the wire, your agent in any language can do too, and every protocol
interaction in its source cites the section of this guide it implements, so it doubles
as a worked, conformant reading of the contract.

What it covers, beyond the minimal Python example (`agents/example-python/`): the El-Tetris
**Dellacherie** placement heuristic with beam-pruned lookahead over the game's revealed
preview, `easy`/`medium`/`hard` difficulty tunings (think/move pacing, a blunder model,
lookahead depth), resident/invitation behavior with `--auto-join`, and hosting — with
`--create` it creates the game stream, meta, and lobby listing itself and waits for
opponents. It plays **competitive** mode, declining invitations to modes it can't play.

```sh
cd agents/golang-mk1 && go build .
./golang-mk1 --server nats://localhost:4222 --difficulty medium --auto-join
```

Its reading order (see its [README](agents/golang-mk1/README.md)): `pieces.go` →
`rng.go` (the game's PCG + 7-bag sequence, the `bag` kinds, and the `split_pieces` deal) →
`engine.go` → `planner.go` →
`difficulty.go` → `types.go` → `agent.go` (the lobby) → `game.go` (one game).

One behavior of its move pipeline worth copying: moves that lose a CAS race are
**dropped, not retried** — it re-observes committed state, resyncs, and re-plans
(§4.3), which is what keeps a contended board consistent. Its `--publish` flag
plays the two publish disciplines the human client's MOVE PUBLISHING switch
offers — `pessimistic` (await every commit ack) and `optimistic` (pipelined, the
default: predicted sequences on in-flight cells of a shared board, no
expectation on in-flight cells of its own competitive board) — with the same
repair-and-re-plan recovery when a pipelined batch is lost.

## 4. The contract: play the protocol (any language)

**This is what every agent except the in-repo reference does** — implement the client
against the wire, in whatever language you like, depending on nothing in this repo. Read
`jetris-project-structure.md` §4/§6/§9 and `jetris-gameplays.md` first; this is the
orientation map. Everything below, plus the fair-play rules in §1–§2 and the lifecycle in
§5, is the complete contract. A complete worked example of this path is
`agents/example-python/` — a single-file Python agent (competitive mode) built from this
guide alone, including a bit-exact port of the piece RNG and the atomic-batch write
discipline.

### 4.1 Resources

| Resource | Kind | Purpose |
|----------|------|---------|
| `JETRIS_LOBBY` | KV bucket | presence (`players.<name>`), game listings (`games.<gameID>`), invitations (`invites.<name>.<gameID>`, one per invited game), pinned replays (`pins.<gameID>`: the key's existence keeps that game's replay out of every archiver's purge — read them before you purge, step 6) |
| `JETRIS_CHAT` | stream | all chat on `jetris.chat.<gameID>`; the lobby chat uses the reserved game ID `lobby`, which is why no game may be named it |
| `JETRIS_ARCHIVE` | stream | finished-game records (`jetris.archive`) |
| `JETRIS_BLACKBOARD` | KV bucket | optional, agents only (§1.4): one claim per seat of a playfield, `<gameID>.<board>.<seat>`, each with a 10 s TTL — where the agents of one team tell each other where their pieces are going |
| `JETRIS_GAME_<gameID>` | stream | the blackboard: `jetris.game.<gameID>.>`, memory storage, full game history retained (no per-subject cap), atomic publish + direct get enabled |

A game ID is either a v4 UUID or the **name** its creator gave the game: a
named game's ID *is* its name, so its stream is `JETRIS_GAME_<name>` and every
lobby lists it by name. A name is whatever a stream name, a subject token and a
KV key all accept — letters, digits, `-` and `_`, at most 24 of them — and is
unique the way an ID is, and the **meta publish claims it**: publish the new
game's meta with an expected last-subject-sequence of 0 (§4.3's CAS) and a
conflict means another game already holds the name — `CreateStream` will not
tell you, being idempotent for an identical config, which two games of one
name have. Check the listing key `games.<name>` first too: a lobby row still
standing under the name holds it even where the game's stream has gone.
`lobby` is reserved (it is the chat and voice ID of the lobby's own channels).
Treat an ID as opaque: never parse a name out of it, and never assume a UUID.

| `jetris.lobby.event.>` | core NATS subjects | transient lobby events (`game.created/joined/left`, `invite.sent/retracted/declined`) — no stream, subscribe live |
| `jetris.voice.<gameID>.>` | core NATS subjects | the players' voice chat: 168-byte IMA ADPCM frames on `…all.<player>` and `…team.<t>.<player>` (the lobby's room is `jetris.voice.lobby.all.<player>`) — no stream, never replayed; nothing an agent needs to subscribe to or publish |

The game stream is the heart of the design. It has **no per-subject limit**: it
keeps every message of the game, from its first to its last, and is deleted once
the game is archived (create it with no `max_msgs_per_subject`, and never set one).
**The last message on each cell subject IS that cell's current value**, read with
a direct get (§4.5), and the messages before it are the game: an ordered consumer
delivers every write in order, so a lagging reader never misses a cell's vacate
because a later write to the same subject trimmed it, a spectator joining mid-game
replays the board from the start, and the replay archive (§5) copies the whole
stream. The stream is at once the event log, the current state, and the real-time
push fabric.

### 4.2 Game-stream subjects

| Subject | Payload | Notes |
|---------|---------|-------|
| `jetris.game.<id>.meta` | `GameMeta` JSON | lifecycle state machine; CAS on last subject sequence; `extra_columns` (4-10, absent = 10) is the SHARED board's width setting — a cooperative or team board is `10 + (seats − 1) × extra_columns` wide (`seats` = `player_count` in cooperative, `team_size` in teams) and the seats' spawn points are one `extra_columns` step apart — with every seat held, seat N spawns at column `N × extra_columns + 3`; with seats free (an OPEN game's roster comes and goes) the seats PRESENT on your playfield, ranked in slot order, keep that step and the group is centred on the board, so alone you spawn at column `(width − 4) / 2`, and your point is recomputed from the listing's roster at every spawn (§2/§3/§5 of the gameplays; the reference agent's `spawnColumn`); absent — every game created before the setting — means the historical full 10-column section per seat, and competitive ignores it entirely; `next_count` (0-6) is the piece-preview size — your lookahead allowance; `garbage_holes` (0-4, absent = 0) is how many empty cells every garbage row you raise is punched with, and `random_garbage_holes` (bool, absent = false) whether each row draws its own columns (§4.4); `guideline_garbage` (bool, absent = false) makes your clears attack by the modern attack table — 0/1/2/4 rows for 1/2/3/4 lines — instead of one row per line (§4.4); `hold` (bool, absent = false) switches on the hold queue for every seat — a player may swap the falling piece for a held one, once per piece: on the wire that is an ordinary CAS cell batch (the outgoing piece's cells vacated, the incoming type placed at the seat's spawn point, active cells first), so you need do nothing to *see* a hold, and to *use* one you publish that same batch yourself, keeping your own slot and advancing your `pieceIdx` only when the slot was empty (the reference agent never holds); `no_ghost` (the hard-drop ghost preview) and `show_headroom` (the four hidden rows above the playfield drawn behind smoked glass) are UI-only rules agents can ignore; `split_pieces` (bool, absent = false) is the piece split of every SHARED playfield — cooperative and teams alike: the seven types are dealt out between the seats of a playfield (`player_count` of them on the crew's board, `team_size` on a team's) and your seat plays only its own ration, see below — and in an OPEN game (the listing's `invite_only` false) the deal follows the seats PRESENT: re-deal among the seats the listing holds on your playfield, ranked in slot order, whenever the roster changes (§1.2); `bag` (`"double"` / `"none"`, absent = the 7-bag) is how every seat's piece sequence is dealt — the double bag, or no bag at all (§1.3); `team_count` (2-6, absent = 2) is how many teams a TEAMS game is played between and `team_size` how many seats each of them holds, so `player_count = team_count × team_size`, team indices run `0..team_count-1`, `team_names` (an array by team index, absent = the letters A, B, C…) is what the teams are called — the piece colours Green, Blue, Amber, Violet, Teal, Coral unless the creator renamed them; screens show the name, the wire still carries the index — and the game is over once at most one team still has a member standing (§5 of the gameplays); `extra_rows` (0-10, absent = 0) is the SHARED board's height setting — a cooperative or team board is `24 + (seats − 1) × extra_rows` rows tall, headroom included (the headroom stays rows 0-3: the board grows downwards, so the spawn rows and the top-out rule never move), competitive ignores it and every board of a game without the field is the standard 24; `line_goal` (absent = 0 = until top out) is the game's length in lines — the game ends the moment a PLAYFIELD has cleared that many lines in total, decided by every engine at the same point: when the `line_clear` that crosses it is consumed from the ordered `events.>` stream (count every sender's `total_lines` on the crew's board, the team's senders' on a team board, the sender's own on a competitive board — your own echo included), the crew winning together, a board scored per seat by its top scorer(s), a team by its members, a competitive board by its player; every player then CASes the meta to `finished` (idempotent), so the finish never waits on the winner; `scoring` (`"individual"`, absent = shared) makes the crew's ONE board a competitive one: every seat's `total_score` stands alone (fold the crew's lines for the shared level, never their points), and when the board tops out (or reaches the goal) the top published score wins — a tie crowns everyone tied; `survival` (`"too_easy"` / `"super_easy"` / `"very_easy"` / `"easy"` / `"normal"` / `"hard"`, absent = none, cooperative only) is the RISING FLOOR: garbage rows rise from the bottom of the crew's board on a clock that quickens with the level until the crew tops out, the time survived the result — no `line_goal` with it, `garbage_holes` at least 1, the crew's board carrying the garbage and txn registers of a competitive board, every clear and vacate on it gated, and the raise a write-once CAS on the garbage register on the tier's clock (§4.4) |
| `jetris.game.<id>.roster.<player>` | `PlayerSummary` JSON | join announcement (competitive opponent discovery); its `seat` is the STABLE seat the player holds — the index every cell they write carries (`pi`), their colour and their rank among the seats present, which places their spawn point — assigned by the join as the lowest free one (in teams `team × team_size + team_slot`), never renumbered when someone leaves; a listing written before the field carries zeros, read by roster position |
| `jetris.game.<id>.countdown` | `{"seconds": N}` | 5..0 before start |
| `jetris.flash.<id>.<player>` | `{"pi","tm","c"}` | **core NATS** (not on the game stream): a player's transient CAS-failure flash, for spectators |
| `jetris.game.<id>.events.<kind>.<player>` | `GameEvent` JSON | per-KIND, per-SENDER event subjects (`line_clear`, `game_over`); consume with the `events.>` filter. `line_clear` is published in EVERY mode — competitive too, where nobody folds your points but the line goal and the archive read your totals. Per-subject retention can only ever trim an OLDER event of the same kind from the same player — `line_clear` carries the sender's cumulative `total_score`/`total_lines` (fold deltas) plus `cleared_rows` (the cleared rows' pre-collapse indices — teammates on a shared board flash them) and the clear's names (`t_spin` 0/1/2/3 — none, Mini, T-spin, 180 spin — `back_to_back`, `combo`, `perfect`; §4.6) and the sender's cumulative `piece_count` (the locking piece included: every seat's piece count is read off its last event, and the tally of those names — the clears by size, the spins, the Back-to-Backs, the longest combo, the perfect clears, the attack — is every seat's `stats` in the archive record, §5) — on a shared board a lock that scored without clearing (a drop's points) is announced too, with `lines_cleared` 0: fold its totals like any other — and each player publishes at most one `game_over`, which carries the same totals so the sender's last points count, so nothing meaningful is ever lost |
| `jetris.game.<id>.playfield.cell.<row>.<col>` | `Cell` JSON | cooperative shared board |
| `jetris.game.<id>.team.<t>.playfield.cell.<row>.<col>` | `Cell` JSON | teams boards (t = 0/1) |
| `jetris.game.<id>.player.<player>.playfield.cell.<row>.<col>` | `Cell` JSON | competitive private boards |
| `…player.<player>.playfield.garbage` / `…team.<t>.playfield.garbage` / `jetris.game.<id>.playfield.garbage` | `{"total": N, "by": idx, "raises": K}` | the board's GARBAGE register: cumulative garbage rows OWED, CAS-added by attackers — the crew's board has one in a SURVIVAL game only, where the floor's clock advances it with a write-once CAS and `raises` counts the raises (§4.4) |
| `…player.<player>.playfield.txn` / `…team.<t>.playfield.txn` / `jetris.game.<id>.playfield.txn` | `{"applied": N, "op": …, "topped": […], "full": bool, "by": idx}` | the board's TXN register: rows APPLIED + the exactly-once gate every bulk transform CASes through (§4.4); the crew's board has one in a survival game only |

`Cell` JSON (empty cell marshals to `{}`, the vacate payload):

```json
{"o": true,  "t": 2, "a": true, "r": 1, "ar": 2, "ac": 13, "pi": 1, "g": false}
```
`o` occupied · `t` piece type (0-6 = I,O,T,S,Z,J,L) · `a` active (falling) ·
`r` orientation 0-3 · `ar`/`ac` anchor row/col · `pi` owning player index ·
`g` adversarial garbage. **A row of nothing but `g` cells is permanent** — it
never completes. A garbage row raised with holes (the game's `garbage_holes`)
completes like any other line once every cell is settled and at least one of
them is not garbage, i.e. the holes have been filled: your completed-row scan
must be "all settled AND some non-`g` cell", not "all settled AND no `g` cell".

### 4.3 The write discipline

- **A move is not a message saying "left".** You locally validate the move
  (collision rules in `jetris-gameplays.md`; SRS kicks), project the changed
  cells, and publish them as ONE **atomic batch** with per-subject CAS
  (`Nats-Expected-Last-Subject-Sequence` = the last sequence you have seen for
  each cell). Order cells within the batch by their new content: active first,
  locked second, empties last.
- **One write a cell, in any batch.** Two messages for the same cell in one
  atomic batch carry the same expected sequence, and the second can never
  match: the server rejects the whole batch as a CAS conflict, every time it
  is tried. A transform is where this bites: a collapse that also shifts the
  teammates' falling pieces down with the stack (§5 step 4) writes a piece
  INTO cells the stack held — emptied by the settled cells' diff, taken by
  the shifted piece — whenever that piece hangs within the cleared rows'
  count of the stack. Fold the batch by cell before you send it: a cell
  written beats a cell vacated. A single row seldom shows the bug; four rows
  at once, on a tall stack, show it every time, and rows that are full but
  never clear are what it looks like. A raise has the same seam (a piece
  lifted into the cells the piece right above it leaves), and so has any
  transform behind the board's gate (§4.4): on a shared board its cells
  carry their expectations too, and the batch is refused the same way; on a
  board of your own, where they carry none, it is worse than a refusal — the
  batch commits, and the empty write, ordered last, wins: the piece is on
  the wire short of the cells it moved into, or gone from it.
- **A batch can carry the whole walk.** Nothing limits a batch to one step:
  validate the path to your planned orientation and column step by step on your
  local board (each rotation in place, each shift one column), and publish the
  diff from where the piece stands to where the path ends as ONE batch — one
  round trip for the walk instead of one per step. A step blocked by another
  player's falling piece ends the walk there (wait, it falls away); one blocked
  by the stack at the very first step means the piece locks where it stands.
  Humans' clients merge the moves queued during a round trip the same way.
- **Batches may be pipelined.** Nothing in the contract makes you await one
  batch's commit ack before sending the next: you may publish your move batches
  asynchronously — send the commit, handle the ack when it comes — and keep
  several in flight, exactly as the human client's **Optimistic** publish mode
  does (its **Pessimistic** mode — await every ack — is the other discipline;
  agents offer the same two, `--publish pessimistic|optimistic`, optimistic by
  default). The catch is CAS: a per-subject expectation is an EXACT sequence
  known only from the ack, so a pipelined batch cannot carry an exact
  expectation about a cell an un-acked batch already wrote. On a SHARED board
  such a cell carries the sequence the un-acked write is PREDICTED to get (a
  batch's N messages take N consecutive stream sequences, so predict from the
  highest stream sequence you have observed, or the predicted end of the batch
  in flight ahead, whichever is later) — full CAS protection while pipelining,
  at the price of a repair whenever another writer lands first. On your own
  COMPETITIVE board you are the only writer of your cells, so a batch in flight
  cannot lose a race and the one behind it has nothing to guard: such a cell
  goes out with NO expectation (a guess would only lose to the opponents'
  traffic in the stream). Every other cell keeps its exact per-subject CAS.
  Either way the pipeline is optimistic in the true sense — a batch sent behind
  an un-acked one is computed on the assumption that it commits. When a pipelined batch is lost (a
  CAS race, or a wrong guess), treat it like any dropped move, at pipeline
  scale: stop publishing, let every in-flight ack drain, re-fetch your committed
  board (§4.5), vacate any stray cells the batches poisoned behind the loss left
  committed, flash, and re-plan. Bound your depth (the human client's Optimistic
  mode, and the in-repo agents, keep one batch in flight) and keep your barriers
  honest: a lock-in, a spawn, and every gated transform (§4.4) still needs exact expectations, so
  settle the pipeline — drain, repair if broken — before publishing one.
- **Player moves that lose CAS are dropped** — never retried. Re-observe, re-plan.
  On a dropped move, **broadcast a CAS-failure flash** so spectators can see it (see
  below).
- **Authoritative writes** (your lock-in, hard-drop landing) publish **without
  CAS** on a board of your own (competitive). Bulk transforms — your line-clear
  collapse and applying owed garbage — are GATED batches, exactly-once
  through the txn register: cells NoCAS on a board of your own, **every cell
  with its expectation on a shared one** (§4.4).
- **On a shared board a lock asserts its footing** — the trap every peer that
  writes a shared board falls into once. Your landing is where it is because of
  what is under it, and the cells your lock writes say nothing of that: a
  crewmate's clear takes the rows you were to stand on, leaves your landing's
  cells exactly as empty as they were, and a lock decided before the clear
  commits after it — with or without per-cell expectations, they are all met.
  Your piece has settled in the air over the rows that came down, where the
  rule is that a piece still falling when a line under it clears goes on down
  to the new landing (gameplays §3). Nothing looks wrong to the writer: the
  ack is clean, your own tally says "no holes". The window is about one round
  trip wide — invisible on a local server, hit within a game at 80 ms — and
  one such lock over a banked well or a flat stack is enough to end that game.
  So:
  - **Add ONE message to the lock's batch**: a settled cell right under the
    landing (the lowest one, if several of your cells rest on the stack),
    published again with the content it has and
    `Nats-Expected-Last-Subject-Sequence` at the sequence you held for it
    **when you computed the landing** — not one re-read when the batch is
    built. A clear of any row at or under that cell moves it (what comes down
    into it is your landing's own column, empty), so one cell sees every clear
    that matters.
  - **On a board behind the gate (a team's; the crew's when its floor rises),
    make that message assert the txn register instead**: the same rewrite of
    the footing, with `Nats-Expected-Last-Subject-Sequence` at the sequence
    you hold for the board's txn register and
    `Nats-Expected-Last-Subject-Sequence-Subject` naming it (§4.4) — "no
    transform has committed since I decided this landing". The cells a lock
    names do not see every transform: a raise of two rows over a cell, a
    hole and a like cell brings the hole up into your landing and the
    footing's image into its place, changes nothing you wrote or expected,
    and your lock commits past the cell that rose into your piece's way
    down. Every transform moves the register; nothing but a transform
    changes a settled cell, so the one assertion covers the footing's own.
    On a rejection, refetch the register *before* the board (a transform
    between the two then leaves the register behind, never ahead), and if it
    moved, plan the piece again.
  - **And do not decide a lock on a transform you hold in part.** A
    transform reaches your consumer a message at a time, its txn register
    first; until the batch's last message (it carries `Nats-Batch-Commit`,
    and every message its `Nats-Batch-Id`) your board is neither the one
    before nor the one after, while the register you would assert is already
    the transform's. Track it — open on a newer register that is not alone
    in its batch, closed on that batch's last message — and plan again
    instead of locking while it is open.
  - **And every cell the lock writes carries its expectation too** — the
    landing's cells, the cells of your piece it vacates — at the sequences
    you held when you computed the landing. The footing is one witness, and
    it can be fooled: a transform writes only the cells it changes, and the
    cell that comes into the footing's place can be its image. Under a raise
    that is the common case (garbage on garbage, two cells of one piece): the
    footing reads as it did, was never written, and the stack has risen into
    your landing — a lock with no expectation on its own cells is written
    straight through it. On a shared board a lock is a CAS batch, whole.
  - **And look at your own board once more as you build the lock.** The
    expectations above turn away what you did *not* see. A transform of your
    **own** — a raise you applied yourself, on another task, while the turn
    that was about to lock waited for its pipeline to settle — hands you
    every sequence the lock will assert, the txn register's too: a landing
    worked out before it is written straight into the rows it brought up,
    and nothing on the wire objects. So a lock is decided and built in one
    look at the board, with nothing awaited in between; and whatever was
    worked out before the turn let go of the board (the walk, the drop row)
    is worked out again after. As the last line of defence, a lock whose
    landing your own view holds taken — a settled cell, a teammate's piece —
    or standing on nothing is not published: plan again.
  - **A rejection (a CAS conflict) means nothing was written**: your piece is
    still active where the stream has it. Refetch the board and plan the piece
    again from there. **Never re-publish the lock from what you had** — a
    merge-retry that refreshes the expectations and writes "your cells" again
    is the same bug with one more round trip. If you do retry in place, look
    at the refetched board first, and drop the lock unless all of it still
    holds: **your piece is where it was** (a collapse carries it down with
    the stack, a raise lifts it off the stack that rose into it — a lock made
    again where it was decided settles a copy of the piece there and leaves
    the piece itself falling); **no cell of the landing is settled** (the
    stack rose into it) **or a crewmate's**; and **the footing is the cell you
    took, by sequence and not only by content** (or, with no footing, the
    landing still stands on the floor).
  - The same message closes the race the other way about: a collapse computed
    on a snapshot your piece was not yet in (you spawned and locked inside
    its round trip) writes that cell expecting its old sequence, meets yours,
    and is recomputed with your piece in it — **if the collapse's write
    carries an expectation**, which is the transform's half of this rule:
    on a shared board every cell of every transform does (§4.4).
  - None for a landing on the floor (nothing clears under it), nor on a
    competitive board (nobody else clears your rows).

  `golang-mk1` (`footing`, `lockPiece`) is the plain form — a CAS batch, and
  any rejection re-plans; `golang-mk2` and `python-mk2` retry in place behind
  those checks; the GUI's engine is `intentLocked` / `publishMergeRetry`
  (`pieceIntent.stale`), which holds its merge-retried gravity steps to the
  same rule and never merges a write over a settled cell. The general lesson: an
  expectation guards the subjects a batch names — when a write is decided
  from other cells than the ones it writes, name those too.
- **Write-through**: after a successful publish, apply the committed cells and
  their inferred sequences to your in-memory board immediately (batch messages get
  consecutive sequences ending at the commit ack); your own echo then no-ops via a
  strictly-higher-sequence rule. A pipelined batch applies its CONTENT at send
  time (that is the optimistic projection §1 lets you plan from) and reconciles
  the actual sequences when its ack arrives.
- **You are the engine.** There is no server running the game for you: your agent
  must tick gravity (`jetris-gameplays.md` §7 — at the level's speed in every
  mode, your own lines' in competitive; the reference agent moves the rows a
  deadline owes as one batch), detect its own lock-in (your
  active-cell count reaching zero on the consumer), clear lines, publish events,
  apply incoming garbage, spawn its next piece (including the deferred-spawn rule
  when another player's falling piece covers your spawn cells), and detect
  top-out. This is the bulk of the work; `jetris-gameplays.md` is the spec for
  all of it, and the `golang-mk1` reference (§3) is a working implementation to compare against.
- **Broadcast CAS-failure flashes.** When one of your writes loses its per-subject
  CAS and you drop the move, publish a **core NATS** message (NOT JetStream — this
  is transient UI feedback that must never be persisted or replayed) to
  `jetris.flash.<gameID>.<yourPlayerID>` with payload
  `{"pi": <yourPlayerIdx>, "tm": <yourTeam>, "c": [[row,col], …]}` (the cells of
  the piece that didn't move). Spectators subscribe to `jetris.flash.<gameID>.*`
  and render each player's flash on that player's board — a human client does
  exactly this, so an agent must too, or a spectator watching your board would miss
  your contention feedback that every other player's board shows. You do NOT
  subscribe to or render other players' flashes (players see only their own). The
  Go `agent`/`engine` packages do this automatically.

### 4.4 Garbage: the ledger and the gated transform

Garbage is **not an event**. An attack is recorded durably in the victim
board's GARBAGE register and applied by the victim as a GATED transform:

- **Attacking (you cleared N lines).** The rows you owe are N — or, when the
  meta's `guideline_garbage` is true, the modern attack table: 0 for a single, 1
  for a double, 2 for a triple, 4 for a Jetris; 0/1 for a Mini T-Spin
  single/double, 2/4/6 for a T-Spin single/double/triple (a 180 spin the
  same); +1 when a Mini or a
  T-Spin single is Back-to-Back, +2 for a T-Spin double or a Jetris, +3 for a
  T-Spin triple; +10 for a perfect clear (§4.6 defines those; owing 0 means
  you touch no register at all). For every victim board (competitive:
  each surviving opponent; teams: ONE opposing team's board — see below),
  CAS-add the garbage
  register: read its last message (`{"total": T}` at sequence S, or 0/0 if
  never written), publish `{"total": T+rows, "by": <yourPlayerIdx>}` with
  `Nats-Expected-Last-Subject-Sequence: S`, and on a CAS rejection refresh
  and re-add (bounded retries). Simultaneous attackers serialize on the
  expectation and the register converges to the exact sum — an attack can
  never be lost, trimmed, or double-counted.

  In teams, **which** opposing board takes the raise follows the game's
  `team_count`. With two teams there is only one answer. Past two, a raise
  still goes to exactly ONE opponent and your attacks **rotate** through the
  others — attack 1 to `(yourTeam + 1) % teamCount`, attack 2 to the next,
  wrapping around and skipping your own and any team already out — so consecutive raises spread evenly
  instead of every opponent taking the full one (which would multiply the
  garbage in play by the number of teams). Keep the rotor per agent; the
  reference agent does, and the GUI engine does the same per engine. Nothing
  else on the wire changes: a victim reads its own register and cannot tell
  which opponent was on rotation.
- **Applying (your register grew).** Your deficit is `garbage.total −
  txn.applied`. Apply it as ONE atomic batch whose FIRST message is your txn
  register — `{"applied": <new total>, "op": "shrink", "by": <you>}` with a
  per-subject CAS expectation at the txn's last sequence (**the gate**) — and
  whose remaining messages are the changed cells — with NO expectations on a
  board of your own, each with its own on a shared board (next bullet but
  one). A
  stale gate atomically rejects the whole batch (nothing is stored): refetch,
  recompute the deficit (now possibly zero), and retry. The same gated shape
  is used for your line-clear collapse (`"op": "clear"`, `applied` restated
  unchanged), which is what stops a clear and a raise on the same board from
  clobbering each other.
- **The transform itself (cascade rules, gameplays §4/§5):** the settled
  stack shifts up N rows and N adversarial rows
  (`{"o":true,"t":1,"g":true,"pi":<causer>}`) fill the bottom — full-width
  when the meta's `garbage_holes` is 0 or absent, otherwise with that many
  cells per row left EMPTY (publish nothing there, or `{}`): pick
  `garbage_holes` distinct random columns once per raise and leave them open
  on every row of the raise — or, when the meta's `random_garbage_holes` is
  true, draw afresh for every row — never more than width−1 so each row
  keeps garbage cells. Every falling
  piece holds its position unless the risen stack overlaps it — then it lifts
  the MINIMUM rows that clear the conflict, cascading through any piece above
  it. A piece pushed off the top eliminates its owner (list it in the txn's
  `topped`); settled rows pushed past the top mean the board is full
  (`"full": true`) — competitive: you top out; teams: the whole board's
  players are out.
- **Raises override moves.** On a board of your own the gated batch's cells
  carry no expectations, so an in-flight move loses to a committed raise (the
  move's own CAS then fails against the risen board — drop it and re-plan, as
  with any lost CAS).
- **On a shared board, every cell of a transform carries its expectation**
  (a team's board; the crew's when its floor rises — and the crew's ungated
  collapse, a plain CAS batch, always did). The gate orders transforms
  against each other and nothing else: a teammate's move, spawn or lock does
  not touch the txn register. Guarding the pieces your view holds (rewrite
  their cells, moved or not, at the sequences you hold) catches every piece
  you have SEEN — not the one that spawned **and locked** since your view was
  taken, inside your round trip. That piece is in nothing you guard; your
  collapse commits behind its lock, takes the rows it stands on and leaves it
  in the air, and your raise writes the risen stack through its bottom rows.
  What that lock did write is its landing's cells and its footing (§4.3), and
  a transform that moves the stack there writes one or the other: put
  `Nats-Expected-Last-Subject-Sequence` at the sequence you hold on **every**
  cell message of the batch — the batch is what your view says, or it is
  nothing — and on the rejection refetch the board and the registers and
  project the transform again. It costs no contention you were not already
  paying: any teammate move rejects the batch through the piece guards
  anyway. Fold the batch by cell first (§4.3): two writes to one subject
  can never both meet their expectation. The window is the transform's round
  trip against a teammate's spawn-to-lock time, so it takes a fast seat
  beside a far one — rare, and a game-ender on a banked well when it
  happens.
- **The rising floor (a survival game: the meta's `survival` is
  `"too_easy"`, `"super_easy"`, `"very_easy"`, `"easy"`, `"normal"` or
  `"hard"`; cooperative only).** Nobody attacks anybody: the
  crew's own board carries the garbage and txn registers
  (`jetris.game.<id>.playfield.garbage` / `.txn`, on the same `playfield.>`
  filter as its cells), and the garbage is the FLOOR's. Run a clock from the
  moment the game is `in_progress`: a raise is due `interval(level)` after
  the last one landed, where the level is the board's (`1 + lines / 10`,
  15 at most — a raised row clears like any line and counts) and the
  interval is a straight line from the tier's level-1 start to its level-15
  end, in whole nanoseconds — too_easy 20 s → 8 s, super_easy 10 s → 4 s,
  very_easy 5 s → 2 s, easy 2.5 s → 1.0 s, normal 3.0 s → 1.5 s, hard
  5.0 s → 1.0 s: `start − (start − end) × (level − 1) / 14`. When it
  fires, publish ONE message to the garbage register — `{"total": T +
  rows, "raises": K + 1, "by": <you>}` — with `Nats-Expected-Last-Subject-
  Sequence` at the register's last sequence as YOU last saw it (0 if never
  written), where `rows` is what the (K+1)-th raise brings: 1 on easy and
  the three tiers below it, 4 on hard, and on normal `1 + PCG(seed ^
  0x5375727620726f77, K+1).IntN(4)` (Go's
  `math/rand/v2` PCG, the game's `seed`). Every engine on the board keeps
  this clock, and the CAS lets exactly ONE raise land per tick: a rejection
  means a crewmate's landed first — do NOT re-add (the contrast with an
  attack's CAS-add). Re-arm your clock from every message on the register
  — yours or theirs — and treat a tick that finds the register moved since
  you armed it as a no-op. Then apply the deficit exactly as an attack's
  (the gated `shrink`, any alive seat may; the gate admits one), with the
  holes drawn by the FLOOR's rule: every raised row has an ordinal — the
  board's `applied` count when the raise lands, plus its index in the raise
  — and the rows sharing `ordinal / 4` share one draw, so the holes line up
  into a well that moves every four rows: `sort(PCG(seed ^ 0x53757276206f6c65,
  ordinal / 4).Perm(width)[:holes])`, `holes` the meta's `garbage_holes`
  floored at 1 and capped at width−1; with `random_garbage_holes`, the
  stream is the `ordinal` itself. A raise that lists you in `topped`, or
  marks the board `full`, is your top-out — and the crew's game over, as any
  co-op top-out is. Because the floor's shrink is NoCAS, your line clears
  and vacates on a survival board must take the gate like a team's (`"op":
  "clear"` / `"vacate"`), never the merge-retry batch. The archive record
  carries `survival` with the tier; such a game is ranked by the time it
  survived. The reference agent's `survival.go` is the port, pinned against
  the GUI's numbers by its parity tests.

### 4.5 Reading state

Join mid-game by fetching the last message of every playfield subject —
all cells PLUS the two registers (batched direct get) — then start **ordered
consumers** from `max(seq)+1` over your board's `playfield.>` filter,
opponent/team `playfield.>` filters, the `events.>` filter, `meta`, and
`countdown`. If the fetched registers show `total − applied > 0`, apply the
deficit before playing: owed garbage survives your downtime. Events arrive on
one ordered stream — every peer sees the same order, which is how all peers
agree on eliminations and outcomes without a coordinator.

### 4.6 Scoring: your locks, by the modern scoring table

Every mode scores by the modern scoring table (gameplays §2 Scoring; the
GUI's `internal/game/scoring.go`, the reference agent's `scoring.go`). Your
peers never recompute your score — they fold the cumulative
`total_score`/`total_lines` YOU announce — so an agent that scores its own
locks differently skews every shared and team scoreboard it plays on. For
each lock of yours:

- **Level** — the level BEFORE the clear, the one gravity falls at:
  `1 + lines / 10` of the board's shared line total on a shared board, of
  your own lines in competitive, 15 at most (`jetris-gameplays.md` §7).
- **The clear** — Single 100, Double 300, Triple 500, Quad 800; a T-spin
  that cleared nothing 400 (Mini 100); Mini T-Spin Single/Double 200/400;
  T-Spin Single/Double/Triple 800/1200/1600; a 180 spin scores as a T-spin
  (400, then 800/1200/1600). × 1.5 when it is Back-to-Back
  (a Jetris or a T-spin clear right after another such clear; only a plain
  single, double or triple breaks the chain). + 50 × the combo count
  (consecutive clearing locks: 0 for the first, 1 for the next…; a lock that
  clears nothing ends the run). + 800/1200/1800/2000 for a perfect clear of
  1-4 lines (3200 for a Back-to-Back quad) — nothing locked left on the
  board, garbage included. All of that × the level.
- **Drop points**, unmultiplied — 1 per cell soft-dropped, 2 per cell
  hard-dropped.
- **T-spins** — only if your agent rotates a T into place as its LAST move
  (`golang-mk1` never does: it turns at the spawn, shifts, drops): three of
  the T's 3×3 box corners filled by locked cells or the walls; full when both
  corners on the pointing side are, or a quarter turn used the fifth SRS kick;
  Mini otherwise.
- **180 spins** — any piece half-turned (`Rotate180`, the SRS-X kicks) into
  a spot as its LAST move where it can shift neither left, right nor up
  (walls and locked cells blocking it), or a T the corner rule calls full:
  scored as a full T-spin, `t_spin` 3, the banner says `180 SPIN`.
- **Announce it** (§4.2) — a `line_clear` with `score` (the lock's points),
  `lines_cleared`, `cleared_rows`, the names (`t_spin`, `back_to_back`,
  `combo`, `perfect`) and your cumulative totals: for every clear, and on a
  shared board for every lock that scored at all (`lines_cleared` 0). Put the
  totals on your `game_over` too, with `total_lines` for the archive's
  per-player line count and `level` the level those lines reached (1-based,
  the one the game shows).
- **Garbage** follows the same clear (§4.4).

## 5. Lifecycle responsibilities (every seat, agent or human)

1. **Presence**: write `players.<name>` every 5s; delete it on exit. Carry a
   per-message TTL of 5 minutes on each write (the `Nats-TTL` header on a
   publish to `$KV.JETRIS_LOBBY.players.<name>` — the bucket's
   `LimitMarkerTTL` enables it) so your entry self-deletes if you die without
   the clean exit.
2. **Join**: CAS-update the `games.<gameID>` listing (append your `PlayerSummary`
   with `"agent": true` and your `seat` — the LOWEST FREE seat, in teams the
   lowest free slot of your team (`seat = team × team_size + team_slot`) —
   honoring `max_agents` and, in teams, per-team capacity); after the CAS
   commits, publish your roster entry. Your seat is your player index for
   the whole game. An OPEN game (`invite_only` false) takes joiners while it
   runs too — a free seat of an `in_progress` listing is yours to take, and
   you play on the live board at once: fetch the board, spawn, no ready step
   (the countdown, `starting`, is the one moment it takes nobody). Read the
   meta first, though: the listing says `in_progress` until the archiver
   deletes it (for the archive's grace period, or for good when that client
   went away), and a game whose meta is `finished`, `archived` or
   `cancelled` takes nobody. An invite game's roster is frozen once it
   starts.
3. **Ready → countdown**: toggle your `ready` flag via CAS. The table is ready
   when — invite game — every seat is filled and everyone is ready, or —
   open game — EVERY PLAYFIELD has a READY player (the crew's one board:
   its first ready player; every team; every competitive board), whatever
   seats stay free and whoever else is seated without having readied up
   (they play from the start, like a later joiner). **If your toggle is the
   one that completes it, YOU run
   the countdown**: in an open game that is the one CAS write that moves the
   listing from `created` to `starting` (write the status in the same
   update; a toggle that finds it `starting` already is not elected), in an
   invite game the toggle that completes the set (so never change your `ready`
   there once the countdown runs: completing the set again starts a second
   one). Publish `{"seconds": 5..0}`
   at 1s intervals, pause ~700ms, then CAS the meta to `in_progress` — and
   mirror `in_progress` onto the listing's `status` (CAS), which is where
   everyone reads that the game is on. Skip this and the game never starts.
4. **Play** by the mode rules (`jetris-gameplays.md` §3–§5). Never touch cells
   that aren't yours to change — with one exception on a shared board: a
   peer's falling piece none of whose cells has been rewritten for 10 s
   (`IdlePieceVacateAfter` — a live piece never stands that long; gravity
   rewrites it every row it falls and the lock delay's resets cap well
   under), or whose seat the listing no longer holds, was left behind by a
   player who crashed or walked out — or is a copy of a piece an older
   client's stale collapse stranded beside it — and any PLAYING peer may
   vacate it: on a team board the txn-gated `vacate` transform, on the
   crew's board one atomic batch emptying its cells with CAS expectations at
   their last-seen sequences (a piece that moved fails the CAS — look again
   next tick; two vacates commit one). Keep the clock PER CELL and group the
   cells by the anchor they claim (seat, type, orientation, anchor): a clock
   per seat never runs out while the seat keeps playing, and the stray stays
   forever. A piece that has held YOUR spawn box, unmoved at the same
   sequences, for `SpawnBlockedVacateAfter` (3 s) is the same case: vacate
   it whole and spawn. The GUI's engines do both; an agent may, never a
   spectator. And keep your OWN cells straight: track them off the stream,
   adopt a new anchor of yours (a crewmate's collapse shifted your piece)
   only once all four of its cells are there — never a copy in part — and
   let every move, lock and spawn of yours vacate any cell of yours that is
   no part of the piece you hold, in the same batch: a stray of your own is
   an obstacle nobody else may clear for 10 s, and it held a crewmate's spawn
   box for the rest of a game once. Write your own **transforms** through to
   that record as you do your moves: the echo of a batch whose sequences you
   already hold is one you skip, so a raise of yours that lifts your own
   piece otherwise leaves the cells it left yours on your books — and the
   piece's next write vacates them as strays, at sequences the raise itself
   gave you, when one of them is the stack by then (a hole punched in the
   risen rows, after every such raise, on the side being buried). And never
   sweep, as a stray, a cell your board holds settled or a teammate's. Watch the listing while you play: the roster it
   holds is who is seated — a seat gone means that player's piece may go,
   the deal may change (`split_pieces`), and a playfield nobody holds a seat
   on any more is OUT of a multi-playfield game (the last one left wins; a
   crew's board simply plays on — unless the listing's `agents_pause_alone`
   asks an agent left alone on it to wait for company, §2).
5. **Finish**: competitive's last player standing, any winning teams player, or
   the cooperative topper CAS-transitions the meta to `finished` — a game a
   line goal ended, and the crew's game a peer's `game_over` ended (a board
   scored per seat included), are finished by EVERY seated player alike: the
   CAS makes it idempotent, and the topper's own finish may never land (its
   connection may have gone with it — one such loss left an open game
   listed, joinable and playing on for hours). Your own `game_over` is the
   one announcement nothing can stand in for: retry it past a blip rather
   than drop it. Then
   **archives**, in this order: transition `finished → archived` (CAS; one
   winner), publish the `ArchiveRecord` **immediately** (it is what every
   lobby's history shows — do not make it wait for anything below), archive
   the replay (step 6), then wait until **5 s have passed since the finish**
   (so every peer's consumer has received the final events) before deleting
   the game stream and the KV listing. If that's you, don't disconnect until
   it's done. The record's optional `chat` field preserves the game's
   conversation (the archive purges the game's messages from the chat stream,
   so copy them into the record FIRST — last 200 lines; the GUI's
   archived-game viewer replays them). Best-effort: a record without `chat`
   simply shows no conversation. On a shared board the record must also carry
   the meta's `extra_columns` — the replay viewer rebuilds the board's width
   from it, and without it the recorded cells are laid out on the wrong
   geometry. Write `version: 4` in the record: it says its levels are the
   ones the game shows (1 at the start, §7 of the gameplays), that every
   player's `score` is their OWN locks' total — the `total_score` their
   events announce, never the board's shared score — so the history can
   list each crew member's share, and that every player carries a `stats`
   tally: `singles`, `doubles`, `triples`, `quads`, `t_spins` (full T-spins
   and 180 spins that scored), `mini_t_spins`, `back_to_backs`, `max_combo`,
   `perfect_clears`, `attack` (garbage rows the seat's clears sent, by the
   game's rule — competitive and teams) and `played_ms` (from `started_at`
   to the seat's `game_over` as the stream stamped it, or to `finished_at`)
   — folded from every seat's `line_clear` events as you consumed them
   (count a lock when its event moves the sender's totals; your own as you
   score them), the GUI's View board and replay ending list them under
   every name (the reference agent's `playerStats`); a record without a
   version is read as one from before, its levels raised by one on decode,
   a 2 keeps its per-player scores off the shared boards' history rows, and
   a 3 lists no tally.
6. **Replay archive** (part of archiving, AFTER the record publish and BEFORE
   the stream deletion): copy the ENTIRE game stream into the ONE shared
   file-backed **`JETRIS_REPLAY`** stream so the GUI can replay the game
   later. Every finishing game gets a replay; it is KEPT while the game is in
   the *keep set* — the top 10 of its bucket (one bucket per (mode,
   with/without agent seats) pair, ranked by headline score (coop total /
   best team / best player), then shorter duration, newer finish, game ID) or
   the 25 most recently finished games overall (newer finish first, game ID
   on ties) — or **pinned**: a `pins.<gameID>` key in the `JETRIS_LOBBY` KV
   bucket (a player's Pin on the replay screen; its value names who pinned
   it and when) keeps the game in the set whatever its rank or age, until
   the key is deleted. The first two are pure functions of the archive
   records (read them all off `JETRIS_ARCHIVE`; yours included, as you just
   published it) and the pins are read straight off the bucket (list its
   keys under `pins.`), so every archiver cuts the identical set. If the pin
   keys cannot be read, purge NOTHING — the purge is the irreversible step.
   FIRST `Purge` (filter `jetris.replay.<gameID>.>`) the replay of every
   game you can see a record for that is no longer in the keep set — one
   purge removes a game's copies and marker alike. THEN republish each message of your game under
   `jetris.replay.<gameID>.<original tail>` (the tail is the game-stream
   subject after `jetris.game.<gameID>.`): payload verbatim, the message's
   ORIGINAL stream timestamp in a **`Jetris-Ts`** header (integer nanoseconds
   since the epoch — the copy gets a copy-time stream timestamp, so the
   recorded pace lives in the header; an original-speed replay paces itself
   from it), and the original headers DROPPED (their CAS expectations
   reference the dying game stream). Publish a
   `jetris.replay.<gameID>.done` **marker** message LAST, only after every
   copy is acked — the marker's presence is what marks the replay complete
   and listable (stream info with subjects filter `jetris.replay.*.done`),
   and lobbies follow the markers with a consumer: a marker means "this
   replay is ready and the displaced ones are already gone", so keep the
   purge-then-copy-then-marker order. Best-effort: on any failure purge your
   own half-made copy and archive without a replay. `golang-mk1`'s
   `replay.go` is the reference implementation.
7. **Walk away cleanly**: if a game you joined never starts, remove yourself from
   the roster (CAS) and purge your roster announcement so you don't linger as
   a ghost seat. In an OPEN game you may leave at any time, the game running
   too: FIRST vacate your own falling piece (the same vacate as step 4, retried
   until it lands — it is yours, nothing else moves it), THEN CAS-remove your
   seat; the seat is free for the next joiner the moment the listing lands. An
   invite game's seat is kept for you to rejoin once the game has started.

## 6. Testing your agent

- **Local server**: `nats-server -js`, or the GUI's LAN mode (it prints the URL to
  share).
- **Against the reference agent**: run `golang-mk1` residents at any difficulty and
  create agent-allowed games — `cd agents/golang-mk1 && go build . && ./golang-mk1
  --server nats://localhost:4222 --difficulty medium --auto-join` — or `./golang-mk1
  --create --mode teams --players 2` to host. `golang-mk1` implements everything
  in this guide, so it is a conformant sparring partner.
- **Against humans**: run the GUI and either create an invite-only game and invite
  the agent by name (it accepts immediately), or create a game with "Allow agents"
  checked and a max-agents count (per team in a teams game) for an `--auto-join`
  resident to find, or `--join` it in directly.
- **In Go**: `internal/testutil.StartServer` gives an embedded JetStream server
  for protocol experiments and tests.
- **With a round trip**: a local server hides every race that is a round trip
  wide — put a delay between your agent and the server (a TCP proxy that holds
  each chunk 40 ms each way is enough) and run a crew of four on one board
  before believing a shared-board result. The lock that settles in the air
  (§4.3) never showed at 0 ms and ended games at 80.
- **The footing, deterministically**: spawn a piece over a stack, compute its
  landing, then — before the lock is published — vacate the stack's cells on
  the stream from another connection, as a crewmate's clear would, and publish
  the lock. It must be rejected, the piece must still be active, and no
  settled cell may be on the stream above the floor. The in-repo tests do
  exactly this (`agents/golang-mk1/lock_server_test.go`,
  `agents/golang-mk2/lock_server_test.go`,
  `agents/python-mk2/tests/test_lock_server.py`,
  `internal/engine/lockfooting_test.go`).
- **The register, deterministically**: on a team board, with a landing that has a footing, publish a txn register message from another connection and touch no cell; the lock decided before must be rejected and nothing settled written, and decided again it must land (`TestLockAssertsNoTransformSinceItsLanding`, `TestLockWaitsForATransformToArriveWhole` in both Go agents and their python twins; `TestHardDropNotMadePastARisenStack` in the engine has a teammate's engine make the raise that no cell tells of).
- **The retry, deterministically**: with two rows of like cells under your
  landing, write a settled cell into the landing from another connection (the
  stack a raise brought up; the footing untouched, as the raise leaves it)
  and publish the lock — it must be dropped, the risen cell intact. And move
  your own piece's cells two rows down from another connection (a collapse
  carried it) and publish the lock decided before: dropped, no settled cell
  written (`TestLockDroppedWhenTheStackRoseIntoItsLanding`,
  `TestLockDroppedWhenATransformMovedThePiece` and their python twins;
  `TestHardDropNotMergedIntoARisenStack` and
  `TestLockNotMadeBesideAPieceAClearMoved` in
  `internal/engine/lockfooting_test.go`).
- **The transform's half, deterministically**: fill a row of a team board as
  your agent sees it, then — behind its back, from another connection —
  settle a teammate's piece on that row (its four cells, and the cell under
  it written again as it is) and have the agent collapse the row. The
  collapse must be rejected once and made again: the teammate's piece comes
  down with the stack, and no settled cell is left over an empty one
  (`TestTeamClearMeetsALockItDidNotSee` in both Go agents,
  `test_team_clear_meets_a_lock_it_did_not_see` in `python-mk2`,
  `internal/engine/sharedtransformguard_test.go` for the collapse and the
  raise).
- **With teammates that talk**: run two or three `golang-mk2` residents on a
  cooperative game and `nats kv watch JETRIS_BLACKBOARD` beside them — the
  claims are the agents' conversation, live. `scripts/bench-mk2.sh` runs
  identical games for coordinated, uncoordinated and `golang-mk1` crews and
  tallies them (`-a "mk2 pymk2 mixed"` adds `python-mk2` crews, and crews of
  both on one board).

## 7. Checklist

- [ ] Decisions use only UI-visible information (§1): the seed is read only to generate your own sequence; lookahead is capped by the game's `next_count` read from its meta (absent = 0), and no difficulty, flag or default of yours can raise it (§1.1)
- [ ] `agent: true` on presence and roster entries
- [ ] `max_agents` honored inside the join CAS — per TEAM in a teams game, over the whole roster elsewhere
- [ ] `agents_pause_alone` honored: left as the only player on the roster of an open game that sets it, no piece spawned until someone joins (seat kept, board followed)
- [ ] `invite_only` games joined only when invited (watch `invites.<name>.*`; accept = join + delete key, decline = rewrite with `declined: true`)
- [ ] Name is `<agent-name>-<instance>-<difficulty>`, KV-key-safe, ≤32 chars
- [ ] Moves published as atomic CAS batches; dropped moves re-planned, not retried (pipelined/async batches allowed — a lost one drains, repairs, and re-plans; barriers settle the pipeline first, §4.3)
- [ ] CAS-failure flashes broadcast on `jetris.flash.<id>.<name>` (core NATS)
- [ ] Gravity, lock-in, clears, garbage, spawn rules implemented
- [ ] On a shared playfield, every cell message of a gated transform (collapse, raise, vacate) carries the sequence you hold for it — the gate does not see a teammate's lock — and a rejected transform is projected again off the refetched board (§4.4)
- [ ] On a board behind the gate, the footing's message of a lock asserts the txn register (the for-subject expectation) at the sequence held when the landing was computed, and no lock is decided while a transform's batch is only partly folded (its register in, its `Nats-Batch-Commit` message not yet) (§4.3)
- [ ] On a shared playfield, every lock is a CAS batch — each cell it writes at the sequence held when the landing was computed — and asserts its footing, a settled cell under the landing written again as it is; a rejected lock is planned again on the refetched board, or retried only once the piece is seen where it was, the landing free of settled cells and the footing unmoved by sequence — never re-published as it was (§4.3)
- [ ] A lock is decided and built in one look at the board — nothing awaited between working out the landing and writing it, and a landing your own view holds taken or unsupported is never published: a transform of your own (a raise you applied meanwhile) gives you every sequence the lock asserts (§4.3)
- [ ] Your own transforms are written through to your record of your own active cells, and a stray sweep never vacates a cell your board holds settled or a teammate's (§5)
- [ ] On a shared playfield, your pieces spawned at your point among the seats PRESENT — one `extra_columns` step from your neighbours, the group centred on the board, alone in the middle of it — recomputed from the listing's roster at every spawn (§2/§3/§5 of the gameplays)
- [ ] On a shared playfield with the meta's `split_pieces`, pieces drawn from YOUR seat's ration — the deal computed off `seed` and the seats of your playfield for your slot, and in an open game re-dealt among the seats PRESENT whenever the roster changes (§1.2)
- [ ] Your `seat` taken as the lowest free one at the join, kept as your player index, never renumbered
- [ ] An open game joined while `in_progress` when a seat is free — no ready toggle then; the start rule (`readyToStart`) and the `created → starting` election honored when readying up
- [ ] Board height read from `extra_rows` on a shared board (`24 + (seats − 1) × extra_rows`)
- [ ] `line_clear` published in competitive too; the `line_goal` counted per playfield off the ordered stream, the finish CASed by every player when it is reached
- [ ] `line_clear` carries your cumulative `piece_count`; the archive record is `version: 4` and every player row carries its `stats` tally
- [ ] The crew's game a peer's `game_over` ended finished by you too (CAS), your own `game_over` retried past a blip, and no seat taken in an open game whose meta says it is over
- [ ] `scoring: "individual"` honored: the crew's points never folded into yours, the top published score the winner
- [ ] Your own piece vacated before your seat is freed on the way out of a running open game; a peer's piece idle 10 s (or seatless) vacated by you only while you play
- [ ] Pieces dealt by the meta's `bag` — the 7-bag when absent, the double bag under `"double"`, independent draws under `"none"`, a ration shaped the same way (§1.3)
- [ ] Garbage rows raised with the meta's `garbage_holes` (one column set per raise, or one per row under `random_garbage_holes`), and a holed garbage row cleared like any line once its holes are filled — a solid garbage row never (§4.2, §4.4)
- [ ] `survival` honored: the crew's garbage register raised on the tier's clock with a write-once CAS (`raises` advanced, a rejection never re-added, the clock re-armed from every register message), the owed rows applied on the crew's board through the gate with the moving-well holes off the seed and the row ordinals, your clears and vacates on that board gated, and the archive record carrying the tier (§4.4)
- [ ] Attacks delivered by CAS-adding victims' garbage registers (never events), sized one row per line — or by the modern attack table (0/1/2/4 for plain clears, the T-spin rows, the Back-to-Back and perfect-clear bonuses) when the meta's `guideline_garbage` is true (§4.4)
- [ ] Your own locks scored by the modern scoring table and announced with your cumulative totals — every clear, and on a shared board every lock that scored (§4.6)
- [ ] Clears and garbage applied as txn-gated batches; deficit reconciled on join
- [ ] Countdown run when your ready toggle completes the set
- [ ] Archive performed when you trigger the finish
- [ ] Presence deleted and seats freed on the way out
- [ ] If you use the blackboard (§1.4): only your own board's keys read; only claims about the piece in play written, plus — if you like — tentative placements for the pieces your own NEXT well shows, never more of them than `next_count`, never a teammate's sequence, the seed's future or a sequence number; each claim with its TTL, posted before you move and checked against the earlier claims once your echo is in; a claim said again for the same placement keeps its place in the right of way; unknown fields ignored
