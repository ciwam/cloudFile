// cloudfile 主程序。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wangs/cloudFile/app"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/webdav"
)

func main() {
	loadEnv(".env.local")
	base := os.Getenv("WEBDAV_123_URL")
	user := os.Getenv("WEBDAV_123_USERNAME")
	pwd := os.Getenv("WEBDAV_123_PASSWORD")
	if base == "" || user == "" || pwd == "" {
		fmt.Fprintln(os.Stderr, "缺少 .env.local 配置（WEBDAV_123_URL/USERNAME/PASSWORD）")
		os.Exit(1)
	}

	cachePath := cachePath()
	store, err := cache.Open(cachePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开缓存失败:", err)
		os.Exit(1)
	}
	defer store.Close()

	fs := webdav.New(webdav.Config{BaseURL: base, Username: user, Password: pwd})
	if err := app.Run(fs, store); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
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
