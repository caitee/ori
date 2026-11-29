package channels

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"ori/internal/bus"
	"ori/internal/config"
)

type Manager struct {
	channels map[string]Channel
	bus      bus.MessageBus
	mu       sync.RWMutex
}

func NewManager(bus bus.MessageBus) *Manager {
	return &Manager{
		channels: make(map[string]Channel),
		bus:      bus,
	}
}

func (m *Manager) Register(ch Channel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.channels[ch.Name()] = ch
	slog.Info("channel registered", "name", ch.Name())
}

func (m *Manager) StartAll(ctx context.Context) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ch := range m.channels {
		if err := ch.Start(ctx); err != nil {
			slog.Error("failed to start channel", "name", ch.Name(), "error", err)
		}
	}
	return nil
}

func (m *Manager) StopAll() {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ch := range m.channels {
		if err := ch.Stop(context.Background()); err != nil {
			slog.Error("failed to stop channel", "name", ch.Name(), "error", err)
		}
	}
}

func (m *Manager) Get(name string) Channel {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.channels[name]
}

// ReminderAccount identifies the configured account capable of delivering reminders.
func (m *Manager) ReminderAccount(channel string) string {
	if adapter, ok := m.Get(channel).(interface{ ReminderAccount() string }); ok {
		return adapter.ReminderAccount()
	}
	return ""
}

func (m *Manager) List() []Channel {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var list []Channel
	for _, ch := range m.channels {
		list = append(list, ch)
	}
	return list
}

// Send delivers directly to the selected adapter or to the local CLI output queue.
func (m *Manager) Send(ctx context.Context, msg bus.OutboundMessage) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if msg.Channel == "cli" {
		return m.bus.SendOutbound(ctx, msg)
	}
	ch := m.Get(msg.Channel)
	if ch == nil {
		return fmt.Errorf("channel %q is not configured", msg.Channel)
	}
	return ch.Send(ctx, msg)
}

// Setup pairs an adapter with its effective configuration status.
type Setup struct {
	Adapter Channel
	Enabled bool
}

// Setups lists the built-in channels in display order for both the CLI and startup.
func Setups(settings config.ChannelsConfig, b bus.MessageBus) []Setup {
	cfg := settings.Resolved()
	return []Setup{
		{NewDiscordChannel(cfg.Discord, b), cfg.Discord.Token != ""},
		{NewSlackChannel(cfg.Slack, b), cfg.Slack.Token != ""},
		{NewFeishuChannel(cfg.Feishu, b), cfg.Feishu.AppID != ""},
		{NewDingTalkChannel(cfg.DingTalk, b), cfg.DingTalk.ClientID != ""},
		{NewWeComChannel(cfg.WeCom, b), cfg.WeCom.CorpID != ""},
		{NewQQChannel(cfg.QQ, b), cfg.QQ.AppID != ""},
		{NewWhatsAppChannel(cfg.WhatsApp, b), cfg.WhatsApp.BridgeURL != ""},
		{NewEmailChannel(cfg.Email, b), cfg.Email.IMAPHost != ""},
		{NewMatrixChannel(cfg.Matrix, b), cfg.Matrix.Homeserver != ""},
		{NewMochatChannel(cfg.Mochat, b), cfg.Mochat.APIURL != ""},
	}
}
