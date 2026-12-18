// 更新检查：GitHub Releases 发布（build.sh release），应用内只做检查与
// 引导——发现新版提示版本号，点"前往下载"打开 Release 页，用户下载
// dmg（macOS）/zip（Windows）手动安装。不做应用内自动安装。
package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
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

// updateSource 更新检查：探测 GitHub 最新 release 的版本号（多镜像轮转，
// 免 API 配额）。
type updateSource struct {
	client *http.Client
}

// latestVersion 探测 GitHub 上最新 release 的版本号，不走 API（共享出口
// IP 常被限流）：请求 releases/latest（会 302 到 /tag/v<版本>），经镜像
// 轮转，从重定向 Location 提取 tag。HEAD 不落下载体，开销极小。
func (s *updateSource) latestVersion(ctx context.Context) (string, error) {
	latest := "https://github.com/" + updateRepo + "/releases/latest"
	var lastErr error
	for _, m := range updateMirrors {
		u := latest
		if m != "" {
			u = m + latest
		}
		tag, err := s.probeRedirect(ctx, u)
		if err == nil {
			return tag, nil
		}
		lastErr = err
	}
	return "", lastErr
}

// probeRedirect 请求 url，返回 302 Location 里 /tag/<tag> 的 tag 部分。
func (s *updateSource) probeRedirect(ctx context.Context, url string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, perRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, url, nil)
	if err != nil {
		return "", err
	}
	// 不自动跟随重定向（默认 Client 会跟到 200 终态页，读不到官方
	// Location）；镜像对 302 的处理不一，有的原样透传官方 Location，
	// 有的改写——都含 /tag/<版本>
	c := *s.client
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", fmt.Errorf("%s: 无重定向（%s）", url, resp.Status)
	}
	// Location 形如 .../releases/tag/v0.1.20261219005656（或镜像改写过的
	// 等价路径），取最后一段
	if i := strings.LastIndex(loc, "/tag/"); i >= 0 {
		tag := strings.TrimPrefix(loc[i+5:], "/")
		return tag, nil
	}
	return "", fmt.Errorf("%s: 重定向不含 tag（%s）", url, loc)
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
	checking bool
	err      string // 检查失败信息
	newVer   string // 发现的新版本号（空=已最新）
	notes    string // 新版说明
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

// checkVersion 探测最新 release 的版本号，比当前新则返回 (版本号, "")。
// 当前已是最新返回 ("", "")。时间戳版本单调递增，去掉共同前缀后比数字段。
func (s *updateSource) checkVersion(ctx context.Context) (ver, notes string, err error) {
	tag, err := s.latestVersion(ctx)
	if err != nil {
		return "", "", fmt.Errorf("检查更新失败（网络不通或被限流）: %w", err)
	}
	ver = strings.TrimPrefix(tag, "v")
	cur := mygo.App.Version()
	if ver == "" || ver == cur {
		return "", "", nil
	}
	if compareVersion(ver, cur) <= 0 {
		logf("[更新] 最新 %s 不高于当前 %s，已是最新", ver, cur)
		return "", "", nil
	}
	return ver, "", nil
}

// compareVersion 比较 0.1.<时间戳> 形式的版本号：按 '.' 分段逐段比数字，
// 段数少的前缀对齐 0。时间戳段 13 位纯数字，int64 足够。
func compareVersion(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		av, bv := 0, 0
		if i < len(as) {
			fmt.Sscanf(as[i], "%d", &av)
		}
		if i < len(bs) {
			fmt.Sscanf(bs[i], "%d", &bv)
		}
		if av != bv {
			if av > bv {
				return 1
			}
			return -1
		}
	}
	return 0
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
