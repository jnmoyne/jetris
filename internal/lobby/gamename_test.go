package lobby

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
)

func namedSpec(name string) config.GameSpec {
	return config.GameSpec{Name: name, Mode: config.ModeCooperative, PlayerCount: 2}
}

// A named game's ID is its name, made fit for a stream name, a subject token
// and a KV key.
func TestCreateGameByName(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	gameID := createGame(t, lb, namedSpec("Friday night!"))
	if gameID != "Friday-night" {
		t.Fatalf("game ID = %q, want the name Friday-night", gameID)
	}
	if _, err := js.Stream(ctx, config.GameStream(gameID)); err != nil {
		t.Fatalf("stream %s: %v", config.GameStream(gameID), err)
	}
	if _, err := lb.kv.Get(ctx, config.LobbyGameKey(gameID)); err != nil {
		t.Fatalf("listing for %s: %v", gameID, err)
	}
}

func TestCreateGameWithoutName(t *testing.T) {
	lb, _ := setupLobby(t)
	if gameID := createGame(t, lb, namedSpec("")); config.IsGameName(gameID) {
		t.Fatalf("game ID %q reads as a name; want a generated one", gameID)
	}
}

func TestCreateGameNameTaken(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	createGame(t, lb, namedSpec("tournament"))
	if _, err := lb.CreateGame(ctx, namedSpec("tournament")); !errors.Is(err, ErrGameNameTaken) {
		t.Fatalf("second create: err = %v, want ErrGameNameTaken", err)
	}
	if _, err := js.Stream(ctx, config.GameStream("tournament")); err != nil {
		t.Fatalf("the first game's stream is gone: %v", err)
	}
}

func TestCreateGameNameFreedByDelete(t *testing.T) {
	lb, _ := setupLobby(t)
	createGame(t, lb, namedSpec("rematch"))
	if err := lb.DeleteGame(context.Background(), "rematch"); err != nil {
		t.Fatal(err)
	}
	createGame(t, lb, namedSpec("rematch"))
}

// The meta on the game's stream holds the name even with the lobby row gone.
func TestCreateGameNameHeldByStreamAlone(t *testing.T) {
	lb, _ := setupLobby(t)
	ctx := context.Background()

	createGame(t, lb, namedSpec("in-progress"))
	if err := lb.kv.Delete(ctx, config.LobbyGameKey("in-progress")); err != nil {
		t.Fatal(err)
	}
	if _, err := lb.CreateGame(ctx, namedSpec("in-progress")); !errors.Is(err, ErrGameNameTaken) {
		t.Fatalf("create onto a live game's stream: err = %v, want ErrGameNameTaken", err)
	}
}

// So does the row with the stream gone: an archived game still listed.
func TestCreateGameNameHeldByListingAlone(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	createGame(t, lb, namedSpec("leftovers"))
	if err := js.DeleteStream(ctx, config.GameStream("leftovers")); err != nil {
		t.Fatal(err)
	}
	if _, err := lb.CreateGame(ctx, namedSpec("leftovers")); !errors.Is(err, ErrGameNameTaken) {
		t.Fatalf("create over a standing listing: err = %v, want ErrGameNameTaken", err)
	}
}

// Of two creators racing for a name exactly one gets it.
func TestCreateGameNameRace(t *testing.T) {
	lb, js := setupLobby(t)
	const name = "photo-finish"
	type result struct {
		id  string
		err error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, creator := range []*Lobby{lb, New(js, lb.kv, "player-2", "Bob")} {
		go func() {
			<-start
			id, err := creator.CreateGame(context.Background(), namedSpec(name))
			results <- result{id, err}
		}()
	}
	close(start)

	won, lost := 0, 0
	for range 2 {
		r := <-results
		switch {
		case r.err == nil && r.id == name:
			won++
		case errors.Is(r.err, ErrGameNameTaken):
			lost++
		default:
			t.Fatalf("create = (%q, %v), want the name or ErrGameNameTaken", r.id, r.err)
		}
	}
	if won != 1 || lost != 1 {
		t.Fatalf("%d creators got the name and %d were refused; want 1 and 1", won, lost)
	}
}

// "lobby" names the lobby's own chat and voice channels.
func TestCreateGameReservedName(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	if _, err := lb.CreateGame(ctx, namedSpec("Lobby")); !errors.Is(err, ErrGameNameReserved) {
		t.Fatalf("err = %v, want ErrGameNameReserved", err)
	}
	if _, err := js.Stream(ctx, config.GameStream("Lobby")); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("a refused name left a stream behind: %v", err)
	}
}
