// Package config 管理应用配置与凭据：密码存 macOS Keychain（mygo.Secrets），
// 非敏感配置存用户配置目录。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/egoist/mygo"
)

// Config 非敏感配置（凭据在 Keychain）。
type Config struct {
	Server   string `json:"server"`
	Username string `json:"username"`
	// 传输与缓存
	UploadConcurrency   int `json:"upload_concurrency"`
	DownloadConcurrency int `json:"download_concurrency"`
	// 临时下载目录保留天数
	TempFileDays int `json:"temp_file_days"`
	// 上传后删本地副本（默认关）
	DeleteAfterUpload bool `json:"delete_after_upload"`
	// 上传确认框
	ConfirmDelete bool `json:"confirm_delete"`
	// 本地文件页启动时打开的目录（空 = 用户主目录）
	LocalStartDir string `json:"local_start_dir"`
	// MCP：允许 AI 代理通过本地 MCP 服务连接
	MCPEnabled bool `json:"mcp_enabled"`
	MCPPort    int  `json:"mcp_port"`
}

// Default 默认配置。
func Default() *Config {
	return &Config{
		Server:              "https://webdav.123pan.cn/webdav",
		UploadConcurrency:   3,
		DownloadConcurrency: 3,
		TempFileDays:        7,
		DeleteAfterUpload:   false,
		ConfirmDelete:       true,
		MCPEnabled:          false,
		MCPPort:             27879,
	}
}

// Dir 配置目录。
func Dir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	p := filepath.Join(base, "cloudFile")
	_ = os.MkdirAll(p, 0o700)
	return p
}

func path() string { return filepath.Join(Dir(), "config.json") }

// Load 读配置；无文件返回默认值。
func Load() (*Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("解析配置 %s: %w", path(), err)
	}
	if cfg.MCPPort <= 0 {
		cfg.MCPPort = 27879
	}
	return cfg, nil
}

// Save 写配置（0600，仅当前用户可读）。
func (c *Config) Save() error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path(), data, 0o600)
}

const passwordKey = "webdav-password"

// SavePassword 存密码进 Keychain。
func SavePassword(pwd string) error {
	return mygo.Secrets.Set(passwordKey, []byte(pwd))
}

// LoadPassword 从 Keychain 读密码。
func LoadPassword() (string, error) {
	b, err := mygo.Secrets.Get(passwordKey)
	return string(b), err
}

// PasswordStored 密码是否已存。
func PasswordStored() bool {
	_, err := LoadPassword()
	return err == nil
}

// ClearPassword 删除 Keychain 中的密码。
func ClearPassword() error {
	return mygo.Secrets.Delete(passwordKey)
}
