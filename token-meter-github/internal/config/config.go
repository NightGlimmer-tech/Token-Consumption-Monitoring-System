package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 是启动时从配置文件读入的全部设置。
type Config struct {
	Listen              string `yaml:"listen"`
	BasePath            string `yaml:"base_path"`
	Timezone            string `yaml:"timezone"`
	Currency            string `yaml:"currency"`
	AdminPassword       string `yaml:"admin_password"`
	SessionSecret       string `yaml:"session_secret"`
	ProxyTimeoutSeconds int    `yaml:"proxy_timeout_seconds"`
	MySQL               MySQL  `yaml:"mysql"`
}

// MySQL 是用量库的连接信息。
type MySQL struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	Database string `yaml:"database"`
}

// Load 读取配置并补上缺省值。口令仍是占位文字时拒绝启动。
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("读取配置文件: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("解析配置文件: %w", err)
	}
	if cfg.Listen == "" {
		cfg.Listen = "0.0.0.0:8787"
	}
	cfg.BasePath = strings.TrimSpace(cfg.BasePath)
	cfg.BasePath = strings.TrimRight(cfg.BasePath, "/")
	if cfg.BasePath == "/" {
		cfg.BasePath = ""
	}
	if cfg.BasePath != "" && !strings.HasPrefix(cfg.BasePath, "/") {
		return Config{}, fmt.Errorf("base_path 要以 / 开头")
	}
	if cfg.Timezone == "" {
		cfg.Timezone = "Asia/Shanghai"
	}
	if cfg.Currency == "" {
		cfg.Currency = "CNY"
	}
	if cfg.ProxyTimeoutSeconds <= 0 {
		cfg.ProxyTimeoutSeconds = 900
	}
	if len(cfg.AdminPassword) < 8 || strings.Contains(cfg.AdminPassword, "please-change") {
		return Config{}, fmt.Errorf("请在配置里设置至少 8 位的 admin_password")
	}
	if len(cfg.SessionSecret) < 16 || strings.Contains(cfg.SessionSecret, "please-change") {
		return Config{}, fmt.Errorf("请在配置里设置至少 16 位的 session_secret")
	}
	if cfg.MySQL.Host == "" || cfg.MySQL.User == "" || cfg.MySQL.Database == "" {
		return Config{}, fmt.Errorf("mysql.host、mysql.user、mysql.database 都要填写")
	}
	if cfg.MySQL.Port == 0 {
		cfg.MySQL.Port = 3306
	}
	return cfg, nil
}

// Symbol 返回货币符号，看板和单价表用它。
func (c Config) Symbol() string {
	switch strings.ToUpper(c.Currency) {
	case "CNY", "RMB":
		return "¥"
	case "USD":
		return "$"
	default:
		return c.Currency + " "
	}
}
