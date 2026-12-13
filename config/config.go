// Package config 管理应用配置与凭据：密码存 macOS Keychain（mygo.Secrets），
// 非敏感配置存用户配置目录。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Config 非敏感配置（凭据密文在缓存库，密钥在系统级存储——见 credentials 包）。
type Config struct {
	// 传输与缓存
	UploadConcurrency   int `json:"upload_concurrency"`
	DownloadConcurrency int `json:"download_concurrency"`
	// 临时下载目录保留天数
	TempFileDays int `json:"temp_file_days"`
	// 空格预览的文本大小上限（MB）
	TextPreviewMB int `json:"text_preview_mb"`
	// 上传后删本地副本（默认关）
	DeleteAfterUpload bool `json:"delete_after_upload"`
	// 上传确认框
	ConfirmDelete bool `json:"confirm_delete"`
	// 本地文件页启动时打开的目录（空 = 用户主目录）
	LocalStartDir string `json:"local_start_dir"`
	// 启动自动校验范围："three"（根目录起三层，默认）或 "tree"（整树一次拉取）
	VerifyMode string `json:"verify_mode"`
	// 文件列表排序（本地/云端各一组）：列名 + 是否倒序
	LocalSortCol   string `json:"local_sort_col"`
	LocalSortDesc  bool   `json:"local_sort_desc"`
	CloudSortCol   string `json:"cloud_sort_col"`
	CloudSortDesc  bool   `json:"cloud_sort_desc"`
	// MCP：允许 AI 代理通过本地 MCP 服务连接
	MCPEnabled bool `json:"mcp_enabled"`
	MCPPort    int  `json:"mcp_port"`
}

// Default 默认配置。
func Default() *Config {
	return &Config{
		UploadConcurrency:   3,
		DownloadConcurrency: 3,
		TempFileDays:        7,
		TextPreviewMB:       5,
		DeleteAfterUpload:   false,
		ConfirmDelete:       true,
		VerifyMode:          "three",
		MCPEnabled:          false,
		MCPPort:             27879,
	}
}

// VerifyThree 报告启动自动校验是否为"根目录起三层"模式（false = 整树）。
func (c *Config) VerifyThree() bool { return c.VerifyMode != "tree" }

// Dir 配置目录。
func Dir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	// dev 模式与正式版隔离（配置/传输记录互不污染；缓存库同步隔离，
	// 见 cmd/cloudfile cachePath——密钥体系不同，数据不能互通）
	name := "cloudFile"
	if os.Getenv("CLOUDFILE_KEY_FILE") == "1" {
		name = "cloudFile-dev"
	}
	p := filepath.Join(base, name)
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
	if cfg.VerifyMode == "" {
		cfg.VerifyMode = "three"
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

// DefaultServer 默认 WebDAV 地址（凭据里未单独存地址时使用）。
const DefaultServer = "https://webdav.123pan.cn/webdav"
