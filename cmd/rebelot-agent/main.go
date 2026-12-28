// Command rebelot-agent executes controller-provided typed provisioning runs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/r00ta/rebelot-agent/internal/agent"
)

func env(name, fallback string) string {
	if value, ok := os.LookupEnv("REBELOT_" + name); ok {
		return value
	}
	return fallback
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rebelot-agent", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", env("CONFIG", "/etc/rebelot/agent.json"), "persistent JSON agent config")
	controller := fs.String("controller", env("CONTROLLER", ""), "controller base URL (overrides config and cmdline)")
	bootstrap := fs.String("bootstrap-token", env("BOOTSTRAP_TOKEN", ""), "ephemeral bootstrap token")
	machineID := fs.String("machine-id", env("MACHINE_ID", ""), "configured machine ID")
	agentToken := fs.String("agent-token", env("AGENT_TOKEN", ""), "configured agent token")
	workDir := fs.String("work-dir", env("WORK_DIR", "/run/rebelot"), "temporary step directory")
	cmdlinePath := fs.String("kernel-cmdline", env("KERNEL_CMDLINE", "/proc/cmdline"), "kernel command line source")
	retryInterval := fs.Duration("retry-interval", 5*time.Second, "delay between retryable controller calls")
	requestTimeout := fs.Duration("request-timeout", 30*time.Second, "single HTTP request timeout")
	stepTimeout := fs.Duration("step-timeout", 5*time.Minute, "default per-step timeout")
	heartbeatInterval := fs.Duration("heartbeat-interval", 15*time.Second, "time between heartbeats (0 disables them)")
	outputLimit := fs.Int("output-limit", 64<<10, "retained stdout/stderr bytes per stream (0 disables output)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}

	fileConfig, err := agent.LoadFileConfig(*configPath)
	if err != nil {
		return err
	}
	cfg := agent.Config{
		Controller:     *controller,
		BootstrapToken: *bootstrap,
		MachineID:      *machineID,
		AgentToken:     *agentToken,
		WorkDir:        *workDir,
		RetryInterval:  *retryInterval,
		RequestTimeout: *requestTimeout,
		StepTimeout:    *stepTimeout,
		OutputLimit:    *outputLimit,

		HeartbeatInterval: *heartbeatInterval,
	}
	agent.ApplyFileConfig(&cfg, fileConfig)
	if cfg.Controller == "" || (cfg.MachineID == "" && cfg.BootstrapToken == "") {
		data, err := os.ReadFile(*cmdlinePath)
		if err != nil {
			return fmt.Errorf("read kernel command line: %w", err)
		}
		agent.ApplyKernelCmdline(&cfg, data)
	}

	a, err := agent.New(cfg, slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err != nil {
		return err
	}
	return a.Run(ctx)
}
