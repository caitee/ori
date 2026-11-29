package config

// Config is the root config structure
type Config struct {
	SourcePath string          `mapstructure:"-" json:"-"`
	Agents     AgentDefaults   `mapstructure:"agents" json:"agents,omitzero"`
	Channels   ChannelsConfig  `mapstructure:"channels" json:"channels,omitzero"`
	Providers  ProvidersConfig `mapstructure:"providers" json:"providers,omitzero"`
	Gateway    GatewayConfig   `mapstructure:"gateway" json:"gateway,omitzero"`
	Tools      ToolsConfig     `mapstructure:"tools" json:"tools,omitzero"`
	Plugins    PluginsConfig   `mapstructure:"plugins" json:"plugins,omitzero"`
	Skills     SkillsConfig    `mapstructure:"skills" json:"skills,omitzero"`
}

// AgentDefaults defines default agent settings
type AgentDefaults struct {
	API                 string  `mapstructure:"api" json:"api,omitzero"`
	Workspace           string  `mapstructure:"workspace" json:"workspace,omitzero"`
	Model               string  `mapstructure:"model" json:"model,omitzero"`
	Provider            string  `mapstructure:"provider" json:"provider,omitzero"`
	MaxTokens           int     `mapstructure:"max_tokens" json:"max_tokens,omitzero"`
	ContextWindowTokens int     `mapstructure:"context_window_tokens" json:"context_window_tokens,omitzero"`
	Temperature         float64 `mapstructure:"temperature" json:"temperature,omitzero"`
	MaxToolIterations   int     `mapstructure:"max_tool_iterations" json:"max_tool_iterations,omitzero"`
	ReasoningEffort     string  `mapstructure:"reasoning_effort" json:"reasoning_effort,omitzero"`
	EnableReasoning     bool    `mapstructure:"enable_reasoning" json:"enable_reasoning,omitzero"`
}

// ChannelsConfig defines channels settings
type ChannelsConfig struct {
	Telegram      TelegramConfig `mapstructure:"telegram" json:"telegram,omitzero"`
	Discord       DiscordConfig  `mapstructure:"discord" json:"discord,omitzero"`
	Slack         SlackConfig    `mapstructure:"slack" json:"slack,omitzero"`
	Feishu        FeishuConfig   `mapstructure:"feishu" json:"feishu,omitzero"`
	DingTalk      DingTalkConfig `mapstructure:"dingtalk" json:"dingtalk,omitzero"`
	WeCom         WeComConfig    `mapstructure:"wecom" json:"wecom,omitzero"`
	QQ            QQConfig       `mapstructure:"qq" json:"qq,omitzero"`
	WhatsApp      WhatsAppConfig `mapstructure:"whatsapp" json:"whatsapp,omitzero"`
	Email         EmailConfig    `mapstructure:"email" json:"email,omitzero"`
	Matrix        MatrixConfig   `mapstructure:"matrix" json:"matrix,omitzero"`
	Mochat        MochatConfig   `mapstructure:"mochat" json:"mochat,omitzero"`
	SendProgress  bool           `mapstructure:"send_progress" json:"send_progress,omitzero"`
	SendToolHints bool           `mapstructure:"send_tool_hints" json:"send_tool_hints,omitzero"`
}

// ProvidersConfig defines providers settings
type ProvidersConfig struct {
	Connections map[string]Connection `mapstructure:"connections" json:"connections,omitempty"`
	OpenAI      map[string]any        `mapstructure:"openai" json:"openai,omitzero"`
	Anthropic   map[string]any        `mapstructure:"anthropic" json:"anthropic,omitzero"`
	OpenRouter  map[string]any        `mapstructure:"openrouter" json:"openrouter,omitzero"`
}

// Connection configures a named versioned endpoint for a native model protocol.
type Connection struct {
	ResponsesStore          bool     `mapstructure:"responses_store" json:"responses_store,omitempty"`
	ResponsesWebSearch      bool     `mapstructure:"responses_web_search" json:"responses_web_search,omitempty"`
	ResponsesVectorStoreIDs []string `mapstructure:"responses_vector_store_ids" json:"responses_vector_store_ids,omitempty"`
	API                     string   `mapstructure:"api" json:"api,omitzero"`
	APIBase                 string   `mapstructure:"api_base" json:"api_base,omitzero"`
	APIKey                  string   `mapstructure:"api_key" json:"api_key,omitempty"`
}

// GatewayConfig defines gateway settings
type GatewayConfig struct {
	Host string `mapstructure:"host" json:"host,omitzero"`
	Port int    `mapstructure:"port" json:"port,omitzero"`
}

// ToolsConfig defines tools settings
type ToolsConfig struct {
	Web       WebConfig       `mapstructure:"web" json:"web,omitzero"`
	Exec      ExecConfig      `mapstructure:"exec" json:"exec,omitzero"`
	MCP       map[string]any  `mapstructure:"mcp" json:"mcp,omitzero"`
	Workspace WorkspaceConfig `mapstructure:"workspace" json:"workspace,omitzero"`
}

// WebConfig defines web tool settings
type WebConfig struct {
	SearchProvider   string `mapstructure:"search_provider" json:"search_provider,omitzero"`
	SearchAPIKey     string `mapstructure:"search_api_key" json:"search_api_key,omitzero"`
	SearchBaseURL    string `mapstructure:"search_base_url" json:"search_base_url,omitzero"`
	SearchMaxResults int    `mapstructure:"search_max_results" json:"search_max_results,omitzero"`
}

// ExecConfig controls the shell tool. Rules match a program invocation by its
// leading words, such as "git status". Commands that no rule allows and that are
// not read-only wait for the user's approval.
type ExecConfig struct {
	Enabled bool `mapstructure:"enabled" json:"enabled,omitzero"`
	// Allow lists rules for commands that run without asking.
	Allow []string `mapstructure:"allow" json:"allow,omitzero"`
	// Deny lists rules for commands that never run.
	Deny []string `mapstructure:"deny" json:"deny,omitzero"`
}

// WorkspaceConfig defines workspace restrictions
type WorkspaceConfig struct {
	AllowedDirs []string `mapstructure:"allowed_dirs" json:"allowed_dirs,omitzero"`
}

// PluginsConfig controls plugin loading.
type PluginsConfig struct {
	Providers []string `mapstructure:"providers" json:"providers,omitzero"`
	Channels  []string `mapstructure:"channels" json:"channels,omitzero"`
	Tools     []string `mapstructure:"tools" json:"tools,omitzero"`
}

// SkillsConfig controls model-facing skill visibility.
type SkillsConfig struct {
	Disabled []string `mapstructure:"disabled" json:"disabled,omitzero"`
}
