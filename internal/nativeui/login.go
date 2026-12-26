package nativeui

import (
	"cmp"
	"errors"
	"fmt"
	"image"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/prefs"
)

const (
	connTabBrowser = "browser" // NATS server browser
	connTabLAN     = "lan"     // LAN mode: host the embedded NATS server
)

// probeKeyLAN keys the embedded server's check in connProbes.
const probeKeyLAN = "lan"

// Browser section titles, also the keys of connSecClosed and connSecBtns.
const (
	secFavorites = "FAVORITES"
	secContexts  = "CONTEXTS"
	secCLI       = "COMMAND LINE"
)

// outdatedHint replaces the ping of an outdated favorite (prefs.Outdated).
const outdatedHint = "OUTDATED"

// connPanelH is fixed so that switching tabs never moves the Play button.
const (
	loginCardW = unit.Dp(560)
	connPanelH = unit.Dp(326)
)

// probeResult is one server probe's outcome: msg is the full line for the
// detail row, the rest feeds the browser rows.
type probeResult struct {
	ok      bool
	msg     string
	rtt     time.Duration
	players int // humans in the server's lobby
	agents  int // agents in it
	lobby   bool
}

// connEntry is one server row of the browser: a URL (a favorite or --server) or
// a NATS CLI context.
type connEntry struct {
	key    string // "url:<url>" or "ctx:<name>", also the probe key
	label  string
	detail string // second line: the URL, "" when unknown or same as label
	url    string
	ctx    string
	fav    int // index into a.favorites, -1 for other rows
	// named: label is a name someone gave the server (a favorite, a join link),
	// so the lobby header shows it.
	named bool
	// dialable is false for a URL this build cannot dial: greyed out, not
	// selectable.
	dialable bool
	// outdated marks a former official server (prefs.Outdated): never selected
	// automatically, and removed by the cleanup row.
	outdated bool
}

type connSection struct {
	title   string
	entries []connEntry
	hint    string // shown when there are no entries
	addRow  bool   // FAVORITES: ends with the add, cleanup and reset rows
}

func urlKey(url string) string  { return "url:" + url }
func ctxKey(name string) string { return "ctx:" + name }

func (a *App) layoutLogin(gtx C) D {
	submitted := a.loginBtn.Clicked(gtx)
	// A name that came with the connection (--name or ?player=) presses Play
	// once. Cleared first, so a failed connect stays here and quitting the
	// lobby does not rejoin.
	if a.autoLogin {
		a.autoLogin = false
		submitted = true
	}
	if editorsSubmitted(gtx, &a.loginEd, &a.connNameEd, &a.connHostEd, &a.connPortEd, &a.connWSPortEd, &a.connHTTPPortEd) {
		submitted = true
	}
	if a.pickerActive() {
		// The page just opened: probe every favorite, then sort them by ping.
		a.mu.Lock()
		fresh := !a.connRefreshed
		a.connRefreshed = true
		a.mu.Unlock()
		if fresh {
			a.refreshFavorites()
		}
		a.handleConnPage(gtx)
	}

	a.mu.Lock()
	collision := a.loginCollision
	loggingIn := a.loggingIn
	loginErr := a.loginErr
	a.mu.Unlock()

	if collision {
		if a.collisionYes.Clicked(gtx) {
			name := strings.TrimSpace(a.loginEd.Text())
			a.mu.Lock()
			a.loginCollision = false
			a.loggingIn = true
			a.mu.Unlock()
			go a.doLogin(name, true)
		}
		if a.collisionNo.Clicked(gtx) {
			a.mu.Lock()
			a.loginCollision = false
			a.mu.Unlock()
		}
	} else if submitted && !loggingIn && !a.connResetOpen {
		a.submitLogin()
	}

	screen := func(gtx C) D {
		return layout.Stack{}.Layout(gtx,
			layout.Expanded(a.loginBackdrop),
			layout.Stacked(func(gtx C) D {
				// The column scrolls, as a phone's keyboard leaves a third of the
				// height. With room to spare it is centred by its height of the
				// frame before (loginColH): a list row has no bottom to centre
				// against.
				gtx.Constraints.Min = gtx.Constraints.Max
				winH := gtx.Constraints.Max.Y
				return material.List(a.th, &a.loginList).Layout(gtx, 1, func(gtx C, _ int) D {
					column := func(gtx C) D { return a.loginColumn(gtx, collision, loggingIn, loginErr) }
					if a.loginColH == 0 {
						// Measure the column before first placing it. No input has
						// arrived yet for the two layouts to share.
						a.loginColH = measureWidget(gtx, column).Y
					}
					top := max(0, (winH-a.loginColH)/2)
					defer op.Offset(image.Pt(0, top)).Push(gtx.Ops).Pop()
					d := column(gtx)
					if d.Size.Y != a.loginColH {
						a.loginColH = d.Size.Y
						gtx.Execute(op.InvalidateCmd{})
					}
					d.Size.Y += top
					return d
				})
			}),
		)
	}
	if a.connResetOpen {
		return a.modalOver(gtx, screen, a.confirmResetOverlay)
	}
	return screen(gtx)
}

// loginColumn is the title, the card, the tagline and the update notice.
func (a *App) loginColumn(gtx C, collision, loggingIn bool, loginErr string) D {
	// A list draws its row at the left edge, so the row spans the window and
	// the column is offset within it.
	winW := gtx.Constraints.Max.X
	cardW := min(gtx.Dp(loginCardW), winW-gtx.Dp(12))
	gtx.Constraints.Max.X = cardW
	gtx.Constraints.Min.X = cardW
	defer op.Offset(image.Pt(max(0, (winW-cardW)/2), 0)).Push(gtx.Ops).Pop()
	d := layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			// On a compact screen, leave room for the version plate
			// (versionBadge).
			inset := layout.Inset{}
			if a.form.compact {
				inset.Right = unit.Dp(96)
			}
			return inset.Layout(gtx, func(gtx C) D {
				return layout.Center.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return natsLogo(gtx, 36) }),
						layout.Rigid(hSpacer(14)),
						layout.Rigid(a.pixel(unit.Sp(28), "JETRIS", colAccent).Layout),
						layout.Rigid(hSpacer(14)),
						layout.Rigid(func(gtx C) D { return natsLogo(gtx, 36) }),
					)
				})
			})
		}),
		layout.Rigid(spacer(14)),
		layout.Rigid(func(gtx C) D {
			return a.loginCard(gtx, func(gtx C) D {
				if collision {
					return a.loginCollisionContent(gtx)
				}
				return a.loginNormalContent(gtx, loggingIn, loginErr)
			})
		}),
		layout.Rigid(spacer(14)),
		layout.Rigid(a.loginTagline),
		layout.Rigid(a.updateNotice),
	)
	d.Size.X = winW
	return d
}

func (a *App) confirmResetOverlay(gtx C) D {
	return modalBox(gtx, 460, 22, colErr, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(13), "RESET FAVORITES?", colErr).Layout),
			layout.Rigid(spacer(10)),
			layout.Rigid(a.body("This will reset the favorites to the defaults", colFg)),
			layout.Rigid(a.body("and delete all the current favorites.", colFg)),
			layout.Rigid(spacer(6)),
			layout.Rigid(a.body("Are you sure you want to do that?", colFg)),
			layout.Rigid(spacer(16)),
			layout.Rigid(hRow(10,
				func(gtx C) D { return a.dangerButton(gtx, &a.connResetYes, "Yes, reset") },
				func(gtx C) D { return a.secondaryButton(gtx, &a.connResetNo, "Cancel") },
			)),
		)
	})
}

// updateNotice says a newer release exists and where to get it; nothing when
// none is known.
func (a *App) updateNotice(gtx C) D {
	tag, url := a.update()
	if tag == "" {
		return D{}
	}
	return layout.Inset{Top: unit.Dp(12)}.Layout(gtx, func(gtx C) D {
		// A flex hands its full-width minimum down, which would left-align both
		// lines.
		gtx.Constraints.Min.X = 0
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(9), "▲ UPDATE AVAILABLE · JETRIS "+plainVersion(tag), colGold).Layout),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.urlLine("Download it at ", url, colFg)),
		)
	})
}

// loginCard frames the form on a near-opaque panel, the backdrop showing
// faintly.
func (a *App) loginCard(gtx C, content layout.Widget) D {
	return hardShadow(gtx, func(gtx C) D {
		return widget.Border{Color: colAccent, Width: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
			return background(gtx, withAlpha(colBg, 0.93), func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.UniformInset(unit.Dp(18)).Layout(gtx, content)
			})
		})
	})
}

// submitLogin starts the async login, resolving the connection choice first in
// picker mode. UI goroutine.
func (a *App) submitLogin() {
	name := strings.TrimSpace(a.loginEd.Text())
	if name == "" {
		name = dealName(anonymousPrefix)
		a.loginEd.SetText(name)
	}
	if err := config.ValidatePlayerName(name); err != nil {
		a.setLoginErr(err.Error())
		return
	}
	if !a.pickerActive() {
		a.beginLogin()
		go a.doLogin(name, false)
		return
	}

	cfg, err := a.pickerConfig()
	if err != nil {
		a.setLoginErr(err.Error())
		return
	}
	// A named server keeps its name in the lobby header.
	favorite := ""
	if e, ok := a.connEntry(a.connSel); ok && !cfg.RunEmbedded && e.named {
		favorite = e.label
	}
	a.beginLogin()
	go a.doConnectAndLogin(name, cfg, favorite)
}

// beginLogin clears the error line and shows the login as running.
func (a *App) beginLogin() {
	a.mu.Lock()
	a.loginErr, a.loggingIn = "", true
	a.mu.Unlock()
}

// pickerConfig resolves the connection page into a config. UI goroutine.
func (a *App) pickerConfig() (config.Config, error) {
	if a.connTab != connTabLAN {
		return a.entryConfig(a.connSel)
	}
	cfg := a.baseConfig()
	cfg.RunEmbedded = true
	var err error
	if cfg.EmbeddedName, err = a.pickerName(); err != nil {
		return cfg, err
	}
	if cfg.EmbeddedHost, err = a.pickerHost(); err != nil {
		return cfg, err
	}
	cfg.EmbeddedPort, cfg.EmbeddedWSPort, cfg.EmbeddedHTTPPort, err = a.pickerPorts()
	return cfg, err
}

// baseConfig is connCfg without its server: --user and --password carry over to
// the server picked.
func (a *App) baseConfig() config.Config {
	cfg := a.connCfg
	cfg.NATSURL, cfg.NATSContext, cfg.RunEmbedded = "", "", false
	cfg.EmbeddedHost, cfg.EmbeddedPort, cfg.EmbeddedWSPort, cfg.EmbeddedHTTPPort, cfg.EmbeddedName = "", 0, 0, 0, ""
	return cfg
}

// entryConfig is the config that dials browser entry key.
func (a *App) entryConfig(key string) (config.Config, error) {
	cfg := a.baseConfig()
	e, ok := a.connEntry(key)
	if !ok {
		// A URL this build cannot dial is listed but never selected: say so.
		if u := a.connCfg.NATSURL; u != "" && !dialable(u) {
			return cfg, errors.New(u + ": " + undialableErr)
		}
		return cfg, errors.New("select a server in the browser (or add one to your favorites)")
	}
	if !e.dialable {
		return cfg, errors.New(undialableErr + " — pick another server")
	}
	if e.url != "" {
		cfg.NATSURL = e.url
	} else {
		cfg.NATSContext = e.ctx
	}
	return cfg, nil
}

// lanNameMax bounds the LAN server's name, which rides in the join link's QR
// code.
const lanNameMax = 64

// pickerName reads the LAN tab's Name field; "" means the default name.
func (a *App) pickerName() (string, error) {
	name := strings.TrimSpace(a.connNameEd.Text())
	if len(name) > lanNameMax {
		return "", fmt.Errorf("keep the server name under %d characters", lanNameMax)
	}
	return name, nil
}

// pickerHost reads the LAN tab's IP field, the address Jetris advertises and
// dials (the server listens on every interface). "" means detect it at connect
// time.
func (a *App) pickerHost() (string, error) {
	host := strings.TrimSpace(a.connHostEd.Text())
	// Catch a pasted URL. Colons are legal in an IPv6 literal only.
	if net.ParseIP(host) == nil && strings.ContainsAny(host, " \t/:@") {
		return "", errors.New("enter a valid IP address or host name (no scheme or port)")
	}
	return host, nil
}

// portField parses one port editor: empty means def; what names the port in the
// error.
func portField(ed *widget.Editor, def int, what string) (int, error) {
	text := strings.TrimSpace(ed.Text())
	if text == "" {
		return def, nil
	}
	port, err := strconv.Atoi(text)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("enter a valid %s port number (1-65535)", what)
	}
	return port, nil
}

// pickerPorts reads the LAN tab's three ports, which must differ.
func (a *App) pickerPorts() (nats, ws, http int, err error) {
	if nats, err = portField(&a.connPortEd, config.DefaultEmbeddedPort, "NATS"); err != nil {
		return
	}
	if ws, err = portField(&a.connWSPortEd, config.DefaultEmbeddedWSPort, "WebSocket"); err != nil {
		return
	}
	if http, err = portField(&a.connHTTPPortEd, config.DefaultEmbeddedHTTPPort, "HTTP"); err != nil {
		return
	}
	err = distinctPorts(nats, ws, http)
	return
}

func distinctPorts(nats, ws, http int) error {
	if nats == ws || nats == http || ws == http {
		return errors.New("the NATS, WebSocket and HTTP ports must all differ")
	}
	return nil
}

// pickerAddr is the NATS "<ip>:<port>" the LAN tab advertises.
func (a *App) pickerAddr() string { return a.fieldsAddr(&a.connPortEd, config.DefaultEmbeddedPort) }

// pickerHTTPAddr is pickerAddr for the browser build's page.
func (a *App) pickerHTTPAddr() string {
	return a.fieldsAddr(&a.connHTTPPortEd, config.DefaultEmbeddedHTTPPort)
}

// fieldsAddr joins the IP field and a port field. One that is empty or not yet
// valid falls back to the detected address, or to the default port def.
func (a *App) fieldsAddr(portEd *widget.Editor, def int) string {
	host, err := a.pickerHost()
	if err != nil || host == "" {
		host = a.lanIP
	}
	port, err := portField(portEd, def, "")
	if err != nil {
		port = def
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func (a *App) setLoginErr(msg string) {
	a.mu.Lock()
	a.loginErr = msg
	a.mu.Unlock()
}

// loginNormalContent is the name entry, the connection page and Play.
func (a *App) loginNormalContent(gtx C, loggingIn bool, loginErr string) D {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			// A share link without a name: say which game Play joins.
			id := a.linkedJoinGame()
			if id == "" {
				return D{}
			}
			l := material.Body1(a.th, "You're about to join game "+shortID(id)+". Type a name, or leave it blank to play anonymously.")
			l.Color = colNATSGreen
			return layout.Inset{Bottom: unit.Dp(12)}.Layout(gtx, l.Layout)
		}),
		layout.Rigid(a.header("YOUR NAME")),
		layout.Rigid(func(gtx C) D {
			return a.editorBox(gtx, &a.loginEd, "Enter your name")
		}),
		layout.Rigid(spacer(4)),
		layout.Rigid(a.body("No spaces, dots, or wildcards; max 32 characters. Blank gets you a random one.", colMuted)),
		layout.Rigid(spacer(14)),
		layout.Rigid(func(gtx C) D {
			if a.pickerActive() {
				return a.connPage(gtx)
			}
			return D{}
		}),
		layout.Rigid(spacer(16)),
		layout.Rigid(func(gtx C) D {
			label := "PLAY"
			if loggingIn {
				label = "CONNECTING…"
			}
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			return a.bigAttractButton(gtx, &a.loginBtn, label)
		}),
		layout.Rigid(func(gtx C) D {
			if loginErr == "" {
				return D{}
			}
			return layout.Inset{Top: unit.Dp(10)}.Layout(gtx, a.body(loginErr, colErr))
		}),
	)
}

func (a *App) loginCollisionContent(gtx C) D {
	return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			l := material.Body1(a.th, "That name is already in use. Join anyway?")
			l.Color = colFg
			return l.Layout(gtx)
		}),
		layout.Rigid(spacer(12)),
		layout.Rigid(func(gtx C) D {
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(func(gtx C) D { return a.primaryButton(gtx, &a.collisionYes, "Yes, join") }),
				layout.Rigid(hSpacer(10)),
				layout.Rigid(func(gtx C) D { return a.secondaryButton(gtx, &a.collisionNo, "Cancel") }),
			)
		}),
	)
}

// connSections builds the browser tree. COMMAND LINE shows only while --server
// names a URL that is not a favorite.
func (a *App) connSections() []connSection {
	favs := connSection{title: secFavorites, addRow: true, hint: "no favorites yet — add a NATS URL below"}
	for _, i := range a.favoriteIndices() {
		f := a.favorites[i]
		detail := f.URL
		if detail == f.Label {
			detail = ""
		}
		favs.entries = append(favs.entries, connEntry{key: urlKey(f.URL), label: f.Label, detail: detail, url: f.URL, fav: i, named: true, dialable: dialable(f.URL), outdated: prefs.Outdated(f.URL)})
	}
	ctxs := connSection{title: secContexts, hint: "no NATS CLI contexts on this machine (nats context add …)"}
	for _, name := range a.connContexts {
		label := name
		if name == a.connSelected {
			// Worded so it is not confused with the browser's selection.
			label += " (nats CLI current)"
		}
		ctxs.entries = append(ctxs.entries, connEntry{key: ctxKey(name), label: label, detail: a.connCtxURLs[name], ctx: name, fav: -1, dialable: true})
	}
	sections := []connSection{favs, ctxs}
	if url := a.connCfg.NATSURL; url != "" && !a.isFavorite(url) {
		// The link that brought the URL may also have named the server
		// (?name=).
		label, named := "--server", false
		if a.connCfg.ServerLabel != "" {
			label, named = a.connCfg.ServerLabel, true
		}
		sections = append(sections, connSection{title: secCLI, entries: []connEntry{
			{key: urlKey(url), label: label, detail: url, url: url, fav: -1, named: named, dialable: dialable(url)},
		}})
	}
	return sections
}

func (a *App) connEntry(key string) (connEntry, bool) {
	for _, sec := range a.connSections() {
		for _, e := range sec.entries {
			if e.key == key {
				return e, true
			}
		}
	}
	return connEntry{}, false
}

func (a *App) isFavorite(url string) bool {
	return slices.ContainsFunc(a.favorites, func(f prefs.Favorite) bool { return f.URL == url })
}

// clickable returns key's widget from m, creating it on first use.
func clickable(m map[string]*widget.Clickable, key string) *widget.Clickable {
	b, ok := m[key]
	if !ok {
		b = &widget.Clickable{}
		m[key] = b
	}
	return b
}

// handleConnPage dispatches the connection page's clicks, before the frame is
// drawn.
func (a *App) handleConnPage(gtx C) {
	a.applyRefreshRound()
	if a.connTabBtns[0].Clicked(gtx) {
		a.connTab = connTabBrowser
	}
	if a.connTabBtns[1].Clicked(gtx) {
		a.connTab = connTabLAN
	}
	for _, sec := range a.connSections() {
		if clickable(a.connSecBtns, sec.title).Clicked(gtx) {
			a.connSecClosed[sec.title] = !a.connSecClosed[sec.title]
		}
		for _, e := range sec.entries {
			if e.dialable && clickable(a.connRowBtns, e.key).Clicked(gtx) {
				a.connSel = e.key
				a.connPicked = true // the refresh round leaves the player's own pick be
				a.setLoginErr("")
				a.probeRow(e.key)
			}
			if e.fav >= 0 && clickable(a.connDelBtns, e.key).Clicked(gtx) {
				a.deleteFavorite(e.fav)
			}
		}
	}
	if a.connAddRowBtn.Clicked(gtx) {
		a.connAddOpen = true
		a.connAddScroll = true
		a.connSecClosed[secFavorites] = false
		gtx.Execute(key.FocusCmd{Tag: &a.connAddURLEd})
	}
	add := a.connAddBtn.Clicked(gtx)
	if editorsSubmitted(gtx, &a.connAddLabelEd, &a.connAddURLEd) || add {
		a.addFavorite()
	}
	if a.connAddCancel.Clicked(gtx) {
		a.closeAddForm()
	}
	if a.connCleanupBtn.Clicked(gtx) {
		a.removeOutdatedFavorites()
	}
	if a.connResetRowBtn.Clicked(gtx) {
		a.connResetOpen = true
	}
	if a.connResetYes.Clicked(gtx) {
		a.connResetOpen = false
		a.resetFavorites()
	}
	if a.connResetNo.Clicked(gtx) {
		a.connResetOpen = false
	}

	if a.connRefreshAll.Clicked(gtx) && a.connTab == connTabBrowser {
		a.refreshAll()
	}
	if a.connCheckBtn.Clicked(gtx) && a.connTab == connTabLAN {
		a.probeRow(probeKeyLAN)
	}
}

// probeRow probes key, a browser row or probeKeyLAN, unless a probe of it is
// already running. UI goroutine.
func (a *App) probeRow(key string) {
	a.mu.Lock()
	running := a.connProbing[key]
	a.mu.Unlock()
	if running {
		return
	}
	var (
		cfg config.Config
		err error
	)
	if key == probeKeyLAN {
		cfg, err = a.pickerConfig()
	} else {
		cfg, err = a.entryConfig(key)
	}
	if err != nil {
		a.setLoginErr(err.Error())
		return
	}
	a.setLoginErr("")
	a.mu.Lock()
	a.connProbing[key] = true
	delete(a.connProbes, key)
	a.mu.Unlock()
	go a.doCheckConn(key, cfg)
}

// refreshFavorites probes every dialable favorite as one round when the
// connection page opens.
func (a *App) refreshFavorites() {
	var keys []string
	for _, f := range a.favorites {
		if dialable(f.URL) {
			keys = append(keys, urlKey(f.URL))
		}
	}
	a.connPicked = false // let the round select the fastest
	a.startRound(keys)
}

// refreshAll probes every dialable row as one round, leaving the player's
// selection alone.
func (a *App) refreshAll() {
	var keys []string
	for _, sec := range a.connSections() {
		for _, e := range sec.entries {
			if e.dialable {
				keys = append(keys, e.key)
			}
		}
	}
	a.startRound(keys)
}

// startRound probes keys as one refresh round; doCheckConn sets connRoundDone
// on its last result. A key already being probed counts too.
func (a *App) startRound(keys []string) {
	a.mu.Lock()
	a.connRound = make(map[string]bool, len(keys))
	for _, k := range keys {
		a.connRound[k] = true
	}
	a.connRoundDone = false
	a.mu.Unlock()
	for _, k := range keys {
		a.probeRow(k)
	}
}

func (a *App) roundRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.connRound) > 0
}

// applyRefreshRound acts on a finished round, on the UI goroutine: it sorts the
// favorites and selects the fastest, unless the player picked a row meanwhile
// or the selection is a context or --server. An outdated server is never
// picked: just after a move it may still answer, as fast as its successor.
func (a *App) applyRefreshRound() {
	a.mu.Lock()
	done := a.connRoundDone
	a.connRoundDone = false
	probes := maps.Clone(a.connProbes)
	a.mu.Unlock()
	if !done {
		return
	}
	a.favOrder = favoriteOrder(a.favorites, probes)
	if a.connPicked {
		return
	}
	if e, ok := a.connEntry(a.connSel); ok && e.fav < 0 {
		return
	}
	for _, i := range a.favOrder {
		key := urlKey(a.favorites[i].URL)
		if p := probes[key]; p.ok && !prefs.Outdated(a.favorites[i].URL) {
			a.connSel = key
			return
		}
	}
}

// favoriteOrder is the display order after a refresh round, as indices into
// favs: reachable by ping, then failed, then outdated, then undialable. Ties
// keep the list's order.
func favoriteOrder(favs []prefs.Favorite, probes map[string]probeResult) []int {
	rank := func(i int) (int, time.Duration) {
		f := favs[i]
		if !dialable(f.URL) {
			return 3, 0
		}
		if prefs.Outdated(f.URL) {
			return 2, 0
		}
		if p, ok := probes[urlKey(f.URL)]; ok && p.ok {
			return 0, p.rtt
		}
		return 1, 0
	}
	order := indices(len(favs))
	slices.SortStableFunc(order, func(x, y int) int {
		rx, tx := rank(x)
		ry, ty := rank(y)
		return cmp.Or(cmp.Compare(rx, ry), cmp.Compare(tx, ty))
	})
	return order
}

// indices is 0, 1, … n-1.
func indices(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// favoriteIndices is the last round's order while it still fits the list, the
// list's own otherwise.
func (a *App) favoriteIndices() []int {
	if len(a.favOrder) == len(a.favorites) {
		return a.favOrder
	}
	return indices(len(a.favorites))
}

// addFavorite bookmarks the add form's URL and selects it. A URL already
// bookmarked is only selected.
func (a *App) addFavorite() {
	url := strings.TrimSpace(a.connAddURLEd.Text())
	label := strings.TrimSpace(a.connAddLabelEd.Text())
	if url == "" {
		a.setLoginErr("enter the NATS URL to add (nats://host:4222)")
		return
	}
	if strings.ContainsAny(url, " \t") {
		a.setLoginErr("a NATS URL cannot contain spaces")
		return
	}
	if !dialable(url) {
		a.setLoginErr(undialableErr + " (" + addURLHint + ")")
		return
	}
	if a.isFavorite(url) {
		a.connSel = urlKey(url)
		a.closeAddForm()
		return
	}
	if label == "" {
		label = strings.TrimPrefix(strings.TrimPrefix(url, "nats://"), "tls://")
	}
	a.favorites = append(a.favorites, prefs.Favorite{Label: label, URL: url})
	a.connSel = urlKey(url)
	a.closeAddForm()
	a.persistFavorites()
}

func (a *App) deleteFavorite(i int) {
	if i < 0 || i >= len(a.favorites) {
		return
	}
	key := urlKey(a.favorites[i].URL)
	a.favorites = append(a.favorites[:i:i], a.favorites[i+1:]...)
	if a.connSel == key {
		a.connSel = a.firstDialableEntry()
	}
	a.persistFavorites()
}

// firstDialableEntry is the key of the first row that can be selected
// automatically, or "".
func (a *App) firstDialableEntry() string {
	for _, sec := range a.connSections() {
		for _, e := range sec.entries {
			if e.dialable && !e.outdated {
				return e.key
			}
		}
	}
	return ""
}

func (a *App) outdatedCount() int {
	n := 0
	for _, f := range a.favorites {
		if prefs.Outdated(f.URL) {
			n++
		}
	}
	return n
}

// removeOutdatedFavorites drops the outdated favorites, moving the selection if
// it was one of them.
func (a *App) removeOutdatedFavorites() {
	var n int
	a.favorites, n = prefs.RemoveOutdated(a.favorites)
	if n == 0 {
		return
	}
	if _, ok := a.connEntry(a.connSel); !ok {
		a.connSel = a.firstDialableEntry()
	}
	a.persistFavorites()
}

// resetFavorites restores the fresh-install favorites. The selection stays if
// its row still exists and can be dialed.
func (a *App) resetFavorites() {
	a.favorites = prefs.DefaultFavorites()
	a.closeAddForm()
	if e, ok := a.connEntry(a.connSel); !ok || !e.dialable {
		a.connSel = a.firstDialableFavorite()
	}
	a.persistFavorites()
}

// persistFavorites saves the favorites. On failure the list still works for
// this session.
func (a *App) persistFavorites() {
	a.favOrder = nil // back to the list's own order until the next round
	if a.favSave == nil {
		return
	}
	msg := ""
	// Never nil: an emptied list must save as [].
	if err := a.favSave(append([]prefs.Favorite{}, a.favorites...)); err != nil {
		msg = "couldn't save favorites: " + err.Error()
	}
	a.setLoginErr(msg)
}

// loginTagline breaks after "made with" where the card cannot hold it on one
// line, rather than let Gio split "JetStream" mid-word.
func (a *App) loginTagline(gtx C) D {
	const lead = "peer to peer · made with "
	tag := func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.natsTag(18, 9)),
			layout.Rigid(a.pixel(unit.Sp(9), " JetStream", colAccent).Layout),
		)
	}
	// 30 dp covers the "N" chip and the gaps.
	want := a.pixelWidth(gtx, unit.Sp(9), lead+"NATS.io JetStream") + gtx.Dp(30)
	return layout.Center.Layout(gtx, func(gtx C) D {
		if want <= gtx.Constraints.Max.X {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(a.pixel(unit.Sp(9), lead, colMuted).Layout),
				layout.Rigid(tag),
			)
		}
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(9), "peer to peer · made with", colMuted).Layout),
			layout.Rigid(spacer(4)),
			layout.Rigid(tag),
		)
	})
}

func (a *App) closeAddForm() {
	a.connAddOpen = false
	a.connAddLabelEd.SetText("")
	a.connAddURLEd.SetText("")
}

// connPage is the two tabs over the active one's panel.
func (a *App) connPage(gtx C) D {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.header("CONNECT TO")),
		layout.Rigid(func(gtx C) D {
			// Short names where the full ones do not fit: a squeezed chip wraps
			// its label.
			browser, lan := "NATS SERVER BROWSER", "LAN PARTY MODE (EMBEDDED NATS SERVER)"
			if a.pixelWidth(gtx, unit.Sp(8), browser+lan)+gtx.Dp(52) > gtx.Constraints.Max.X {
				browser, lan = "SERVER BROWSER", "LAN PARTY MODE"
			}
			kids := []layout.FlexChild{layout.Rigid(func(gtx C) D {
				return a.tabChip(gtx, &a.connTabBtns[0], browser, a.connTab == connTabBrowser)
			})}
			if embeddedAvailable {
				kids = append(kids, layout.Rigid(hSpacer(4)), layout.Rigid(func(gtx C) D {
					return a.tabChip(gtx, &a.connTabBtns[1], lan, a.connTab == connTabLAN)
				}))
			}
			return layout.Flex{Alignment: layout.End}.Layout(gtx, kids...)
		}),
		layout.Rigid(func(gtx C) D {
			return widget.Border{Color: colAccent, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
				return background(gtx, colPanel, func(gtx C) D {
					gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, gtx.Dp(connPanelH)))
					return layout.UniformInset(unit.Dp(10)).Layout(gtx, func(gtx C) D {
						if a.connTab == connTabLAN {
							return a.lanTab(gtx)
						}
						return a.browserTab(gtx)
					})
				})
			})
		}),
	)
}

// tabChip is one tab, sitting on its panel's top border. The lobby's tabs use
// it too.
func (a *App) tabChip(gtx C, btn *widget.Clickable, label string, active bool) D {
	bg, fg, border := colPanel, colMuted, colBorder
	if active {
		bg, fg, border = colAccent, colBg, colAccent
	}
	return material.Clickable(gtx, btn, func(gtx C) D {
		return widget.Border{Color: border, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
			return background(gtx, bg, func(gtx C) D {
				return layout.Inset{Top: unit.Dp(8), Bottom: unit.Dp(8), Left: unit.Dp(10), Right: unit.Dp(10)}.Layout(gtx,
					a.pixel(unit.Sp(8), label, fg).Layout)
			})
		})
	})
}

// browserTab is the server list, the selected server and its probe state.
func (a *App) browserTab(gtx C) D {
	a.mu.Lock()
	probes, probing := maps.Clone(a.connProbes), maps.Clone(a.connProbing)
	a.mu.Unlock()

	rows := []layout.Widget{a.refreshAllRow(a.roundRunning())}
	for _, sec := range a.connSections() {
		rows = append(rows, a.sectionRow(sec))
		if a.connSecClosed[sec.title] {
			continue
		}
		if len(sec.entries) == 0 {
			rows = append(rows, a.hintRow(sec.hint))
		}
		for _, e := range sec.entries {
			rows = append(rows, a.entryRow(e, probes, probing))
		}
		if sec.addRow {
			if n := a.outdatedCount(); n > 0 {
				txt := fmt.Sprintf("Remove %d outdated servers", n)
				if n == 1 {
					txt = "Remove 1 outdated server"
				}
				rows = append(rows, a.actionRow(&a.connCleanupBtn, txt, colWarn, 6))
			}
			if a.connAddOpen {
				if a.connAddScroll {
					// The form just opened, perhaps below the visible window.
					a.connBrowserLst.ScrollTo(len(rows))
					a.connAddScroll = false
				}
				rows = append(rows, a.addForm)
			} else {
				rows = append(rows, a.actionRow(&a.connAddRowBtn, "+ Add a NATS URL…", colNATSGreen, 6))
			}
			rows = append(rows, a.actionRow(&a.connResetRowBtn, "Reset favorites…", colMuted, 8))
		}
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Flexed(1, func(gtx C) D {
			return widget.Border{Color: colBorder, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
				return background(gtx, colBg, func(gtx C) D {
					gtx.Constraints.Min = gtx.Constraints.Max
					return material.List(a.th, &a.connBrowserLst).Layout(gtx, len(rows), func(gtx C, i int) D {
						return rows[i](gtx)
					})
				})
			})
		}),
		layout.Rigid(spacer(6)),
		layout.Rigid(a.connSelectedLine),
		layout.Rigid(spacer(6)),
		layout.Rigid(func(gtx C) D { return a.connStatusLine(gtx, a.connSel) }),
	)
}

// connSelectedLine names the server Play will use, as its row may be scrolled
// out of view or its section collapsed.
func (a *App) connSelectedLine(gtx C) D {
	tag, tagBg, label, labelCol, detail := "SELECTED", colAccent, "", colAccent, ""
	if e, ok := a.connEntry(a.connSel); ok {
		label, detail = selectionCaption(e)
	} else {
		tag, tagBg, label, labelCol = "NOTHING SELECTED", colWarn, "click a server above", colMuted
	}
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return background(gtx, tagBg, func(gtx C) D {
				return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx,
					a.pixel(unit.Sp(8), tag, colBg).Layout)
			})
		}),
		layout.Rigid(hSpacer(8)),
		layout.Rigid(a.body(label, labelCol)),
		layout.Flexed(1, func(gtx C) D {
			if detail == "" {
				return D{}
			}
			l := material.Body2(a.th, " · "+detail)
			l.Color = colMuted
			l.MaxLines = 1
			return l.Layout(gtx)
		}),
	)
}

// selectionCaption words e for the SELECTED line.
func selectionCaption(e connEntry) (label, detail string) {
	switch {
	case e.ctx != "":
		return "context " + e.ctx, e.detail
	case !e.named:
		return e.url, "from --server"
	}
	return e.label, e.detail
}

func (a *App) sectionRow(sec connSection) layout.Widget {
	return func(gtx C) D {
		arrow := "▼ "
		if a.connSecClosed[sec.title] {
			arrow = "▶ "
		}
		return material.Clickable(gtx, clickable(a.connSecBtns, sec.title), func(gtx C) D {
			return background(gtx, colPanel, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(8), Right: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(a.body(arrow, colAccent)),
						layout.Rigid(a.pixel(unit.Sp(9), sec.title, colAccent).Layout),
						layout.Rigid(a.pixel(unit.Sp(8), fmt.Sprintf("  (%d)", len(sec.entries)), colMuted).Layout),
					)
				})
			})
		})
	}
}

// entryRow is one server: its name over its URL, the last probe's readout, and
// a delete button for favorites.
func (a *App) entryRow(e connEntry, probes map[string]probeResult, probing map[string]bool) layout.Widget {
	return func(gtx C) D {
		selected := e.key == a.connSel
		bg, labelCol, detailCol, delCol := colBg, colFg, colMuted, colErr
		if selected {
			bg, labelCol, detailCol, delCol = colAccent, colBg, withAlpha(colBg, 0.7), colBg
		}
		if !e.dialable {
			// Not a button at all: only its ✕ works.
			labelCol, detailCol = colMuted, withAlpha(colMuted, 0.6)
		}
		rowButton := func(gtx C, w layout.Widget) D {
			if !e.dialable {
				return w(gtx)
			}
			return material.Clickable(gtx, clickable(a.connRowBtns, e.key), w)
		}
		return background(gtx, bg, func(gtx C) D {
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx C) D {
					return rowButton(gtx, func(gtx C) D {
						gtx.Constraints.Min.X = gtx.Constraints.Max.X
						return layout.Inset{Top: unit.Dp(5), Bottom: unit.Dp(5), Left: unit.Dp(28), Right: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
							nameCol := func(gtx C) D {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(a.body(e.label, labelCol)),
									layout.Rigid(func(gtx C) D {
										if e.detail == "" {
											return D{}
										}
										l := material.Caption(a.th, e.detail)
										l.Color, l.MaxLines = detailCol, 1
										return l.Layout(gtx)
									}),
								)
							}
							txt, col := probeSummary(probes[e.key], probing[e.key])
							if !e.dialable {
								txt, col = undialableHint, withAlpha(colMuted, 0.8)
							}
							if e.outdated {
								// Explains why it is probably OFFLINE and what
								// the cleanup row is about.
								txt, col = outdatedHint, colWarn
							}
							if txt == "" {
								return nameCol(gtx)
							}
							summary := func(gtx C) D {
								lbl := a.pixel(unit.Sp(8), txt, col).Layout
								if !selected {
									return lbl(gtx)
								}
								return background(gtx, colBg, func(gtx C) D {
									return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3), Left: unit.Dp(5), Right: unit.Dp(5)}.Layout(gtx, lbl)
								})
							}
							// The readout goes under the name where both do not
							// fit on one line. Beside a flexed name it would
							// take its width first and leave the name one
							// letter per line.
							if a.bodyWidth(gtx, e.label)+gtx.Dp(16)+a.pixelWidth(gtx, unit.Sp(8), txt) <= gtx.Constraints.Max.X {
								return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
									layout.Flexed(1, nameCol),
									layout.Rigid(func(gtx C) D {
										return layout.Inset{Left: unit.Dp(8)}.Layout(gtx, summary)
									}),
								)
							}
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(nameCol),
								layout.Rigid(func(gtx C) D {
									return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, summary)
								}),
							)
						})
					})
				}),
				layout.Rigid(func(gtx C) D {
					if e.fav < 0 {
						return D{}
					}
					return material.Clickable(gtx, clickable(a.connDelBtns, e.key), func(gtx C) D {
						return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(8), Right: unit.Dp(10)}.Layout(gtx,
							a.pixel(unit.Sp(9), "✕", delCol).Layout)
					})
				}),
			)
		})
	}
}

// refreshAllRow heads the list, and is not a button while a round is running.
func (a *App) refreshAllRow(busy bool) layout.Widget {
	return func(gtx C) D {
		txt, col := "Refresh all servers", colNATSGreen
		if busy {
			txt, col = "Refreshing all servers…", colMuted
		}
		row := func(gtx C) D {
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(10), Right: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(glyphWidget(glyphCW, 10, col)),
					layout.Rigid(hSpacer(7)),
					layout.Rigid(a.body(txt, col)),
				)
			})
		}
		if busy {
			return row(gtx)
		}
		return material.Clickable(gtx, &a.connRefreshAll, row)
	}
}

func (a *App) hintRow(txt string) layout.Widget {
	return func(gtx C) D {
		return layout.Inset{Top: unit.Dp(5), Bottom: unit.Dp(5), Left: unit.Dp(28), Right: unit.Dp(8)}.Layout(gtx, a.body(txt, colMuted))
	}
}

// actionRow is a line of the list that acts when clicked.
func (a *App) actionRow(btn *widget.Clickable, txt string, col colorN, bottom unit.Dp) layout.Widget {
	return func(gtx C) D {
		return material.Clickable(gtx, btn, func(gtx C) D {
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			return layout.Inset{Top: unit.Dp(6), Bottom: bottom, Left: unit.Dp(28), Right: unit.Dp(8)}.Layout(gtx, a.body(txt, col))
		})
	}
}

func (a *App) addForm(gtx C) D {
	return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(8), Left: unit.Dp(28), Right: unit.Dp(10)}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.labeledEditor("Label:", colMuted, &a.connAddLabelEd, "optional")),
			layout.Rigid(spacer(6)),
			layout.Rigid(a.labeledEditor("URL:", colMuted, &a.connAddURLEd, addURLHint)),
			layout.Rigid(spacer(8)),
			layout.Rigid(func(gtx C) D {
				return layout.Flex{}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return a.primaryButton(gtx, &a.connAddBtn, "Add to favorites") }),
					layout.Rigid(hSpacer(8)),
					layout.Rigid(func(gtx C) D { return a.secondaryButton(gtx, &a.connAddCancel, "Cancel") }),
				)
			}),
		)
	})
}

// probeSummary is a row's inline readout, such as "12 ms · 3 players · 1
// agent".
func probeSummary(p probeResult, probing bool) (string, colorN) {
	switch {
	case probing:
		return "refreshing…", colMuted
	case p.msg == "":
		return "", colMuted
	case !p.ok:
		return "OFFLINE", colErr
	}
	online := "no lobby"
	if p.lobby {
		online = headCount(p.players, p.agents)
	}
	return formatRTT(p.rtt) + " · " + online, colGo
}

// headCount words a lobby's population: "3 players · 1 agent", "1 player",
// "nobody".
func headCount(players, agents int) string {
	if players+agents == 0 {
		return "nobody"
	}
	plural := func(n int, word string) string {
		if n == 1 {
			return "1 " + word
		}
		return fmt.Sprintf("%d %ss", n, word)
	}
	if agents == 0 {
		return plural(players, "player")
	}
	return plural(players, "player") + " · " + plural(agents, "agent")
}

func playersText(players, agents int, lobby bool) string {
	if !lobby {
		return "no lobby yet"
	}
	return headCount(players, agents) + " online"
}

func (a *App) lanTab(gtx C) D {
	portBox := func(ed *widget.Editor, def int) layout.Widget {
		return a.fixedEditor(64, ed, strconv.Itoa(def))
	}
	a.mu.Lock()
	probing := a.connProbing[probeKeyLAN]
	a.mu.Unlock()
	checkLabel := "Check embedded server"
	if probing {
		checkLabel = "Checking…"
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.body("Host a game on your own network: Jetris runs a JetStream-enabled NATS server inside this window, serves the browser version to the phones on it, and plays on it.", colMuted)),
		layout.Rigid(spacer(8)),
		layout.Rigid(a.labeledEditor("Name:", colFg, &a.connNameEd, config.DefaultEmbeddedName)),
		layout.Rigid(spacer(6)),
		// Editable, as the detected IP may not be the one friends can reach on a
		// multi-homed or VPN'd machine.
		layout.Rigid(a.labeledEditor("IP:", colFg, &a.connHostEd, a.lanIP)),
		layout.Rigid(spacer(6)),
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(a.body("Ports — NATS:", colFg)),
				layout.Rigid(hSpacer(6)),
				layout.Rigid(portBox(&a.connPortEd, config.DefaultEmbeddedPort)),
				layout.Rigid(hSpacer(10)),
				layout.Rigid(a.body("WebSocket:", colFg)),
				layout.Rigid(hSpacer(6)),
				layout.Rigid(portBox(&a.connWSPortEd, config.DefaultEmbeddedWSPort)),
				layout.Rigid(hSpacer(10)),
				layout.Rigid(a.body("HTTP:", colFg)),
				layout.Rigid(hSpacer(6)),
				layout.Rigid(portBox(&a.connHTTPPortEd, config.DefaultEmbeddedHTTPPort)),
			)
		}),
		layout.Rigid(spacer(6)),
		layout.Rigid(a.urlLine("Browsers open ", "https://"+a.pickerHTTPAddr(), colNATSGreen)),
		layout.Rigid(a.urlLine("Desktop builds and agents dial ", "nats://"+a.pickerAddr(), colNATSGreen)),
		layout.Rigid(a.body("The lobby shows the page as a QR code to scan · data in ./"+config.EmbeddedStoreDir, colMuted)),
		layout.Flexed(1, func(gtx C) D { return D{Size: gtx.Constraints.Min} }),
		// The row keeps the button at its content width.
		layout.Rigid(hRow(0, func(gtx C) D { return a.secondaryButton(gtx, &a.connCheckBtn, checkLabel) })),
		layout.Rigid(spacer(6)),
		layout.Rigid(func(gtx C) D { return a.connStatusLine(gtx, probeKeyLAN) }),
	)
}

// urlLine is a URL after its muted label.
func (a *App) urlLine(label, url string, col colorN) layout.Widget {
	return func(gtx C) D {
		return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
			layout.Rigid(a.body(label, colMuted)),
			layout.Rigid(a.body(url, col)),
		)
	}
}

// connStatusLine is key's probe state: running, the result, or a hint when it
// was never probed.
func (a *App) connStatusLine(gtx C, key string) D {
	a.mu.Lock()
	res, has := a.connProbes[key]
	probing := a.connProbing[key]
	a.mu.Unlock()

	msg, col := "", colMuted
	switch {
	case probing:
		msg = "Connecting and measuring the core NATS ping…"
	case has:
		msg, col = res.msg, colErr
		if res.ok {
			col = colGo
		}
	case key == probeKeyLAN:
		msg = "Starts the servers on the three ports and pings them over the address above."
	default:
		msg = "Click a server (or Refresh all servers) to measure the core NATS ping and count who's in its lobby."
	}
	return a.body(msg, col)(gtx)
}

// labeledEditor is an editor across the row, after its label.
func (a *App) labeledEditor(label string, col colorN, ed *widget.Editor, hint string) layout.Widget {
	return func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.body(label, col)),
			layout.Rigid(hSpacer(6)),
			layout.Flexed(1, func(gtx C) D { return a.editorBox(gtx, ed, hint) }),
		)
	}
}

// fixedEditor is an editor w wide.
func (a *App) fixedEditor(w unit.Dp, ed *widget.Editor, hint string) layout.Widget {
	return func(gtx C) D {
		gtx.Constraints.Max.X = gtx.Dp(w)
		gtx.Constraints.Min.X = gtx.Constraints.Max.X
		return a.editorBox(gtx, ed, hint)
	}
}

func (a *App) editorBox(gtx C, ed *widget.Editor, hint string) D {
	return widget.Border{Color: colBorder, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
		return background(gtx, colPanel, func(gtx C) D {
			return layout.UniformInset(unit.Dp(8)).Layout(gtx, func(gtx C) D {
				e := material.Editor(a.th, ed, hint)
				e.Color = colFg
				e.HintColor = colMuted
				return e.Layout(gtx)
			})
		})
	})
}

// spacer is a vertical gap of n dp.
func spacer(n int) layout.Widget {
	return func(gtx C) D {
		return layout.Spacer{Height: unit.Dp(n)}.Layout(gtx)
	}
}

// hSpacer is a horizontal gap of n dp.
func hSpacer(n int) layout.Widget {
	return func(gtx C) D {
		return layout.Spacer{Width: unit.Dp(n)}.Layout(gtx)
	}
}
