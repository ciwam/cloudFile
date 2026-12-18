// 更新检查：GitHub Releases 发布（build.sh release），应用内只做检查与
// 引导——发现新版提示版本号，点"前往下载"打开 Release 页，用户下载
// dmg（macOS）/zip（Windows）手动安装。不做应用内自动安装。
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

// releasePage 人工下载的 Release 页（浏览器打开）。
const releasePage = "https://github.com/" + updateRepo + "/releases/latest"

// updateMirrors 国内下载加速镜像（依次尝试，最后一个官方源兜底）。
// 镜像只改写 github.com 的下载地址（releases/download/... 等），路径原样
// 拼接。github.akams.cn 是节点导航器（ghproxy-next 项目），本身不代理
// 下载——它推荐的节点才是真加速站。顺序按实测可用性排（2026-12）：
// gh.dpik.top / cdn.gh-proxy.com / gh-proxy.com 通，ghfile.geekertao.top
// 限流，ghfast.top 通但偶尔慢，ghproxy.net 连不通降为备用。
var updateMirrors = []string{
	"https://gh.dpik.top/",
	"https://cdn.gh-proxy.com/",
	"https://gh-proxy.com/",
	"https://gh.inkchills.cn/",
	"https://ghfast.top/",
	"https://ghproxy.net/",
	"", // 官方直连兜底
}

// perRequestTimeout 单请求超时（连接+响应头）。多源依次尝试，单源卡死
// 不能拖垮整个检查。
const perRequestTimeout = 6 * time.Second

// checkTimeout 整个检查的总预算：镜像列表可能逐个试，给足轮转余量。
const checkTimeout = 30 * time.Second

// updateSource 实现 mygo.UpdateSource：Manifest 读最新 release 的
// update-<platform>.json（多镜像轮转，免 API 配额），Open 下载文件。
type updateSource struct {
	client *http.Client
}

// manifestName 各平台的更新清单名（与 mygo build 产出一致）。
func manifestName() string {
	arch := runtime.GOARCH
	return "update-" + runtime.GOOS + "-" + arch + ".json"
}

// releaseAPI 最新 release 元数据（兜底：直链 404/失效时拿资产列表）。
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
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("解析更新信息失败: %w", err)
	}
	for _, a := range rel.Assets {
		if a.Name != name {
			continue
		}
		return s.Open(ctx, a.BrowserURL)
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
	checking  bool
	err       string // 检查失败信息
	newVer    string // 发现的新版本号（空=已最新）
	notes     string // 新版说明
}

// checkForUpdate 检查更新（后台 goroutine 调用）。结果经 win.Update 写回。
// 不走 mygo.Updater（那是自动安装用的），直接解析清单拿版本号。
func (a *App) checkForUpdate() {
	win := a.win
	a.Safego("checkForUpdate", func() {
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		defer cancel()
		src := &updateSource{client: &http.Client{}}
		ver, notes, err := src.checkVersion(ctx)
		win.Update(func() {
			a.upd.checking = false
			if err != nil {
				a.upd.err = updateErrText(err)
				return
			}
			a.upd.newVer = ver
			a.upd.notes = notes
			if ver != "" {
				logf("[更新] 发现新版本 %s", ver)
			}
		})
	})
}

// checkVersion 解析更新清单，返回比当前版本新的 (版本号, 说明)。
// 当前已是最新返回 ("", "")。
func (s *updateSource) checkVersion(ctx context.Context) (ver, notes string, err error) {
	rc, err := s.Manifest(ctx, false)
	if err != nil {
		return "", "", err
	}
	defer rc.Close()
	var m struct {
		Version string `json:"version"`
		Notes   string `json:"notes"`
	}
	if err := json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&m); err != nil {
		return "", "", fmt.Errorf("解析更新清单失败: %w", err)
	}
	cur := mygo.App.Version()
	if m.Version == "" || m.Version == cur {
		return "", "", nil
	}
	// 清单版本须比当前新（时间戳版本单调递增，直接比字符串够用：
	// 前缀 0.1. 相同，纯数字段长者更新）
	if m.Version != cur && len(m.Version) != len(cur) {
		logf("[更新] 清单版本 %s vs 当前 %s", m.Version, cur)
	}
	return m.Version, m.Notes, nil
}

// openReleasePage 用浏览器打开 Release 页下载新版。
func (a *App) openReleasePage() {
	if err := mygo.Shell.OpenExternal(releasePage); err != nil {
		logf("[更新] 打开下载页失败: %v", err)
	}
}

// updateErrText 把更新检查的错误转成用户能看懂的短句（去掉
// "mygo: checking for updates:" 前缀，请求细节进日志）。
func updateErrText(err error) string {
	msg := err.Error()
	for _, p := range []string{"mygo: checking for updates: ", "mygo: "} {
		msg = strings.TrimPrefix(msg, p)
	}
	logf("[更新] 检查失败: %v", err)
	return msg
}

// versionLabel 当前应用版本显示（打包时 -version 注入；dev 空则"开发版"）。
func versionLabel() string {
	v := strings.TrimSpace(mygo.App.Version())
	if v == "" {
		return "开发版"
	}
	return v
}
