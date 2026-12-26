"""Protocol constants (jetris-agent-guide.md §4, gameplays §2/§7)."""

CODENAME = "python-mk2"

LOBBY_BUCKET = "JETRIS_LOBBY"
BLACKBOARD_BUCKET = "JETRIS_BLACKBOARD"
ARCHIVE_STREAM = "JETRIS_ARCHIVE"
ARCHIVE_SUBJECT = "jetris.archive"
CHAT_STREAM = "JETRIS_CHAT"

MODE_COOPERATIVE = 0
MODE_COMPETITIVE = 1
MODE_TEAMS = 2

HEADROOM = 4          # hidden spawn rows
PRESENCE_EVERY = 5.0  # seconds
PRESENCE_TTL = 300.0  # seconds; a crashed peer's entry expires
INVITE_TTL = 120.0    # seconds an invitation stays fresh

# The publish disciplines (--publish).
PUB_PESSIMISTIC, PUB_OPTIMISTIC = range(2)


def game_stream_name(game_id):
    return "JETRIS_GAME_" + game_id


def meta_subject(game_id):
    return "jetris.game." + game_id + ".meta"
