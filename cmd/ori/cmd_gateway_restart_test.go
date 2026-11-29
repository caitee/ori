package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"ori/internal/app"
	"ori/internal/bus"
	"ori/internal/config"
)

// The new image can observe a completed channel shutdown even after Unix exec.
type restartProbe struct{ marker string }

func (p restartProbe) Name() string                                    { return "probe" }
func (p restartProbe) DisplayName() string                             { return "Probe" }
func (p restartProbe) Start(context.Context) error                     { return nil }
func (p restartProbe) IsRunning() bool                                 { return true }
func (p restartProbe) Send(context.Context, bus.OutboundMessage) error { return nil }
func (p restartProbe) Stop(context.Context) error {
	return os.WriteFile(p.marker, []byte(strconv.Itoa(os.Getpid())), 0600)
}

func TestGatewayRestartHandsOffAfterStoppingConsumers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("checks Unix exec process identity")
	}
	if dir := os.Getenv("ORI_TEST_GATEWAY_HANDOFF"); dir != "" {
		marker := filepath.Join(dir, "stopped")
		if os.Getenv("ORI_TEST_GATEWAY_RESTARTING") == "1" {
			data, err := os.ReadFile(marker)
			if err != nil || string(data) != strconv.Itoa(os.Getpid()) {
				t.Fatalf("old instance did not stop before exec: %q, %v", data, err)
			}
			return
		}
		t.Setenv("ORI_TEST_GATEWAY_RESTARTING", "1")
		cfg := &config.Config{Agents: config.AgentDefaults{Workspace: dir, Provider: "local", Model: "test"}, Providers: config.ProvidersConfig{Connections: map[string]config.Connection{"local": {API: "chat", APIBase: "http://localhost"}}}}
		a, err := app.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		a.ChannelManager.Register(restartProbe{marker})
		if err := a.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		a.Bus.PublishInbound(bus.InboundMessage{Channel: "probe", ChatID: "1", Content: "/restart"})
		t.Fatal("expected exec to replace gateway", waitForGateway(t.Context(), a))
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGatewayRestartHandsOffAfterStoppingConsumers$")
	cmd.Env = append(os.Environ(), "HOME="+dir, fmt.Sprintf("ORI_TEST_GATEWAY_HANDOFF=%s", dir), "ORI_TEST_GATEWAY_RESTARTING=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restart failed: %v\n%s", err, out)
	}
}
