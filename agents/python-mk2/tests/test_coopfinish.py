from helpers import event, make_game

from python_mk2.consts import MODE_COMPETITIVE, MODE_COOPERATIVE


async def test_peer_coop_game_over_finishes():
    # A crewmate's top-out ends the game for everyone, and everyone may finish it:
    # the topper's own connection may have gone with it.
    crew = make_game(mode=MODE_COOPERATIVE)
    await crew.on_game_over(event(kind="game_over", player_id="other", total_score=10, total_lines=1))
    assert crew.is_ended() and crew.peer_ended
    own = make_game(mode=MODE_COOPERATIVE)
    await own.on_game_over(event(kind="game_over", player_id="me"))
    assert not own.peer_ended, "our own echo is the topper's finish, not a peer's"
    comp = make_game(mode=MODE_COMPETITIVE)
    await comp.on_game_over(event(kind="game_over", player_id="rival"))
    assert not comp.is_ended() and not comp.peer_ended
