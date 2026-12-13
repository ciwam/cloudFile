// cloudfile 主程序。凭据密文存 SQLite（AES-GCM），密钥存系统级存储，
// 首次运行从 .env.local 导入。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"

	"github.com/wangs/cloudFile/app"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/config"
	"github.com/wangs/cloudFile/credentials"
	"github.com/wangs/cloudFile/webdav"
)

func main() {
	store, err := cache.Open(cachePath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开缓存失败:", err)
		os.Exit(1)
	}
	defer store.Close()

	// 凭据：密文存 SQLite（AES-GCM），密钥存系统级存储（macOS Keychain）。
	// 首次运行从 .env.local 导入。
	creds, err := credentials.Open(store)
	if err != nil {
		fmt.Fprintln(os.Stderr, "凭据初始化失败:", err)
		os.Exit(1)
	}
	c, err := creds.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取凭据失败:", err)
		os.Exit(1)
	}
	if c.Username == "" || c.Password == "" {
		loadEnv(".env.local")
		envUser := os.Getenv("WEBDAV_123_USERNAME")
		envPwd := os.Getenv("WEBDAV_123_PASSWORD")
		if envUser == "" || envPwd == "" {
			fmt.Fprintln(os.Stderr, "缺少凭据：请配置 .env.local（WEBDAV_123_URL/USERNAME/PASSWORD，可选 WEBDAV_NAME）后重启，应用会导入")
			os.Exit(1)
		}
		c = credentials.Creds{
			Server:   os.Getenv("WEBDAV_123_URL"),
			Username: envUser,
			Password: envPwd,
			Name:     os.Getenv("WEBDAV_NAME"),
		}
		if err := creds.Save(c.Server, c.Username, c.Password, c.Name); err != nil {
			fmt.Fprintln(os.Stderr, "凭据保存失败（本次会话用内存值）:", err)
		}
	} else if envName := loadEnvValue(".env.local", "WEBDAV_NAME"); envName != "" && envName != c.Name {
		// 存量凭据 + env 配了新的显示名：只更新名称，不动地址账号密码
		if err := creds.Save(c.Server, c.Username, c.Password, envName); err != nil {
			fmt.Fprintln(os.Stderr, "显示名更新失败（本次用库内值）:", err)
		} else {
			c.Name = envName
		}
	}
	if c.Server == "" {
		c.Server = config.DefaultServer // 凭据里没存地址时用默认
	}

	fs := webdav.New(webdav.Config{BaseURL: c.Server, Username: c.Username, Password: c.Password})
	if err := app.Run(fs, store, creds, c.Name); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = mygo.App
}

func cachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	p := filepath.Join(dir, "cloudFile")
	if err := os.MkdirAll(p, 0o700); err != nil {
		p = os.TempDir()
	}
	return filepath.Join(p, "index.db")
}

func loadEnv(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			os.Setenv(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
}

// loadEnvValue 只读 env 文件里单个键的值（不写入进程环境）。
func loadEnvValue(path, key string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
