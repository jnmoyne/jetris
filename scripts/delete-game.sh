#!/usr/bin/env bash
# Deletes everything one Jetris game left on the server: its stream, lobby
# listing, replay pin, archive record, replay and chat. For a stranded game, or
# one you want gone from the history.
#
#   scripts/delete-game.sh [--context <name>] <game-id>
#
# Uses the nats CLI with the currently selected context unless --context is
# given. What is not there is reported and skipped.
set -euo pipefail

usage() {
  echo "usage: $0 [--context <name>] <game-id>" >&2
  exit 2
}

NATS_ARGS=()
if [[ "${1:-}" == "--context" ]]; then
  [[ -n "${2:-}" ]] || usage
  NATS_ARGS=(--context "$2")
  shift 2
fi
[[ $# -eq 1 && -n "$1" ]] || usage
ID="$1"
if [[ ! "$ID" =~ ^[A-Za-z0-9._-]+$ ]]; then
  echo "game id $ID: letters, digits, dots, dashes and underscores only" >&2
  exit 2
fi

# bash 3.2 (macOS) needs this to expand an empty array under set -u.
n() { nats ${NATS_ARGS[@]+"${NATS_ARGS[@]}"} "$@"; }

# drop_key <lobby KV key>
drop_key() {
  if n kv get JETRIS_LOBBY "$1" >/dev/null 2>&1; then
    n kv del JETRIS_LOBBY "$1" -f >/dev/null
    echo "  deleted"
  else
    echo "  not found (ok)"
  fi
}

# purge <stream> <subject>
purge() {
  if n stream purge "$1" --subject "$2" -f >/dev/null 2>&1; then
    echo "  purged"
  else
    echo "  not found (ok)"
  fi
}

echo "Deleting game $ID"

echo "Game stream JETRIS_GAME_$ID..."
if n stream rm "JETRIS_GAME_$ID" -f 2>/dev/null; then
  echo "  deleted"
else
  echo "  not found (ok)"
fi

echo "Lobby listing games.$ID..."
drop_key "games.$ID"

echo "Replay pin pins.$ID..."
drop_key "pins.$ID"

echo "Archive record..."
# All the records share a subject, so read them all, as many as there are (nats
# sub does not stop by itself), for the sequence of the game's.
count=$(n stream info JETRIS_ARCHIVE --json 2>/dev/null | jq -r '.state.messages // 0' || echo 0)
seqs=""
if [[ "$count" -gt 0 ]]; then
  seqs=$(n sub jetris.archive --stream JETRIS_ARCHIVE --all --count "$count" 2>/dev/null \
    | awk -v id="\"game_id\":\"$ID\"" '
        /^\[#/ { if (match($0, /seq: [0-9]+/)) seq = substr($0, RSTART + 5, RLENGTH - 5) }
        index($0, id) && seq != "" { print seq; seq = "" }' || true)
fi
if [[ -z "$seqs" ]]; then
  echo "  not found (ok)"
else
  for seq in $seqs; do
    if n stream rmm JETRIS_ARCHIVE "$seq" -f >/dev/null 2>&1; then
      echo "  deleted message $seq"
    else
      echo "  message $seq: could not delete" >&2
    fi
  done
fi

echo "Replay copy jetris.replay.$ID.>..."
purge JETRIS_REPLAY "jetris.replay.$ID.>"

echo "Chat jetris.chat.$ID..."
purge JETRIS_CHAT "jetris.chat.$ID"

echo "Done."
