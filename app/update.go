// 更新检查与自动更新：GitHub Releases 发布（build.sh release）。
// 检查：HEAD releases/latest 读 302 Location 提取最新版本号（多镜像轮转，
// 免 API 配额）。下载：发现新版后台经镜像下载安装包（dmg/zip）+ SHA256
// 校验，完成后弹窗询问"现在安装 / 稍后"；安装时替换自身后重启。
package app

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
// 下载——它推荐的节点才是真加速站。顺序按实测可用性排（2026-12）。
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

// downloadTimeout 整个安装包下载的总预算（大包 + 慢镜像）。
const downloadTimeout = 30 * time.Minute

// assetName 当前平台的 Release 安装包名（与 build.sh 产物一致）。
func assetName(version string) string {
	if runtime.GOOS == "darwin" {
		return "cloudfile-" + version + "-arm64.dmg"
	}
	// Windows 绿色版 zip（版本号在内部 exe 上，zip 名固定）
	return "cloudFile-windows-amd64.zip"
}

// updateSource 更新检查与下载：探测最新版本号、经镜像下载安装包。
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

// download 经镜像轮转下载 url 到 path，progress 每 512KB 报一次
// (已下载, 总量; 总量未知为 -1)。多镜像依次尝试：先拿 Content-Length
// 起步，读失败（连接中断/停滞）就换下一个镜像重来。
func (s *updateSource) download(ctx context.Context, url, path string, progress func(done, total int64)) error {
	var lastErr error
	for _, m := range updateMirrors {
		u := url
		if m != "" {
			u = m + url
		}
		err := s.downloadOne(ctx, u, path, progress)
		if err == nil {
			return nil
		}
		lastErr = err
		logf("[更新] 镜像失败，换下一个: %v", err)
	}
	return lastErr
}

func (s *updateSource) downloadOne(ctx context.Context, url, path string, progress func(done, total int64)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	total := resp.ContentLength // -1 = 未知
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	buf := make([]byte, 512<<10)
	var done int64
	lastReport := time.Now()
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				f.Close()
				return werr
			}
			done += int64(n)
			// 进度回调节流到 100ms 一次（win.Update 每次都触发重绘）
			if progress != nil && time.Since(lastReport) >= 100*time.Millisecond {
				lastReport = time.Now()
				progress(done, total)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			return rerr
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if progress != nil {
		progress(done, done) // 终态：100%
	}
	return nil
}

// fetchSHA256 经镜像下载 SHA256SUMS，返回 name 对应的十六进制摘要。
func (s *updateSource) fetchSHA256(ctx context.Context, name string) (string, error) {
	sumsURL := "https://github.com/" + updateRepo + "/releases/latest/download/SHA256SUMS"
	var lastErr error
	for _, m := range updateMirrors {
		u := sumsURL
		if m != "" {
			u = m + sumsURL
		}
		rc, err := s.get(ctx, u)
		if err != nil {
			lastErr = err
			continue
		}
		data, err := io.ReadAll(io.LimitReader(rc, 64<<10))
		rc.Close()
		if err != nil {
			lastErr = err
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[1] == name {
				return fields[0], nil
			}
		}
		return "", fmt.Errorf("SHA256SUMS 里没有 %s", name)
	}
	return "", lastErr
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

// updateState 更新检查与下载的 UI 状态（主线程读写，win.Update 写回）。
type updateState struct {
	checking    bool
	err         string  // 检查/下载失败信息
	newVer      string  // 发现的新版本号（空=已最新）
	downloading bool    // 后台下载中
	progress    float64 // 下载进度 0-1
	downloaded  string  // 已下载完成的安装包路径（等待安装确认）
	installing  bool    // 正在覆盖安装（此刻到进程退出）
}

// checkForUpdate 检查更新（后台 goroutine 调用）。结果经 win.Update 写回。
func (a *App) checkForUpdate() {
	win := a.win
	a.Safego("checkForUpdate", func() {
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		defer cancel()
		src := &updateSource{client: &http.Client{}}
		ver, err := src.checkVersion(ctx)
		win.Update(func() {
			a.upd.checking = false
			if err != nil {
				a.upd.err = updateErrText(err)
				return
			}
			a.upd.newVer = ver
			if ver != "" {
				logf("[更新] 发现新版本 %s", ver)
			}
		})
	})
}

// checkVersion 探测最新 release 的版本号，比当前新则返回版本号。
// 当前已是最新返回 ""。
func (s *updateSource) checkVersion(ctx context.Context) (string, error) {
	tag, err := s.latestVersion(ctx)
	if err != nil {
		return "", fmt.Errorf("检查更新失败（网络不通或被限流）: %w", err)
	}
	ver := strings.TrimPrefix(tag, "v")
	cur := mygo.App.Version()
	if ver == "" || ver == cur {
		return "", nil
	}
	if compareVersion(ver, cur) <= 0 {
		logf("[更新] 最新 %s 不高于当前 %s，已是最新", ver, cur)
		return "", nil
	}
	return ver, nil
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

// startDownload 发现新版后的"下载更新"：后台经镜像下载安装包 + SHA256
// 校验，完成后置 downloaded，UI 弹窗询问"现在安装 / 稍后"。
func (a *App) startDownload() {
	ver := a.upd.newVer
	if ver == "" || a.upd.downloading {
		return
	}
	win := a.win
	a.Safego("updateDownload", func() {
		ctx, cancel := context.WithTimeout(context.Background(), downloadTimeout)
		defer cancel()
		src := &updateSource{client: &http.Client{}}
		name := assetName(ver)
		url := "https://github.com/" + updateRepo + "/releases/download/v" + ver + "/" + name
		tmp, err := os.MkdirTemp("", "cloudfile-update-")
		if err != nil {
			win.Update(func() { a.upd.err = "创建临时目录失败: " + err.Error() })
			return
		}
		pkg := filepath.Join(tmp, name)
		win.Update(func() { a.upd.downloading = true })
		logf("[更新] 开始下载 %s", url)
		err = src.download(ctx, url, pkg, func(done, total int64) {
			frac := 0.0
			if total > 0 {
				frac = float64(done) / float64(total)
			}
			win.Update(func() { a.upd.progress = frac })
		})
		if err == nil {
			// SHA256 校验（Release 有 SHA256SUMS 时；拿不到摘要则跳过——
			// 镜像改写过的内容会导致传输损坏，但极少见，安装包还有
			// macOS 签名校验兜底）
			want, serr := src.fetchSHA256(ctx, name)
			if serr == nil {
				if !verifySHA256(pkg, want) {
					err = fmt.Errorf("校验和不匹配（下载损坏），已重试仍失败则请从 Release 页手动下载")
					os.Remove(pkg)
				}
			} else {
				logf("[更新] 拿不到校验和，跳过校验: %v", serr)
			}
		}
		win.Update(func() {
			a.upd.downloading = false
			if err != nil {
				a.upd.err = err.Error()
				return
			}
			a.upd.downloaded = pkg
			// 弹"现在安装/稍后"确认（Modal 在设置弹窗上层，看得见）
			a.confirmUpdateInstall = true
			logf("[更新] 下载完成 %s（%.1f MB）", pkg, float64(fileSize(pkg))/(1<<20))
		})
	})
}

// verifySHA256 文件内容 SHA-256 与 want（十六进制）比对。
func verifySHA256(path, want string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == strings.ToLower(want)
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// installDownloaded 安装已下载的更新：覆盖安装自身后重启。弹窗确认
// "现在安装"后调用。installing 置位后 UI 显示"正在安装…"直到进程退出。
func (a *App) installDownloaded() {
	pkg := a.upd.downloaded
	if pkg == "" || a.upd.installing {
		return
	}
	a.upd.installing = true
	logf("[更新] 开始覆盖安装 %s", pkg)
	// 提前放行退出确认（传输中 OnBeforeQuit 会拦 Quit）
	a.quitConfirmed = true
	win := a.win
	a.Safego("updateInstall", func() {
		// 安装动作不在进程退出路径上抢跑：先做文件替换，最后 Quit
		var err error
		switch runtime.GOOS {
		case "darwin":
			err = installMacOS(pkg)
		case "windows":
			err = installWindows(pkg)
		default:
			err = fmt.Errorf("暂不支持 %s 的自动安装", runtime.GOOS)
		}
		if err != nil {
			logf("[更新] 安装失败: %v", err)
			win.Update(func() {
				a.upd.installing = false
				a.upd.err = "安装失败: " + err.Error()
			})
			return
		}
		logf("[更新] 安装完成，重启应用")
		win.Update(func() { mygo.App.Relaunch() })
	})
}

// installMacOS macOS：挂载 dmg，把里面的 .app 覆盖到 .app 所在目录。
// 应用签名稳定（cloudFile Dev 证书），覆盖后 Keychain 授权仍有效。
func installMacOS(dmg string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	appDir := filepath.Dir(filepath.Dir(filepath.Dir(exe))) // .app/Contents/MacOS/exe → .app 所在目录
	if !strings.HasSuffix(appDir, ".app") {
		return fmt.Errorf("应用不在 .app 内（%s），请手动安装", appDir)
	}
	helper, err := writeInstallScript(dmg, appDir)
	if err != nil {
		return err
	}
	// 脚本后台跑：卸载+替换+重开，进程退出不阻塞 Quit
	cmd := exec.Command("/bin/bash", helper)
	if err := cmd.Start(); err != nil {
		return err
	}
	return nil
}

// writeInstallScript 生成安装脚本：等几秒让旧进程退出 → 挂载 dmg →
// 备份旧 .app → 覆盖 → 卸载 → 重开应用。写到临时目录（更新包同目录）。
// {{ }} 是 fmt 转义 bash 大括号的占位（bash 里无实际含义，替换后无害）。
func writeInstallScript(dmg, appDir string) (string, error) {
	app := appDir // /Applications/cloudFile.app
	script := filepath.Join(filepath.Dir(dmg), "install.sh")
	content := fmt.Sprintf(`#!/bin/bash
set -e
sleep 3
MNT=$(mktemp -d)
hdiutil attach -nobrowse -quiet -mountpoint "$MNT" %q
SRC=$(find "$MNT" -maxdepth 2 -name "*.app" -type d | head -1)
if [ -z "$SRC" ]; then echo "dmg 里没有 .app"; exit 1; fi
rm -rf %q.update-bak
mv %q %q.update-bak
cp -R "$SRC" %q
hdiutil detach -quiet "$MNT"
rm -rf "$MNT"
open %q
`, dmg, app, app, app, app, app)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		return "", err
	}
	return script, nil
}

// installWindows Windows 绿色版：解压 zip 到临时目录，写自举 bat——
// 等旧进程退出 → 备份旧 exe → 换新 exe → 重启。
func installWindows(zipPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	dst := filepath.Join(dir, "cloudfile-update-new")
	os.RemoveAll(dst)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, f := range r.File {
		name := filepath.FromSlash(f.Name)
		// zip 内是 windows-amd64/ 前缀目录，压平
		if i := strings.Index(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		if name == "" {
			continue
		}
		target := filepath.Join(dst, name)
		if f.FileInfo().IsDir() {
			os.MkdirAll(target, 0o755)
			continue
		}
		if err := extractZipFile(f, target); err != nil {
			return err
		}
	}
	// 自举脚本：等旧进程退出（taskkill 由 Quit 自然完成），交换 exe，重启
	newExe := filepath.Join(dst, "cloudFile.exe")
	if _, err := os.Stat(newExe); err != nil {
		return fmt.Errorf("zip 里没有 cloudFile.exe: %w", err)
	}
	bat := filepath.Join(os.TempDir(), "cloudfile-update.bat")
	script := fmt.Sprintf(`@echo off
timeout /t 3 /nobreak >nul
move /y %q %q.old >nul 2>&1
copy /y %q %q >nul
rmdir /s /q %q >nul 2>&1
start "" %q
`, exe, exe, newExe, exe, dst, exe)
	if err := os.WriteFile(bat, []byte(script), 0o644); err != nil {
		return err
	}
	return exec.Command("cmd", "/c", "start", "/min", bat).Start()
}

func extractZipFile(f *zip.File, target string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.Create(target)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, rc)
	return err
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
