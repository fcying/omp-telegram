package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"

	"omp-telegram/internal/bridge"
	"omp-telegram/internal/config"
	"omp-telegram/internal/logging"
	"omp-telegram/internal/release"
	"omp-telegram/internal/store"
)

var Version = "v0.18.1"

func displayVersion() string {
	revision := ""
	modified := false
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = strings.TrimSpace(setting.Value)
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
	}
	if revision == "" {
		return Version
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if modified {
		revision += "-dirty"
	}
	return fmt.Sprintf("%s (%s)", Version, revision)
}

func main() {
	os.Exit(run())
}

func run() int {
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: omp-telegram [options]\n       omp-telegram update [vMAJOR.MINOR.PATCH]\n\nOptions:")
		flag.PrintDefaults()
	}
	path := flag.String("config", "", "TOML configuration file (--config or -c; default: executable-adjacent config.toml, otherwise embedded defaults)")
	flag.StringVar(path, "c", "", "short form of --config")
	check := flag.Bool("check", false, "validate configuration without connecting (--check)")
	version := flag.Bool("version", false, "show application version and exit")
	flag.BoolVar(version, "v", false, "short form of --version")
	flag.Parse()
	if flag.Arg(0) == "update" {
		if flag.NFlag() != 0 || flag.NArg() > 2 || flag.NArg() == 2 && !release.IsStable(flag.Arg(1)) {
			fmt.Fprintln(os.Stderr, "Usage: omp-telegram update [vMAJOR.MINOR.PATCH]")
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err := update(ctx, flag.Arg(1))
		if err != nil {
			fmt.Fprintln(os.Stderr, "update failed:", err)
			return 1
		}
		return 0
	}
	if *version {
		fmt.Printf("omp-telegram %s\n", displayVersion())
		return 0
	}
	c, e := config.Load(*path)
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		return 1
	}
	if *check && len(c.UnknownFields) == 0 {
		fmt.Println("configuration valid")
		return 0
	}
	logs, e := logging.New(os.Stderr, logging.Options{
		Level: c.LogLevel, Format: c.LogFormat, ComponentLevels: c.LogComponentLevels,
	})
	if e != nil {
		fmt.Fprintln(os.Stderr, "invalid logging configuration")
		return 1
	}
	logger := logs.Logger(logging.Daemon)
	for _, field := range c.UnknownFields {
		logger.Error("unknown configuration setting ignored",
			"event", "unknown_config", "line", field.Line, "column", field.Column)
	}
	if *check {
		fmt.Println("configuration valid")
		return 0
	}
	syscall.Umask(0077)
	lock, e := openDaemonLock(filepath.Join(c.DataDir, "daemon.lock"))
	if e != nil {
		logger.Error("daemon lock unavailable", "event", "lock_failed", "reason", "lock_unavailable")
		return 1
	}
	defer lock.Close()
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		logger.Error("data directory already locked", "event", "lock_failed", "reason", "data_dir_locked")
		return 1
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	db, e := store.Open(c.DataDir)
	if e != nil {
		logger.Error("database initialization failed", "event", "daemon_fatal", "reason", "store_open_failed", "error_kind", "persistence")
		return 1
	}
	defer db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger.Info("daemon started", "event", "daemon_start",
		"progress_mode", c.ProgressMode,
		"max_workers", c.MaxWorkers,
		"queue_capacity", c.QueueCapacity,
		"idle_timeout", c.IdleTimeout.String(),
		"database_retention_days", c.DatabaseRetentionDays,
		"log_level", c.LogLevel,
		"log_format", c.LogFormat)
	if err := bridge.Run(ctx, c, db, logs, displayVersion()); err != nil {
		// The owning bridge boundary has already recorded the specific failure.
		logger.Info("daemon stopped", "event", "daemon_stop", "result", "failed")
		return 1
	}
	logger.Info("daemon stopped", "event", "daemon_stop", "result", "done")
	return 0
}
