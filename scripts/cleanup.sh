#!/usr/bin/env bash
# Deletes the NATS streams and KV buckets created by Jetris, all but the server
# log (JETRIS_LOG). Uses the nats CLI with the currently selected context (or
# pass --context <name>).
set -euo pipefail

NATS_ARGS=""
if [[ "${1:-}" == "--context" && -n "${2:-}" ]]; then
  NATS_ARGS="--context $2"
fi

# drop stream|kv <name>
drop() {
  nats "$1" rm "$2" $NATS_ARGS -f 2>/dev/null && echo "  Deleted $2" || echo "  $2 not found (ok)"
}

echo "Deleting Jetris game streams..."
nats stream ls $NATS_ARGS -j 2>/dev/null \
  | jq -r '.[] | select(startswith("JETRIS_GAME_"))' \
  | while read -r stream; do
      echo "  Deleting stream: $stream"
      nats stream rm "$stream" $NATS_ARGS -f
    done

echo "Deleting replay stream..."
drop stream JETRIS_REPLAY

echo "Deleting chat stream..."
drop stream JETRIS_CHAT
# The chat's name in old versions.
nats stream rm JETRIS_LOBBY_CHAT $NATS_ARGS -f 2>/dev/null && echo "  Deleted JETRIS_LOBBY_CHAT (legacy)" || true

echo "Deleting the agents' blackboard bucket..."
drop kv JETRIS_BLACKBOARD

echo "Deleting lobby KV bucket..."
drop kv JETRIS_LOBBY

echo "Deleting archive stream..."
drop stream JETRIS_ARCHIVE

echo "Done."
