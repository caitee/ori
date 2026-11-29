package channels

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ori/internal/bus"
	"ori/internal/config"

	"github.com/gorilla/websocket"
)

type DiscordChannel struct {
	config  config.DiscordConfig
	bus     bus.MessageBus
	gateway *websocket.Conn
	running bool
	stopCh  chan struct{}
	session *discordSession
	mu      sync.Mutex
}

type discordSession struct {
	ID       string `json:"session_id"`
	Token    string `json:"token"`
	Endpoint string `json:"endpoint"`
}

func NewDiscordChannel(config config.DiscordConfig, bus bus.MessageBus) *DiscordChannel {
	return &DiscordChannel{
		config: config,
		bus:    bus,
		stopCh: make(chan struct{}),
	}
}

func (c *DiscordChannel) Name() string        { return "discord" }
func (c *DiscordChannel) DisplayName() string { return "Discord" }
func (c *DiscordChannel) IsRunning() bool     { return c.running }

func (c *DiscordChannel) Start(ctx context.Context) error {
	if c.config.Token == "" {
		return fmt.Errorf("discord token not configured")
	}

	c.running = true
	go c.connectGateway(ctx)
	slog.Info("discord channel started")
	return nil
}

func (c *DiscordChannel) Stop(ctx context.Context) error {
	c.running = false
	close(c.stopCh)
	if c.gateway != nil {
		c.gateway.Close()
	}
	slog.Info("discord channel stopped")
	return nil
}

// ReminderAccount binds persisted reminders to these bot credentials without storing the token.
func (c *DiscordChannel) ReminderAccount() string {
	prefix, _, ok := strings.Cut(c.config.Token, ".")
	if ok {
		decoded, err := base64.RawURLEncoding.DecodeString(prefix)
		id, parseErr := strconv.ParseUint(string(decoded), 10, 64)
		if err == nil && parseErr == nil && id != 0 {
			return "discord:" + strconv.FormatUint(id, 10)
		}
	}
	// Opaque credentials have no locally identifiable bot ID.
	return fmt.Sprintf("credential:%x", sha256.Sum256([]byte(c.config.Token)))
}

func (c *DiscordChannel) Send(ctx context.Context, msg bus.OutboundMessage) error {
	return postMessage(ctx, "https://discord.com/api/v10/channels/"+url.PathEscape(msg.ChatID)+"/messages", "Bot "+c.config.Token, map[string]string{"content": msg.Content})
}

func (c *DiscordChannel) connectGateway(ctx context.Context) {
	// Simplified gateway connection
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		default:
			time.Sleep(time.Second)
		}
	}
}
