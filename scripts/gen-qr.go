//go:build ignore

// gen-qr prints a "join this server" link for a NATS server's WebSocket URL as
// a QR code, on the terminal and as a PNG. Whoever scans it is asked for a
// player name (web/join.html) and lands in that server's lobby. (LAN party mode
// does this by itself; the script is for a server of your own.)
//
// Run it from the repo root:
//
//	go run scripts/gen-qr.go wss://demo.nats.io:8443
//	go run scripts/gen-qr.go -name "LAN party" -page http://192.168.1.20:8080/ ws://192.168.1.20:4223
//	go run scripts/gen-qr.go                      # asks for the URL and the name
//
// -page is where the browser build is served from: the GitHub Pages copy, or
// your own `python3 -m http.server -d dist/web 8080`. The phones must be able to
// reach both that page and the NATS server.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"image/png"
	"log"
	"net/url"
	"os"
	"strings"

	"jetris/internal/qr"
	"jetris/internal/webdist"
)

func main() {
	log.SetFlags(0)
	var (
		name   = flag.String("name", "", "name for the server, shown on the join page (optional)")
		page   = flag.String("page", webdist.DefaultPage, "where the browser build is served from")
		out    = flag.String("out", "jetris-join.png", "PNG to write (empty writes none)")
		scale  = flag.Int("scale", 8, "PNG pixels per QR module")
		border = flag.Int("border", qr.QuietZone, "quiet zone around the code, in modules (4 is the standard minimum)")
		quiet  = flag.Bool("no-ascii", false, "don't print the code on the terminal")
	)
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: go run scripts/gen-qr.go [flags] [ws://host:port]\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	server := strings.TrimSpace(flag.Arg(0))
	if server == "" {
		server = prompt("NATS server URL (ws:// or wss://): ")
	}
	if server == "" {
		log.Fatal("no server URL given")
	}
	if *name == "" && flag.NArg() == 0 {
		*name = prompt("Server name (optional): ")
	}

	link, err := webdist.JoinLink(*page, server, *name)
	if err != nil {
		log.Fatal(err)
	}
	if pu, err := url.Parse(*page); err == nil && pu.Scheme == "https" && strings.HasPrefix(server, "ws://") {
		log.Printf("warning: %s is served over https, and a browser refuses a plain ws:// socket from an https page — use wss://, or serve the page over http", *page)
	}
	code, err := qr.Encode([]byte(link))
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(link)
	fmt.Println()
	if !*quiet {
		fmt.Print(ansi(code, *border))
		fmt.Println()
	}
	if *out != "" {
		if err := writePNG(*out, code, *scale, *border); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("wrote %s (%d×%d modules, version %d)\n", *out, code.Size, code.Size, code.Version)
	}
}

// stdin is shared by the prompts, as it reads ahead.
var stdin = bufio.NewReader(os.Stdin)

func prompt(q string) string {
	fmt.Print(q)
	line, _ := stdin.ReadString('\n')
	return strings.TrimSpace(line)
}

func writePNG(path string, m *qr.Code, scale, border int) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := png.Encode(f, m.Image(scale, border)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ansi draws the code for a terminal, two rows of modules a line with the upper
// half block ▀, in colors of its own as scanners want dark on light.
func ansi(m *qr.Code, border int) string {
	// The ANSI color of a module, black or white, the margin included.
	color := func(row, col int) int {
		row, col = row-border, col-border
		if row < 0 || col < 0 || row >= m.Size || col >= m.Size || !m.Dark(row, col) {
			return 7
		}
		return 0
	}
	n := m.Size + 2*border
	var b strings.Builder
	for row := 0; row < n; row += 2 {
		for col := range n {
			fmt.Fprintf(&b, "\x1b[%d;%dm▀", 30+color(row, col), 100+color(row+1, col))
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String()
}
