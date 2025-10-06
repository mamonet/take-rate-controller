// cmd/take-rate-controller/main.go
//
// Two subcommands: serve runs the HTTP API, simulate runs a seeded stream
// through the same decision path and prints the convergence report.
//
// Both wire the identical engine. The simulator is not a parallel
// implementation, which is the only way its numbers mean anything.
//
// Adds over v1: SIGHUP config reload, --seed and --target on simulate, and
// distinct exit codes so a supervisor can tell a bad config from a crash.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/mamonet/take-rate-controller/internal/aggregate"
	"github.com/mamonet/take-rate-controller/internal/api"
	"github.com/mamonet/take-rate-controller/internal/auditlog"
	"github.com/mamonet/take-rate-controller/internal/config"
	"github.com/mamonet/take-rate-controller/internal/controller"
	"github.com/mamonet/take-rate-controller/internal/decision"
	"github.com/mamonet/take-rate-controller/internal/money"
	"github.com/mamonet/take-rate-controller/internal/signals"
	"github.com/mamonet/take-rate-controller/internal/simulate"
)

// Exit codes. Distinct so a supervisor or CI job can act on the cause rather
// than pattern-matching stderr.
const (
	exitOK        = 0
	exitUsage     = 2 // bad flags or unknown subcommand
	exitConfig    = 3 // config missing, unparseable, or failing validation
	exitRuntime   = 4 // the server failed while running
	exitInterrupt = 0 // a clean signal-driven shutdown is success
)

func main() {
	os.Exit(run())
}

func run() int {
	if len(os.Args) < 2 {
		usage()
		return exitUsage
	}

	switch os.Args[1] {
	case "serve":
		return runServe(os.Args[2:])
	case "simulate":
		return runSimulate(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return exitOK
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", os.Args[1])
		usage()
		return exitUsage
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `take-rate-controller

  serve      run the decision API
  simulate   run a seeded transaction stream and print convergence

Run a subcommand with -h for its flags.

Exit codes: 0 ok, 2 usage, 3 config, 4 runtime.
`)
}

func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	cfgPath := fs.String("config", "config/segments.json", "segment config path, reloaded on SIGHUP")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	log := newLogger()

	store, err := loadStore(*cfgPath)
	if err != nil {
		log.Error("config load failed", "path", *cfgPath, "err", err)
		return exitConfig
	}

	agg := aggregate.New()
	ctrl := controller.New(controller.DefaultGains)
	engine := decision.NewEngine(store, agg, ctrl, signals.DefaultWeights)
	audit := auditlog.New(os.Stdout)

	srv := api.New(engine, store, agg, agg, audit, log)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchReload(ctx, *cfgPath, store, log)

	if err := api.ListenAndServe(ctx, srv, api.ServerOptions{Addr: *addr}, log); err != nil {
		log.Error("server stopped", "err", err)
		return exitRuntime
	}
	return exitInterrupt
}

// watchReload re-reads the config file on SIGHUP and swaps it atomically.
//
// A rejected reload leaves the previous config live. Running on stale-but-valid
// policy beats running on none: an operator who ships a broken file gets an
// error in the log and an unchanged service, not an outage.
func watchReload(ctx context.Context, path string, store *config.Store, log *slog.Logger) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	defer signal.Stop(ch)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ch:
			cfg, err := readConfig(path)
			if err != nil {
				log.Error("config reload failed, keeping previous", "path", path, "err", err)
				continue
			}
			if err := store.Reload(cfg); err != nil {
				log.Error("config reload rejected, keeping previous", "path", path, "err", err)
				continue
			}
			log.Info("config reloaded", "path", path, "segments", len(cfg.Segments))
		}
	}
}

func runSimulate(args []string) int {
	fs := flag.NewFlagSet("simulate", flag.ExitOnError)
	cfgPath := fs.String("config", "config/segments.example.json", "segment config path")
	seed := fs.Int64("seed", simulate.DefaultParams.Seed, "run seed; same seed, same stream")
	target := fs.Int("target", 0, "override every segment's target rate, in basis points (0 keeps config)")
	txns := fs.Int("transactions", simulate.DefaultParams.Transactions, "transactions to generate")
	workers := fs.Int("workers", simulate.DefaultParams.Workers, "concurrent decision workers")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	log := newLogger()

	cfg, err := readConfig(*cfgPath)
	if err != nil {
		log.Error("config load failed", "path", *cfgPath, "err", err)
		return exitConfig
	}

	if *target > 0 {
		if err := overrideTarget(cfg, money.BasisPoints(*target)); err != nil {
			log.Error("target override rejected", "target_bps", *target, "err", err)
			return exitConfig
		}
	}

	store, err := config.NewStore(cfg)
	if err != nil {
		log.Error("config invalid", "path", *cfgPath, "err", err)
		return exitConfig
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
	return exitOK
}

// overrideTarget applies --target to every segment. Rejected if the value falls
// outside a segment's own bounds: silently clamping it would report convergence
// on a target that was never asked for.
func overrideTarget(cfg *config.Config, target money.BasisPoints) error {
	for name, seg := range cfg.Segments {
		if target < seg.MinBps || target > seg.MaxBps {
			return fmt.Errorf("segment %q: target %d outside [%d,%d]", name, target, seg.MinBps, seg.MaxBps)
		}
		seg.TargetBps = target
		cfg.Segments[name] = seg
	}
	if len(cfg.Segments) == 0 {
		return errors.New("no segments to override")
	}
	return nil
}

// loadStore reads, validates and wraps the segment config.
func loadStore(path string) (*config.Store, error) {
	cfg, err := readConfig(path)
	if err != nil {
		return nil, err
	}
	return config.NewStore(cfg)
}

func readConfig(path string) (*config.Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer f.Close()

	var cfg config.Config
	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return &cfg, nil
}

func newLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}
