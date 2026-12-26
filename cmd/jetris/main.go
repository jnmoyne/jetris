package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"gioui.org/app"

	"jetris/internal/config"
	"jetris/internal/nativeui"
	natspkg "jetris/internal/nats"
	"jetris/internal/prefs"
	"jetris/internal/update"
)

// version is set by the release build, with -ldflags "-X main.version=<tag>".
var version = "dev"

func main() {
	cfg, noUpdateCheck := parseFlags()
	nativeui.SetVersion(version)

	names, selected, err := natspkg.ListContexts()
	if err != nil {
		log.Printf("warning: listing NATS contexts: %v", err)
	}
	a := nativeui.NewWithPicker(cfg, names, selected, load("server favorites", prefs.LoadFavorites))
	handling := load("handling tuning", prefs.LoadHandling)
	a.SetHandling(handling.DASMs, handling.ARRMs, handling.SDF, handling.DropGuardMs)
	a.SetKeymap(load("key bindings", prefs.LoadKeymap))
	a.SetPanels(load("panel switches", prefs.LoadPanels))
	a.SetVoice(load("voice settings", prefs.LoadVoice))
	if !noUpdateCheck {
		go checkForUpdate(a)
	}

	// Gio wants the main thread, for good, so the app runs beside it.
	go func() {
		if err := a.Run(context.Background()); err != nil {
			log.Printf("native UI error: %v", err)
		}
		a.Shutdown()
		os.Exit(0)
	}()
	go watchSignals(a)
	app.Main()
}

// load reads some of the preferences, which have defaults if it fails.
func load[T any](what string, read func() (T, error)) T {
	v, err := read()
	if err != nil {
		log.Printf("warning: loading %s: %v", what, err)
	}
	return v
}

// checkForUpdate tells the player, on screen and in the log, about a newer
// release.
func checkForUpdate(a *nativeui.App) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rel, newer, err := update.Check(ctx, version)
	if err != nil {
		log.Printf("update check: %v", err)
		return
	}
	if newer {
		log.Printf("Jetris %s is available (this is %s) — download it at %s", rel.Tag, version, rel.URL)
		a.NotifyUpdate(rel.Tag, rel.URL)
	}
}

func parseFlags() (cfg config.Config, noUpdateCheck bool) {
	flag.StringVar(&cfg.NATSContext, "context", "", "NATS context to preselect in the login screen's server browser")
	flag.StringVar(&cfg.NATSURL, "server", "", "NATS server URL to preselect in the login screen's server browser (overrides --context as the default choice)")
	flag.StringVar(&cfg.NATSUser, "user", "", "NATS username (used with --server)")
	flag.StringVar(&cfg.NATSPassword, "password", "", "NATS password (used with --server)")
	flag.StringVar(&cfg.PlayerName, "name", "", "player name: given here, the login screen skips itself and joins the selected server's lobby straight away")
	flag.StringVar(&cfg.ReplayGameID, "replay", "", "game ID whose replay to open on landing in the lobby (what a replay's share link carries); without --name the game watches under a dealt Watcher_ name, no login screen")
	flag.StringVar(&cfg.JoinGameID, "join", "", "ID of an open game to take a seat in on landing in the lobby (what a game's share link carries); without --name the login screen asks for one, and a blank name plays anonymously")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.BoolVar(&noUpdateCheck, "no-update-check", false, "skip the startup check for a newer release on GitHub")
	flag.Parse()
	applyPageParams(&cfg)

	if *showVersion {
		fmt.Printf("jetris %s\n", version)
		os.Exit(0)
	}
	return cfg, noUpdateCheck
}
