// Command conformance is the app double that roadtest's cells run. It enrolls a
// device against a Silo server, plays one item by a script, and prints one JSON
// record of what happened (startup, seeks, stalls, plans, advice, bytes by route).
//
//	conformance --request FILE --state DIR --script FILE [--mode cold|play] [--forced-regular] [--low-power]
//
// Exit 0: the record is complete. Exit 1: the run failed; the record is still
// printed, with "complete": false and an "error". Exit 2: bad arguments; nothing
// ran and nothing is printed to stdout.
//
// Neither stdout nor stderr ever holds a header value, the enrollment ticket, a
// token or a URL's query string.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/Silo-Server/silo-direct/internal/conformance"
	"github.com/Silo-Server/silo-direct/silodirect"
)

const (
	exitFailed  = 1
	exitRefused = 2
	// ticketHeader carries the enrollment ticket on coordination requests.
	ticketHeader = "Silo-Signaling-Ticket"
	// lowPowerState is the platform state that --low-power installs.
	lowPowerState = `{"low_power":true,"foreground":true,"route_epoch":1}`
	// unmeteredState is the platform state of any other play run. The automatic speed
	// check runs on unmetered networks only, and no glue here reports the network.
	unmeteredState = `{"foreground":true,"network_cost":"unmetered"}`
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

type options struct {
	request, state, script, mode string
	forcedRegular, lowPower      bool
}

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("conformance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.request, "request", "", "the request JSON file")
	fs.StringVar(&o.state, "state", "", "folder for the node key and the enrollment")
	fs.StringVar(&o.script, "script", "", "the script JSON file")
	fs.StringVar(&o.mode, "mode", "play", "cold or play")
	fs.BoolVar(&o.forcedRegular, "forced-regular", false, "post regular on every start and read regular media over HTTP/1.1 only")
	fs.BoolVar(&o.lowPower, "low-power", false, "install a platform state with low_power set (play mode)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	switch {
	case fs.NArg() != 0:
		return o, errors.New("no positional arguments")
	case o.request == "" || o.state == "" || o.script == "":
		return o, errors.New("--request, --state and --script are required")
	case o.mode != "cold" && o.mode != "play":
		return o, errors.New("--mode is cold or play")
	case o.lowPower && o.mode == "cold":
		return o, errors.New("--low-power needs the facade, so it is play mode only")
	}
	return o, nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parse(args, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "conformance:", err)
		return exitRefused
	}
	cfg, err := load(o)
	if err != nil {
		fmt.Fprintln(stderr, "conformance:", err)
		return exitRefused
	}
	defer cfg.API.Close()
	var rec conformance.Record
	if o.mode == "cold" {
		rec = conformance.RunCold(ctx, cfg)
	} else {
		state := unmeteredState
		if o.lowPower {
			state = lowPowerState
		}
		silodirect.SetPlatform(state)
		rec = conformance.RunPlay(ctx, cfg)
	}
	if err := conformance.Print(stdout, rec); err != nil {
		fmt.Fprintln(stderr, "conformance: the record cannot be written")
		return exitFailed
	}
	if !rec.Complete {
		return exitFailed
	}
	return 0
}

// load reads the request and script files and builds the run's configuration.
func load(o options) (conformance.Config, error) {
	rawReq, err := os.ReadFile(o.request)
	if err != nil {
		return conformance.Config{}, errors.New("the request file cannot be read")
	}
	req, err := conformance.ParseRequest(rawReq)
	if err != nil {
		return conformance.Config{}, err
	}
	rawScript, err := os.ReadFile(o.script)
	if err != nil {
		return conformance.Config{}, errors.New("the script file cannot be read")
	}
	ops, err := conformance.ParseScript(rawScript, o.mode)
	if err != nil {
		return conformance.Config{}, err
	}
	var tlsConf *tls.Config
	if req.Base().Scheme == "https" {
		if req.TLSPin == "" {
			return conformance.Config{}, errors.New("an https origin needs a tls_pin")
		}
		tlsConf = conformance.PinnedTLS(req.TLSPin)
	}
	return conformance.Config{
		Request: req, Script: ops, StateDir: o.state, ForcedRegular: o.forcedRegular,
		API:           conformance.NewAPI(req, tlsConf, o.forcedRegular),
		Launcher:      conformance.LiveLauncher{Logger: slog.New(slog.DiscardHandler)},
		NewFacade:     newFacade,
		TicketHeader:  ticketHeader,
		NodeKeyString: conformance.NodeKeyString,
	}, nil
}

// newFacade makes the real facade the play mode drives. Debug keeps the result of
// each automatic speed check in the run's standard error.
func newFacade(key []byte, req conformance.Request) (conformance.Facade, error) {
	return silodirect.New(&silodirect.Config{BaseURL: req.Origin, DeviceID: "conformance", NodeKey: key, Debug: true})
}
