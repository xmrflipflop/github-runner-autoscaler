// github-runner-autoscaler is a security-focused autoscaling controller for
// ephemeral GitHub Actions runners, powered by GitHub's official Runner
// Scale Set Client. It is an independent project, not an official GitHub
// product.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/controller"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/health"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

// Build info injected via -ldflags at release time.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-version" || args[0] == "version") {
		fmt.Printf("github-runner-autoscaler %s (commit %s, built %s)\n", version, commit, date)
		return 0
	}

	command := "run"
	if len(args) > 0 {
		command = args[0]
		args = args[1:]
	}

	switch command {
	case "run":
		return cmdRun(args)
	case "validate-config":
		return cmdValidateConfig(args)
	case "preflight":
		return cmdPreflight(args)
	case "help", "-h", "--help":
		usage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", command)
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `github-runner-autoscaler — autoscaling controller for ephemeral GitHub Actions runners

Usage:
  github-runner-autoscaler run                 run the controller (default)
  github-runner-autoscaler validate-config     validate configuration and print sanitised settings
  github-runner-autoscaler preflight           verify Docker connectivity, rootless mode and runner image
  github-runner-autoscaler --version           print version information

Configuration is read from environment variables; see docs/configuration.md
and examples/rootless-dind/.env.example.
`)
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	_ = fs.Parse(args)

	cfg, err := config.Load(nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		return 2
	}

	registry := security.NewSecretRegistry()
	// Register secret-bearing configuration values for redaction.
	registry.Add(cfg.GitHubAppPrivateKey, cfg.PersonalAccessToken)

	logger := security.NewLogger(os.Stdout, registry, cfg.LogFormat, security.Level(cfg.LogLevel))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, err := state.Open(cfg.StateDir, cfg.ControllerInst)
	if err != nil {
		logger.Error("failed to open state store", "error", registry.RedactError(err).Error())
		return 1
	}
	// A second controller sharing the state directory and the ownership
	// identity would race on the same containers. Fail closed on contention.
	release, err := state.AcquireInstanceLock(cfg.StateDir)
	if err != nil {
		logger.Error("state directory is already locked by another controller instance", "error", registry.RedactError(err).Error())
		return 1
	}
	defer release()

	ghClient, err := gh.New(ctx, cfg, registry)
	if err != nil {
		logger.Error("GitHub client initialisation failed", "error", registry.RedactError(err).Error())
		return 1
	}

	provisioner, err := docker.NewProvisioner(ctx, cfg, registry, logger)
	if err != nil {
		logger.Error("Docker preflight failed", "error", registry.RedactError(err).Error())
		return 1
	}
	defer provisioner.Close()

	healthChecker, err := health.NewChecker(cfg.HealthAddr)
	if err != nil {
		logger.Error("health endpoint failed to start", "error", err.Error())
		return 1
	}
	healthChecker.SetDetail("configuration", true)

	metrics := telemetry.New()
	var metricsServer *http.Server
	if cfg.MetricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", metrics.Handler())
		metricsServer = &http.Server{
			Addr:              cfg.MetricsAddr,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		}
		logger.Info("metrics endpoint enabled", "addr", cfg.MetricsAddr)
		go func() {
			if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("metrics server exited", "error", err.Error())
			}
		}()
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = metricsServer.Shutdown(shutdownCtx)
		}()
	} else {
		logger.Info("metrics endpoint disabled", "hint", "set METRICS_ADDR to enable")
	}

	ctrl := controller.New(cfg, ghClient, provisioner, store, registry, logger, metrics)

	go func() {
		if err := healthChecker.Run(ctx); err != nil {
			logger.Error("health server exited", "error", err.Error())
		}
	}()

	// Dynamic readiness is re-evaluated on every health tick: /readyz is 503
	// until the startup sequence completed AND the latest reconciliation
	// pass succeeded AND the pass is fresh (the event loop reconciles every
	// 30s; three missed intervals mean the loop is wedged). reconcileDocker
	// calls ListManaged, so a failing Docker dependency fails the pass and
	// drops readiness; readiness recovers automatically once passes
	// succeed again.
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				healthChecker.SetReady(false)
				return
			case <-ticker.C:
				started := ctrl.Ready()
				fresh := ctrl.ReconciliationHealthy(3 * ctrl.ReconcileInterval())
				healthChecker.SetReady(started)
				healthChecker.SetDetail("docker", fresh)
				healthChecker.SetDetail("reconciliation", fresh)
			}
		}
	}()

	logger.Info("starting github-runner-autoscaler",
		"version", version,
		"commit", commit,
		"instance", cfg.ControllerInst,
		"scaleset", cfg.ScaleSetName,
	)

	if err := ctrl.Run(ctx); err != nil {
		logger.Error("controller exited with error", "error", registry.RedactError(err).Error())
		return 1
	}
	logger.Info("shutdown complete")
	return 0
}

func cmdValidateConfig(args []string) int {
	fs := flag.NewFlagSet("validate-config", flag.ExitOnError)
	_ = fs.Parse(args)

	cfg, err := config.Load(nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration invalid: %v\n", err)
		return 2
	}
	out, err := json.MarshalIndent(cfg.Sanitised(), "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to render configuration: %v\n", err)
		return 1
	}
	fmt.Println("configuration valid:")
	fmt.Println(string(out))
	return 0
}

func cmdPreflight(args []string) int {
	fs := flag.NewFlagSet("preflight", flag.ExitOnError)
	_ = fs.Parse(args)

	cfg, err := config.Load(nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration invalid: %v\n", err)
		return 2
	}

	registry := security.NewSecretRegistry()
	logger := security.NewLogger(os.Stdout, registry, cfg.LogFormat, security.Level(cfg.LogLevel))

	ctx, cancel := context.WithTimeout(context.Background(), cfg.RunnerRegistrationTimeout)
	defer cancel()

	provisioner, err := docker.NewProvisioner(ctx, cfg, registry, logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "preflight failed: %v\n", registry.RedactError(err))
		return 1
	}
	defer provisioner.Close()

	if err := provisioner.EnsureImage(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "preflight failed: runner image check: %v\n", registry.RedactError(err))
		return 1
	}

	fmt.Println("preflight passed: Docker daemon reachable, rootless enforcement satisfied, runner image available")
	return 0
}
