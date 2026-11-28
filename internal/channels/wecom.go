package channels

import (
	"context"
	"fmt"

	"ori/internal/bus"
	"ori/internal/config"
)

type WeComChannel struct {
	config config.WeComConfig
	bus    bus.MessageBus
}

func NewWeComChannel(config config.WeComConfig, bus bus.MessageBus) *WeComChannel {
	return &WeComChannel{config: config, bus: bus}
}

func (c *WeComChannel) Name() string        { return "wecom" }
func (c *WeComChannel) DisplayName() string { return "WeCom" }
func (c *WeComChannel) IsRunning() bool     { return false }
func (c *WeComChannel) Start(ctx context.Context) error {
	return nil // Not implemented
}
func (c *WeComChannel) Stop(ctx context.Context) error { return nil }
func (c *WeComChannel) Send(ctx context.Context, msg bus.OutboundMessage) error {
	return fmt.Errorf("not implemented")
}
