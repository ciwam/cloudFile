// 更新检查：GitHub Releases 发布签名更新档（mygo build 自动产出），
// 应用内多源检查 + 下载。检查与下载都先试国内加速镜像、再回退官方——
// 直连 objects.githubusercontent.com 在国内普遍超时。
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/egoist/mygo"
)

// updateRepo GitHub 仓库（owner/name），Release 由 build.sh release 发布。
const updateRepo = "ciwam/cloudFile"

// updateMirrors 国内下载加速镜像（依次尝试，最后一个官方源兜底）。
// 镜像只改写 github.com 的下载地址（releases/download/...），路径原样
// 拼接。顺序按实测可用性排（2026-12）：gh-proxy.com 通、ghfast.top 通、
// ghproxy.net 当前连不通——排后面只作备用，别让它先耗超时预算。
var updateMirrors = []string{
	"https://gh-proxy.com/",
	"https://ghfast.top/",
	"https://ghproxy.net/",
	"", // 官方直连兜底
}

// perRequestTimeout 单请求超时（连接+响应头）。多源依次尝试，单源卡死
// 不能拖垮整个检查。
const perRequestTimeout = 6 * time.Second

// checkTimeout 整个检查的总预算：镜像列表可能逐个试，给足轮转余量。
const checkTimeout = 30 * time.Second

// UpdateSource 实现 mygo.UpdateSource：Manifest 读最新 release 的
// update-<platform>.json（GitHub API 拿 release 元数据，资产直链交给
// Open），Open 按镜像列表依次尝试下载。
type updateSource struct {
	client *http.Client
}

// manifestName 各平台的更新清单名（与 mygo build 产出一致）。
func manifestName() string {
	arch := runtime.GOARCH
	return "update-" + runtime.GOOS + "-" + arch + ".json"
}

// releaseAPI 最新 release（用户要求 tag 只保留一个：每次发布删旧打新，
// latest 永远指向唯一 release）。
const releaseAPI = "https://api.github.com/repos/" + updateRepo + "/releases/latest"

func (s *updateSource) Manifest(ctx context.Context, prereleases bool) (io.ReadCloser, error) {
	// 首选 releases/latest/download/<清单> 直链（经镜像，无需 API 配额，
	// 共享出口 IP 被 GitHub API 限流时也能用）；失败再走 API 拿完整
	// release 信息（能报告版本号与"没有发布过"这类友好错误）。
	name := manifestName()
	latest := "https://github.com/" + updateRepo + "/releases/latest/download/" + name
	if rc, err := s.Open(ctx, latest); err == nil {
		return rc, nil
	}
	rc, err := s.get(ctx, releaseAPI)
	if err != nil {
		return nil, fmt.Errorf("检查更新失败（网络不通或被限流）: %w", err)
	}
	defer rc.Close()
	var rel struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name       string `json:"name"`
			BrowserURL string `json:"browser_download_url"`
			APIURL     string `json:"url"` // API 资产直链（直连快时用）
			Size       int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("解析更新信息失败: %w", err)
	}
	for _, a := range rel.Assets {
		if a.Name != name {
			continue
		}
		// 清单内容经镜像抓（资产直链的镜像形式），失败回退 API 直链
		if rc, err := s.Open(ctx, a.BrowserURL); err == nil {
			return rc, nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.APIURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/octet-stream")
		resp, err := s.client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("读取更新清单失败: %s", resp.Status)
		}
		return resp.Body, nil
	}
	return nil, fmt.Errorf("最新发布 %s 没有当前平台（%s）的更新包", rel.TagName, name)
}

// Open 下载文件（清单或更新档）：依次试镜像，都失败再官方直连。
func (s *updateSource) Open(ctx context.Context, url string) (io.ReadCloser, error) {
	var lastErr error
	for _, m := range updateMirrors {
		u := url
		if m != "" {
			u = m + url
		}
		rc, err := s.get(ctx, u)
		if err == nil {
			return rc, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (s *updateSource) get(ctx context.Context, url string) (io.ReadCloser, error) {
	// 单请求独立超时：外层 ctx 是整个检查的总预算，一个连不通的镜像
	// 不能把它耗光（否则可用镜像没轮到就整体失败）
	reqCtx, cancel := context.WithTimeout(ctx, perRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

// updateState 更新检查的 UI 状态（主线程读写，win.Update 写回）。
type updateState struct {
	checking   bool
	err        string // 检查/下载/安装失败信息
	available  *mygo.Update
	progress   float32 // 安装下载进度 0-1，<0 表示进行中未知
	installing bool
	done       bool // 安装完成，提示重启
}

// checkForUpdate 检查更新（后台 goroutine 调用）。结果经 win.Update 写回。
func (a *App) checkForUpdate() {
	win := a.win
	a.Safego("checkForUpdate", func() {
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		defer cancel()
		src := &updateSource{client: &http.Client{}}
		mygo.Updater.SetSource(src)
		upd, err := mygo.Updater.Check(ctx)
		win.Update(func() {
			a.upd.checking = false
			if err != nil {
				a.upd.err = updateErrText(err)
				return
			}
			a.upd.available = upd
			if upd != nil {
				logf("[更新] 发现新版本 %s", upd.Version)
			}
		})
	})
}

// updateErrText 把 mygo 更新检查的错误转成用户能看懂的短句（去掉
// "mygo: checking for updates:" 前缀，请求细节进日志）。
func updateErrText(err error) string {
	msg := err.Error()
	for _, p := range []string{"mygo: checking for updates: ", "mygo: "} {
		msg = strings.TrimPrefix(msg, p)
	}
	logf("[更新] 检查失败: %v", err)
	return msg
}

// installUpdate 下载并安装更新（后台 goroutine）：校验签名后原子替换
// 应用，完成后提示重启（App.Relaunch 由用户点"重启应用"触发）。
func (a *App) installUpdate() {
	upd := a.upd.available
	if upd == nil {
		return
	}
	win := a.win
	a.Safego("installUpdate", func() {
		ctx := context.Background()
		err := upd.Install(ctx, func(downloaded, total int64) {
			frac := float32(0)
			if total > 0 {
				frac = float32(downloaded) / float32(total)
			} else {
				frac = -1
			}
			win.Update(func() { a.upd.progress = frac })
		})
		win.Update(func() {
			a.upd.installing = false
			if err != nil {
				a.upd.err = err.Error()
				return
			}
			a.upd.done = true
			logf("[更新] 已安装 %s，等待重启", upd.Version)
		})
	})
}

// versionLabel 当前应用版本显示（打包时 -version 注入；dev 空则"开发版"）。
func versionLabel() string {
	v := strings.TrimSpace(mygo.App.Version())
	if v == "" {
		return "开发版"
	}
	return v
}
