package channels

import (
	"context"
	"fmt"

	"ori/internal/bus"
	"ori/internal/config"
)

type MochatChannel struct {
	config config.MochatConfig
	bus    bus.MessageBus
}

func NewMochatChannel(config config.MochatConfig, bus bus.MessageBus) *MochatChannel {
	return &MochatChannel{config: config, bus: bus}
}

func (c *MochatChannel) Name() string        { return "mochat" }
func (c *MochatChannel) DisplayName() string { return "MoChat" }
func (c *MochatChannel) IsRunning() bool     { return false }
func (c *MochatChannel) Start(ctx context.Context) error {
	return nil // Not implemented
}
func (c *MochatChannel) Stop(ctx context.Context) error { return nil }
func (c *MochatChannel) Send(ctx context.Context, msg bus.OutboundMessage) error {
	return fmt.Errorf("not implemented")
}
