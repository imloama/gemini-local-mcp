package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/viper"
)

type LogConfig struct {
	Level      string `mapstructure:"level"`
	Format     string `mapstructure:"format"`
	Filename   string `mapstructure:"filename"`
	MaxSizeMB  int    `mapstructure:"max_size_mb"`
	MaxBackups int    `mapstructure:"max_backups"`
	MaxAgeDays int    `mapstructure:"max_age_days"`
	Compress   bool   `mapstructure:"compress"`
	AlsoStdout bool   `mapstructure:"also_stdout"`
}

type FSConfig struct {
	AllowedDirs  []string `mapstructure:"allowed_dirs"`
	AllowDelete  bool     `mapstructure:"allow_delete"`
	MaxFileBytes int64    `mapstructure:"max_file_bytes"`
	ExcludedDirs []string `mapstructure:"excluded_dirs"`
}

type SkillConfig struct {
	Enabled             bool          `mapstructure:"enabled"`
	Dir                 string        `mapstructure:"dir"`
	AllowExec           bool          `mapstructure:"allow_exec"`
	ExecTimeout         time.Duration `mapstructure:"exec_timeout"`
	MaxOutputBytes      int64         `mapstructure:"max_output_bytes"`
	AllowedInterpreters []string      `mapstructure:"allowed_interpreters"`
}

type ServerConfig struct {
	Server struct {
		Addr            string        `mapstructure:"addr"`
		MaxMessageBytes int64         `mapstructure:"max_message_bytes"`
		RequestTimeout  time.Duration `mapstructure:"request_timeout"`
	} `mapstructure:"server"`

	WebSocket struct {
		PingInterval time.Duration `mapstructure:"ping_interval"`
		PingTimeout  time.Duration `mapstructure:"ping_timeout"`
	} `mapstructure:"websocket"`

	Auth struct {
		MCPAPIKey   string `mapstructure:"mcp_api_key"`
		AgentAPIKey string `mapstructure:"agent_api_key"`
		AdminAPIKey string `mapstructure:"admin_api_key"`
	} `mapstructure:"auth"`

	Log LogConfig `mapstructure:"log"`

	Storage struct {
		DBPath        string        `mapstructure:"db_path"`
		RetentionDays int           `mapstructure:"retention_days"`
		FlushInterval time.Duration `mapstructure:"flush_interval"`
	} `mapstructure:"storage"`
}

type AgentConfig struct {
	Server struct {
		WSURL  string `mapstructure:"ws_url"`
		APIKey string `mapstructure:"api_key"`
	} `mapstructure:"server"`

	Agent struct {
		ID              string        `mapstructure:"id"`
		MaxMessageBytes int64         `mapstructure:"max_message_bytes"`
		PingInterval    time.Duration `mapstructure:"ping_interval"`
		PingTimeout     time.Duration `mapstructure:"ping_timeout"`
		ReconnectMin    time.Duration `mapstructure:"reconnect_min"`
		ReconnectMax    time.Duration `mapstructure:"reconnect_max"`
	} `mapstructure:"agent"`

	FS     FSConfig    `mapstructure:"fs"`
	Skills SkillConfig `mapstructure:"skills"`
	Log    LogConfig   `mapstructure:"log"`
}

func validateKey(name, val string) error {
	val = strings.TrimSpace(val)
	if len(val) < 16 {
		return fmt.Errorf("安全校验失败: %s 不能为空且长度至少为 16 位", name)
	}
	if strings.HasPrefix(strings.ToUpper(val), "CHANGE_ME") {
		return fmt.Errorf("安全校验失败: 请修改默认占位密钥 %s", name)
	}
	return nil
}

func setLogDefaults(v *viper.Viper, defaultFile, defaultFormat string) {
	v.SetDefault("log.level", "info")
	v.SetDefault("log.format", defaultFormat)
	v.SetDefault("log.filename", defaultFile)
	v.SetDefault("log.max_size_mb", 50)
	v.SetDefault("log.max_backups", 10)
	v.SetDefault("log.max_age_days", 30)
	v.SetDefault("log.compress", true)
	v.SetDefault("log.also_stdout", true)
}

func LoadServerConfig(path string) (*ServerConfig, error) {
	v := viper.New()
	v.SetConfigFile(path)
	v.SetConfigType("yaml")
	v.SetEnvPrefix("MCP_RELAY")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	v.SetDefault("server.addr", "127.0.0.1:8080")
	v.SetDefault("server.max_message_bytes", int64(16*1024*1024))
	v.SetDefault("server.request_timeout", 30*time.Second)
	v.SetDefault("websocket.ping_interval", 20*time.Second)
	v.SetDefault("websocket.ping_timeout", 10*time.Second)
	v.SetDefault("storage.db_path", "./data/stats.db")
	v.SetDefault("storage.retention_days", 90)
	v.SetDefault("storage.flush_interval", 2*time.Second)
	setLogDefaults(v, "./logs/server.log", "json")

	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("读取服务端配置失败: %w", err)
	}

	var cfg ServerConfig
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("解析服务端配置失败: %w", err)
	}

	for name, key := range map[string]string{
		"auth.mcp_api_key":   cfg.Auth.MCPAPIKey,
		"auth.agent_api_key": cfg.Auth.AgentAPIKey,
		"auth.admin_api_key": cfg.Auth.AdminAPIKey,
	} {
		if err := validateKey(name, key); err != nil {
			return nil, err
		}
	}
	return &cfg, nil
}

func LoadAgentConfig(path string) (*AgentConfig, error) {
	v := viper.New()
	v.SetConfigFile(path)
	v.SetConfigType("yaml")
	v.SetEnvPrefix("MCP_AGENT")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	v.SetDefault("agent.id", "default-agent")
	v.SetDefault("agent.max_message_bytes", int64(16*1024*1024))
	v.SetDefault("agent.ping_interval", 25*time.Second)
	v.SetDefault("agent.ping_timeout", 10*time.Second)
	v.SetDefault("agent.reconnect_min", 2*time.Second)
	v.SetDefault("agent.reconnect_max", 30*time.Second)

	v.SetDefault("fs.allowed_dirs", []string{"./workspace"})
	v.SetDefault("fs.allow_delete", false)
	v.SetDefault("fs.max_file_bytes", int64(5*1024*1024))
	v.SetDefault("fs.excluded_dirs", []string{".git", "node_modules", "vendor", ".idea", ".vscode"})

	v.SetDefault("skills.enabled", true)
	v.SetDefault("skills.dir", "./skills")
	v.SetDefault("skills.allow_exec", false)
	v.SetDefault("skills.exec_timeout", 30*time.Second)
	v.SetDefault("skills.max_output_bytes", int64(1*1024*1024))
	v.SetDefault("skills.allowed_interpreters", []string{"bash", "sh", "python3", "python", "node", "go", "pwsh", "powershell"})

	setLogDefaults(v, "./logs/agent.log", "text")

	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("读取 Agent 配置失败: %w", err)
	}

	var cfg AgentConfig
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("解析 Agent 配置失败: %w", err)
	}

	if cfg.Server.WSURL == "" {
		return nil, fmt.Errorf("配置缺少 server.ws_url")
	}
	if err := validateKey("server.api_key", cfg.Server.APIKey); err != nil {
		return nil, err
	}
	if len(cfg.FS.AllowedDirs) == 0 {
		return nil, fmt.Errorf("配置至少需要一个 fs.allowed_dirs 目录")
	}
	return &cfg, nil
}
