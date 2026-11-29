package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"ori/internal/app"
	"ori/internal/config"
	"ori/internal/process"

	"github.com/spf13/cobra"
)

var gatewayCmd = &cobra.Command{
	Use:   "gateway",
	Short: "Start the ori gateway server",
	RunE:  runGateway,
}

var (
	gatewayPortFlag      int
	gatewayWorkspaceFlag string
	gatewayVerboseFlag   bool
	gatewayConfigFlag    string
)

func init() {
	gatewayCmd.Flags().IntVarP(&gatewayPortFlag, "port", "p", 0, "Gateway port")
	gatewayCmd.Flags().StringVarP(&gatewayWorkspaceFlag, "workspace", "w", "", "Workspace directory")
	gatewayCmd.Flags().BoolVarP(&gatewayVerboseFlag, "verbose", "v", false, "Verbose output")
	gatewayCmd.Flags().StringVarP(&gatewayConfigFlag, "config", "c", "", "Config file path")
}

func runGateway(cmd *cobra.Command, args []string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Set log level
	if gatewayVerboseFlag {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})))
	}

	cfg, err := config.Load(gatewayConfigFlag)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// Override port if specified
	if gatewayPortFlag > 0 {
		cfg.Gateway.Port = gatewayPortFlag
	}

	// Override workspace if specified
	if gatewayWorkspaceFlag != "" {
		cfg.Agents.Workspace = gatewayWorkspaceFlag
	}

	// Create application
	application, err := app.New(cfg)
	if err != nil {
		return fmt.Errorf("create application: %w", err)
	}

	// Start application
	gatewayAddr := fmt.Sprintf("%s:%d", cfg.Gateway.Host, cfg.Gateway.Port)
	slog.Info("gateway starting", "address", gatewayAddr)
	fmt.Printf("%s Starting ori gateway v%s on port %d...\n", logo, version, cfg.Gateway.Port)

	if err := application.Start(ctx); err != nil {
		return fmt.Errorf("start application: %w", err)
	}

	return waitForGateway(ctx, application)
}

func waitForGateway(ctx context.Context, application *app.App) error {
	select {
	case <-application.Dispatcher.RestartRequested():
		if err := application.Stop(); err != nil {
			return err
		}
		return process.Restart()
	case <-ctx.Done():
		slog.Info("received signal, shutting down")
	}
	if err := application.Stop(); err != nil {
		return err
	}
	slog.Info("gateway stopped")
	return nil
}
