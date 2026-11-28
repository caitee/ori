package channels

import (
	"context"
	"fmt"

	"ori/internal/bus"
	"ori/internal/config"
)

type WhatsAppChannel struct {
	config config.WhatsAppConfig
	bus    bus.MessageBus
}

func NewWhatsAppChannel(config config.WhatsAppConfig, bus bus.MessageBus) *WhatsAppChannel {
	return &WhatsAppChannel{config: config, bus: bus}
}

func (c *WhatsAppChannel) Name() string        { return "whatsapp" }
func (c *WhatsAppChannel) DisplayName() string { return "WhatsApp" }
func (c *WhatsAppChannel) IsRunning() bool     { return false }
func (c *WhatsAppChannel) Start(ctx context.Context) error {
	return nil // Not implemented
}
func (c *WhatsAppChannel) Stop(ctx context.Context) error { return nil }
func (c *WhatsAppChannel) Send(ctx context.Context, msg bus.OutboundMessage) error {
	return fmt.Errorf("not implemented")
}
