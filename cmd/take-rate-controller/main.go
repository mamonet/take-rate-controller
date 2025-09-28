// cmd/take-rate-controller/main.go
//
// Two subcommands: serve runs the HTTP API, simulate runs a seeded stream
// through the same decision path and prints the convergence report.
//
// Both wire the identical engine. The simulator is not a parallel
// implementation, which is the only way its numbers mean anything.

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/mamonet/take-rate-controller/internal/aggregate"
	"github.com/mamonet/take-rate-controller/internal/api"
	"github.com/mamonet/take-rate-controller/internal/auditlog"
	"github.com/mamonet/take-rate-controller/internal/config"
	"github.com/mamonet/take-rate-controller/internal/controller"
	"github.com/mamonet/take-rate-controller/internal/decision"
	"github.com/mamonet/take-rate-controller/internal/signals"
	"github.com/mamonet/take-rate-controller/internal/simulate"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe(os.Args[2:])
	case "simulate":
		err = runSimulate(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `take-rate-controller

  serve      run the decision API
  simulate   run a seeded transaction stream and print convergence

Run a subcommand with -h for its flags.
`)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	cfgPath := fs.String("config", "config/segments.json", "segment config path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	log := newLogger()

	store, err := loadStore(*cfgPath)
	if err != nil {
		return err
	}

	agg := aggregate.New()
	ctrl := controller.New(controller.DefaultGains)
	engine := decision.NewEngine(store, agg, ctrl, signals.DefaultWeights)
	audit := auditlog.New(os.Stdout)

	srv := api.New(engine, store, agg, agg, audit, log)

	return api.ListenAndServe(context.Background(), srv, api.ServerOptions{Addr: *addr}, log)
}

func runSimulate(args []string) error {
	fs := flag.NewFlagSet("simulate", flag.ExitOnError)
	cfgPath := fs.String("config", "config/segments.example.json", "segment config path")
	seed := fs.Int64("seed", simulate.DefaultParams.Seed, "run seed")
	txns := fs.Int("transactions", simulate.DefaultParams.Transactions, "transactions to generate")
	workers := fs.Int("workers", simulate.DefaultParams.Workers, "concurrent decision workers")
	if err := fs.Parse(args); err != nil {
		return err
	}

	store, err := loadStore(*cfgPath)
	if err != nil {
		return err
	}

	agg := aggregate.New()
	ctrl := controller.New(controller.DefaultGains)
	engine := decision.NewEngine(store, agg, ctrl, signals.DefaultWeights)

	runner := simulate.NewRunner(engine, agg, store, simulate.Params{
		Seed:         *seed,
		Transactions: *txns,
		Workers:      *workers,
	})

	simulate.Report(os.Stdout, runner.Run())
	return nil
}

// loadStore reads and validates the segment config.
func loadStore(path string) (*config.Store, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer f.Close()

	var cfg config.Config
	dec := json.NewDecoder(f)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return config.NewStore(&cfg)
}

func newLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}
