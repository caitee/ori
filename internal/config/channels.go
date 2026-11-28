package config

import (
	"cmp"
	"os"
)

// TelegramConfig configures the telegram channel.
type TelegramConfig struct {
	Token     string   `mapstructure:"token" json:"token,omitempty"`
	AllowFrom []string `mapstructure:"allow_from" json:"allow_from,omitempty"`
	BotName   string   `mapstructure:"bot_name" json:"bot_name,omitempty"`
}

// DiscordConfig configures the discord channel.
type DiscordConfig struct {
	Token     string   `mapstructure:"token" json:"token,omitempty"`
	GuildID   string   `mapstructure:"guild_id" json:"guild_id,omitempty"`
	AllowFrom []string `mapstructure:"allow_from" json:"allow_from,omitempty"`
}

// SlackConfig configures the slack channel.
type SlackConfig struct {
	Token  string `mapstructure:"token" json:"token,omitempty"`
	TeamID string `mapstructure:"team_id" json:"team_id,omitempty"`
}

// FeishuConfig configures the feishu channel.
type FeishuConfig struct {
	AppID     string `mapstructure:"app_id" json:"app_id,omitempty"`
	AppSecret string `mapstructure:"app_secret" json:"app_secret,omitempty"`
}

// DingTalkConfig configures the dingtalk channel.
type DingTalkConfig struct {
	ClientID     string `mapstructure:"client_id" json:"client_id,omitempty"`
	ClientSecret string `mapstructure:"client_secret" json:"client_secret,omitempty"`
}

// WeComConfig configures the wecom channel.
type WeComConfig struct {
	CorpID     string `mapstructure:"corp_id" json:"corp_id,omitempty"`
	CorpSecret string `mapstructure:"corp_secret" json:"corp_secret,omitempty"`
}

// QQConfig configures the qq channel.
type QQConfig struct {
	AppID     string `mapstructure:"app_id" json:"app_id,omitempty"`
	AppSecret string `mapstructure:"app_secret" json:"app_secret,omitempty"`
}

// WhatsAppConfig configures the whatsapp channel.
type WhatsAppConfig struct {
	BridgeURL string `mapstructure:"bridge_url" json:"bridge_url,omitempty"`
}

// EmailConfig configures the email channel.
type EmailConfig struct {
	IMAPHost string `mapstructure:"imaphost" json:"imaphost,omitempty"`
	SMTPHost string `mapstructure:"smtphost" json:"smtphost,omitempty"`
	Username string `mapstructure:"username" json:"username,omitempty"`
	Password string `mapstructure:"password" json:"password,omitempty"`
}

// MatrixConfig configures the matrix channel.
type MatrixConfig struct {
	Homeserver  string `mapstructure:"homeserver" json:"homeserver,omitempty"`
	UserID      string `mapstructure:"user_id" json:"user_id,omitempty"`
	AccessToken string `mapstructure:"access_token" json:"access_token,omitempty"`
}

// MochatConfig configures the mochat channel.
type MochatConfig struct {
	APIURL string `mapstructure:"apiurl" json:"apiurl,omitempty"`
	APIKey string `mapstructure:"apikey" json:"apikey,omitempty"`
}

// Resolved returns effective channel credentials without copying environment secrets into saved configuration.
func (c ChannelsConfig) Resolved() ChannelsConfig {
	c.Telegram.Token = cmp.Or(c.Telegram.Token, os.Getenv("TELEGRAM_BOT_TOKEN"))
	c.Discord.Token = cmp.Or(c.Discord.Token, os.Getenv("DISCORD_BOT_TOKEN"))
	c.Slack.Token = cmp.Or(c.Slack.Token, os.Getenv("SLACK_BOT_TOKEN"))
	c.Feishu.AppID = cmp.Or(c.Feishu.AppID, os.Getenv("FEISHU_APP_ID"))
	c.DingTalk.ClientID = cmp.Or(c.DingTalk.ClientID, os.Getenv("DINGTALK_CLIENT_ID"))
	c.WeCom.CorpID = cmp.Or(c.WeCom.CorpID, os.Getenv("WECOM_CORP_ID"))
	c.QQ.AppID = cmp.Or(c.QQ.AppID, os.Getenv("QQ_APP_ID"))
	c.WhatsApp.BridgeURL = cmp.Or(c.WhatsApp.BridgeURL, os.Getenv("WHATSAPP_BRIDGE_URL"))
	c.Email.IMAPHost = cmp.Or(c.Email.IMAPHost, os.Getenv("EMAIL_IMAP_HOST"))
	c.Matrix.Homeserver = cmp.Or(c.Matrix.Homeserver, os.Getenv("MATRIX_HOMESERVER"))
	c.Mochat.APIURL = cmp.Or(c.Mochat.APIURL, os.Getenv("MOCHAT_API_URL"))
	return c
}
