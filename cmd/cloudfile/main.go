// cloudfile 主程序。凭据密文存 SQLite（AES-GCM），密钥存系统级存储，
// 首次运行从 .env.local 导入。
package main

import (
	"fmt"
	"os"
	"os/exec"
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
		alertFatal("缓存数据库打开失败", err.Error()+"\n\n路径: "+cachePath())
		os.Exit(1)
	}
	defer store.Close()

	// 凭据：密文存 SQLite（AES-GCM），密钥存系统级存储（macOS Keychain）。
	// 首次运行从 .env.local 导入。解密失败（密钥被拒/不一致）不直接退出，
	// 给用户重置入口——静默退出用户只能全网搜 index.db 在哪。
	var creds *credentials.Store
	var c credentials.Creds
	for attempt := 0; attempt < 2; attempt++ {
		creds, err = credentials.Open(store)
		if err == nil {
			c, err = creds.Load()
		}
		if err == nil {
			break
		}
		if !recoverCredentials(err) {
			os.Exit(1)
		}
		// 重置成功：重开缓存库（原句柄指向已删文件），再试一次
		store.Close()
		store, err = cache.Open(cachePath())
		if err != nil {
			alertFatal("缓存数据库重新打开失败", err.Error())
			os.Exit(1)
		}
	}
	if err != nil {
		alertFatal("凭据初始化失败", err.Error())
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
	name := "cloudFile"
	// dev 模式（文件密钥）与正式版（Keychain 密钥）密钥不同，共用缓存库
	// 会互解不开密文（正式版启动报凭据解密失败）。dev 数据隔离到独立目录。
	if os.Getenv("CLOUDFILE_KEY_FILE") == "1" {
		name = "cloudFile-dev"
	}
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(p, 0o700); err != nil {
		p = os.TempDir()
	}
	return filepath.Join(p, "index.db")
}

// alertFatal 主窗口未起时的致命错误提示（osascript，图形界面兜底——
// 打包版用户看不到 stderr）。
func alertFatal(title, msg string) {
	fmt.Fprintf(os.Stderr, "%s: %s\n", title, msg)
	script := fmt.Sprintf(`display dialog %q with title %q buttons {"好"} default button "好" with icon stop`, msg, title)
	_ = exec.Command("osascript", "-e", script).Run()
}

// recoverCredentials 凭据解密/读取失败的恢复流程：弹窗说明原因，用户
// 可选重置（删除缓存库与系统密钥，回到首次启动状态，重新导入凭据）。
// 返回 true 表示已重置、调用方可重试初始化；false 表示用户放弃。
func recoverCredentials(cause error) bool {
	msg := fmt.Sprintf(
		"本地凭据无法解密（%v）。\n\n"+
			"常见原因：系统钥匙串中的密钥被删除或访问被拒绝。\n\n"+
			"「重置」将删除本地缓存数据库与旧密钥（云端文件不受影响），"+
			"应用回到首次启动状态，你需要重新配置网盘账号。", cause)
	// icon caution 而非 warning：部分 macOS 版本 icon warning 常量缺资源，
	// AppleScript 报 -192"资源没有找到"，弹窗静默失败（双击启动即表现为闪退）
	script := fmt.Sprintf(`display dialog %q with title "凭据无法读取" buttons {"退出", "重置"} default button "重置" with icon caution`,
		msg)
	out, err := exec.Command("osascript", "-e", script).Output()
	if err != nil {
		// 弹窗失败（无图形环境）：退回 stderr 提示
		fmt.Fprintln(os.Stderr, "凭据读取失败（可删除缓存库重置）:", cause, "\n路径:", cachePath())
		return false
	}
	if !strings.Contains(string(out), "重置") {
		return false
	}
	// 删缓存库 + 系统密钥（文件模式连 key.bin 一起）
	var errs []string
	if err := os.Remove(cachePath()); err != nil && !os.IsNotExist(err) {
		errs = append(errs, "缓存库: "+err.Error())
	}
	if os.Getenv("CLOUDFILE_KEY_FILE") == "1" {
		if path, err := credentials.KeyFilePath(); err == nil {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, "密钥文件: "+err.Error())
			}
		}
	} else if err := credentials.DeleteSystemKey(); err != nil {
		errs = append(errs, "系统密钥: "+err.Error())
	}
	if len(errs) > 0 {
		alertFatal("重置未完成", strings.Join(errs, "\n")+"\n\n请手动删除后重启: "+cachePath())
		return false
	}
	return true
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
