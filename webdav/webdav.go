// Package webdav 实现 vfs.FS 的 WebDAV 后端，针对 123 网盘实测行为：
// - PROPFIND 支持 Depth: infinity（Walk 可单次拉全树，仍按单层逐层实现以兼容其他服务器）
// - GET 返回 302 重定向到 CDN 签名 URL（http.Client 默认跟随）
// - PUT 后 ETag 稳定，可作为保存校验依据
package webdav

import (
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// Config WebDAV 连接配置。
type Config struct {
	BaseURL  string // 如 https://webdav.123pan.cn/webdav
	Username string
	Password string
	Timeout  time.Duration // 单请求超时
}

// FS WebDAV 后端。
type FS struct {
	cfg  Config
	http *http.Client
	// long 与 http 同参，但响应头超时放大（infinity PROPFIND 全树扫描
	// 服务端可能要数分钟才出响应头，普通 30s 必超时）。仅 Walk 用。
	long *http.Client
	rl   rateLimiter // 全局请求限速（见 ratelimit.go）
}

func New(cfg Config) *FS {
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	mk := func(headerTimeout time.Duration) *http.Client {
		return &http.Client{
			Transport: &http.Transport{
				// 123 盘实测：HTTP/2 并发 PUT 会收到 PROTOCOL_ERROR，强制 HTTP/1.1。
				// 置空 TLSNextProto 禁用 h2（Go 对 https 默认自动启用）。
				TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
				ResponseHeaderTimeout: headerTimeout,
				// 连接建立阶段不受 ResponseHeaderTimeout 保护（它从请求写完
				// 才计时）——对黑洞地址默认等 OS 级 SYN 重试（可达 75s+），
				// 配上拨号/TLS/空闲连接超时
				DialContext: (&net.Dialer{
					Timeout: 15 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout: 10 * time.Second,
				IdleConnTimeout:     90 * time.Second,
			},
			// 不设 Client.Timeout——它计入 body 全程收发，大文件传输超 30s 必被
			// 掐断。请求卡死由 ctx 取消（传输任务取消）与 ResponseHeaderTimeout 兜底。
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return fmt.Errorf("webdav: too many redirects")
				}
				return nil
			},
		}
	}
	return &FS{
		cfg:  cfg,
		http: mk(timeout),
		// 大树 PROPFIND：响应头等 15 分钟（TB 级文件树全树扫描，服务端
		// 收集+传输都要时间；实测 2-3T 树 30s 必超时）
		long: mk(15 * time.Minute),
	}
}

// url 把 vpath 拼到 BaseURL 后。路径逐段 PathEscape：文件名里的 %（非转义
// 序列）会让 http.NewRequest 直接报 parse error，# 会把后面当 fragment 截断。
func (f *FS) url(path string) string {
	u := strings.TrimSuffix(f.cfg.BaseURL, "/")
	p := strings.Trim(path, "/")
	if p == "" || p == "." {
		return u + "/"
	}
	var sb strings.Builder
	sb.WriteString(u)
	for _, seg := range strings.Split(p, "/") {
		sb.WriteByte('/')
		sb.WriteString(url.PathEscape(seg))
	}
	return sb.String()
}

func (f *FS) newReq(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(f.cfg.Username, f.cfg.Password)
	return req, nil
}

// retryableHTTP 判断状态码是否值得重试：429（限流）与 5xx（服务端瞬时
// 故障）按退避重试；4xx 其余是请求本身的问题，重试无意义。
func retryableHTTP(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

// do 用普通超时的 client 执行请求（绝大多数请求）。
func (f *FS) do(ctx context.Context, method, path string, depth string, body io.Reader, contentType string) (*http.Response, error) {
	return f.doWith(ctx, f.http, method, path, depth, body, contentType)
}

// doWith 指定 client 执行请求；WebDAV 错误响应（207 内的 403/404 status 或
// 非 2xx）转为 error。429/5xx 与网络瞬时错误（连接重置等）指数退避重试
// （1s/2s/4s），body 需可重放——调用方传 strings.Reader 等 GetBytes 类型
// 的即可，大文件 PUT 不经此函数（直接 newReq+Do，失败由队列层处理）。
func (f *FS) doWith(ctx context.Context, client *http.Client, method, path string, depth string, body io.Reader, contentType string) (*http.Response, error) {
	var bodyBytes []byte
	if body != nil {
		b, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		bodyBytes = b
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			// 退避 1s/2s；ctx 取消立即返回
			select {
			case <-time.After(time.Duration(1<<(attempt-1)) * time.Second):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		var rd io.Reader
		if bodyBytes != nil {
			rd = strings.NewReader(string(bodyBytes))
		}
		resp, err := f.doOnceWith(ctx, client, method, path, depth, rd, contentType)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		// 网络层瞬时错误（超时/连接重置）也重试；ctx 取消不重试
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var he *httpError
		if !errors.As(err, &he) || !retryableHTTP(he.code) {
			// 网络错误（非 HTTP 状态）重试，HTTP 4xx 不重试
			if !isNetError(err) {
				return nil, err
			}
		}
	}
	return nil, lastErr
}

// httpError 带 HTTP 状态码的错误（重试判断用）。
type httpError struct {
	method string
	path   string
	code   int
}

func (e *httpError) Error() string {
	return fmt.Sprintf("webdav: %s %s -> HTTP %d", e.method, e.path, e.code)
}

// isNetError 判断是否网络层错误（URL 错误等，非 HTTP 状态错误）。
func isNetError(err error) bool {
	var he *httpError
	if errors.As(err, &he) {
		return false
	}
	var ue *url.Error
	return errors.As(err, &ue)
}

func (f *FS) doOnceWith(ctx context.Context, client *http.Client, method, path string, depth string, body io.Reader, contentType string) (*http.Response, error) {
	if err := f.rl.wait(ctx); err != nil {
		return nil, err
	}
	req, err := f.newReq(ctx, method, f.url(path), body)
	if err != nil {
		return nil, err
	}
	if depth != "" {
		req.Header.Set("Depth", depth)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	// 可重试的错误保持 httpError 形态供 do() 判断；其余（404/409/403 等）
	// 立即走 statusErr 映射出 ErrNotExist/友好文案——调用方依赖这些语义。
	retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	if retryable {
		resp.Body.Close()
		return nil, &httpError{method, path, resp.StatusCode}
	}
	if method == "PROPFIND" {
		if resp.StatusCode != 207 {
			resp.Body.Close()
			return nil, f.statusErr(method, path, resp.StatusCode)
		}
		return resp, nil
	}
	if resp.StatusCode >= 400 {
		resp.Body.Close()
		return nil, f.statusErr(method, path, resp.StatusCode)
	}
	return resp, nil
}

// statusError 带状态码的语义错误（statusErr 返回）；调用方按 code 精确
// 判断失败类别（如 Walk 只对"不支持"类回退），不必解析错误文本。
// code=-1 表示响应头正常但 body 解析/读取失败（parseErr 持有原因）。
type statusError struct {
	method, path string
	code         int
	parseErr     error
}

func (e *statusError) Error() string {
	switch {
	case e.code == -1:
		return fmt.Sprintf("webdav: 解析 %s %s 响应失败: %v", e.method, e.path, e.parseErr)
	case e.code == http.StatusForbidden:
		return fmt.Sprintf("webdav: %s %s -> HTTP 403（检查流量额度/会员状态/应用密码权限）", e.method, e.path)
	}
	return fmt.Sprintf("webdav: %s %s -> HTTP %d", e.method, e.path, e.code)
}

func (e *statusError) Unwrap() error {
	if e.code == -1 {
		return e.parseErr
	}
	return nil
}

// statusErr 非 2xx 的错误映射。403（无流量额度/权限）单独说明常见原因。
func (f *FS) statusErr(method, path string, code int) error {
	switch code {
	case http.StatusNotFound:
		return vfs.ErrNotExist
	case http.StatusConflict:
		return vfs.ErrNotExist // 父目录不存在，123 盘返回 409
	}
	return &statusError{method: method, path: path, code: code}
}

// propfind 解析 multistatus 响应。keepSelf=false 时剔除基准路径自身（Depth:1 列目录用）；
// Stat（Depth:0 对文件）响应 href 即目标自身，需以父目录为基准并 keepSelf=true。
func (f *FS) propfind(ctx context.Context, path, depth string, keepSelf bool) ([]vfs.Info, error) {
	return f.propfindWith(ctx, f.http, path, depth, keepSelf)
}

// propfindWith 用指定 client 发 PROPFIND（Walk 的 infinity 用长超时 client）。
// 123 盘限流的表现是"静默空 207"（无 429，响应成功但 responses 为空，
// 高频请求下实测随机出现）：空结果退避重试，最多 5 次（1s/2s/4s/8s）——
// 真空目录重试幂等无害；限流窗口可长于 3s，重试不足会把子树整支丢掉
// （实测 2 次重试 65515 条 vs 71789 条，差 9%）。
func (f *FS) propfindWith(ctx context.Context, client *http.Client, path, depth string, keepSelf bool) ([]vfs.Info, error) {
	body := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:displayname/><d:getcontentlength/><d:getlastmodified/><d:resourcetype/><d:getetag/></d:prop></d:propfind>`
	for attempt := 0; ; attempt++ {
		resp, err := f.doWith(ctx, client, "PROPFIND", path, depth, strings.NewReader(body), "application/xml")
		if err != nil {
			return nil, err
		}
		out, parseErr := f.parsePropfind(ctx, resp, path, depth, keepSelf)
		if parseErr != nil {
			return nil, parseErr
		}
		if len(out) > 0 || attempt >= 4 || keepSelf {
			// keepSelf（Depth:0 自身查询）不受限流空响应影响，不重试
			return out, nil
		}
		// 空结果：可能是限流静默空 207，指数退避后重试（1s/2s/4s/8s）
		select {
		case <-time.After(time.Duration(1<<attempt) * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// parsePropfind 解析 multistatus body 为条目列表（propfindWith 的解析半步）。
func (f *FS) parsePropfind(ctx context.Context, resp *http.Response, path, depth string, keepSelf bool) ([]vfs.Info, error) {
	defer resp.Body.Close()
	var ms struct {
		Responses []struct {
			Href     string `xml:"href"`
			Propstat []struct {
				Prop struct {
					DisplayName      string `xml:"displayname"`
					GetContentLength int64  `xml:"getcontentlength"`
					GetLastModified  string `xml:"getlastmodified"`
					ResourceType     struct {
						Collection *struct{} `xml:"collection"`
					} `xml:"resourcetype"`
					GetETag string `xml:"getetag"`
				} `xml:"prop"`
				Status string `xml:"status"`
			} `xml:"propstat"`
		} `xml:"response"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&ms); err != nil {
		// 响应头已返回后 body 中途截断/非法 XML：包成 statusError（0 码
		// 之外的独立类型）供 Walk 判断回退——infinity 大响应最容易半途
		// 而废，此时逐层短请求大概率成功，直接报错会让索引整体失败
		return nil, &statusError{method: "PROPFIND", path: path, code: -1, parseErr: err}
	}
	// Depth:0 响应 href 是目标自身；Depth:1 第一个 href 是目录自身。
	// 基准取请求路径自身（去尾斜杠），DirSelf 控制 rel 为空（仅 Depth:0 目录）时是否保留。
	base := strings.TrimSuffix(f.url(path), "/")
	// href 是服务器路径（/webdav/xxx），base 是完整 URL；统一剥 scheme://host 再比
	basePath := base
	if u, err := url.Parse(base); err == nil && u.Scheme != "" {
		basePath = u.Path
	}
	var out []vfs.Info
	for _, r := range ms.Responses {
		// 自身判定用原始 href 解码值，避免相对路径推导的边界问题
		decHref, err := url.PathUnescape(r.Href)
		if err != nil {
			decHref = r.Href
		}
		decHref = strings.TrimSuffix(decHref, "/")
		info, ok := parseHref(r.Href, r.Propstat, basePath)
		if !ok {
			continue
		}
		// rel 是相对请求目录的（basePath=/webdav/<vpath>，剥掉后只剩目录内
		// 相对部分）；vpath 必须带请求目录前缀。根目录（path="."）rel 已是
		// 完整 vpath。Stat（Depth:0）单独修正，不经过这里的前缀拼接。
		if !keepSelf && path != "." && path != "" && info.Path != "" {
			info.Path = path + "/" + info.Path
		}
		if keepSelf || decHref != basePath {
			out = append(out, info)
		}
	}
	return out, nil
}

// parseHref 把 href + propstat 转成 Info。只有 status 200 的 propstat 里的字段才有效。
// basePath 是请求路径 URL 去尾斜杠；相对它推导 vpath。
// Depth:0 时响应 href 即目标自身，rel 会推导为目录名——由调用方（Stat）处理。
func parseHref(href string, propstats []struct {
	Prop struct {
		DisplayName      string `xml:"displayname"`
		GetContentLength int64  `xml:"getcontentlength"`
		GetLastModified  string `xml:"getlastmodified"`
		ResourceType     struct {
			Collection *struct{} `xml:"collection"`
		} `xml:"resourcetype"`
		GetETag string `xml:"getetag"`
	} `xml:"prop"`
	Status string `xml:"status"`
}, basePath string) (vfs.Info, bool) {
	// href 可能是 URL 编码的绝对路径
	dec, err := url.PathUnescape(href)
	if err != nil {
		dec = href
	}
	isDir := false
	var size int64
	var modTime time.Time
	var etag string
	found := false
	for _, ps := range propstats {
		if !strings.Contains(ps.Status, "200") {
			continue
		}
		if ps.Prop.ResourceType.Collection != nil {
			isDir = true
		}
		size = ps.Prop.GetContentLength
		// ETag 规范化：剥两端引号存 opaque 值；弱 ETag（W/"..."）先剥
		// W/ 前缀再剥引号，然后统一加回 W/——Trim 引号会把弱 ETag 的
		// 尾引号剥掉（首字符是 W 剥不到），直接 Trim 得到畸形值
		raw := ps.Prop.GetETag
		weak := strings.HasPrefix(raw, `W/`) || strings.HasPrefix(raw, `w/`)
		raw = strings.TrimPrefix(strings.TrimPrefix(raw, `W/`), `w/`)
		etag = strings.Trim(raw, `"`)
		if weak {
			etag = "W/" + etag
		}
		if ps.Prop.GetLastModified != "" {
			modTime, _ = http.ParseTime(ps.Prop.GetLastModified)
		}
		found = true
	}
	if !found {
		return vfs.Info{}, false
	}
	// 剥掉 scheme://host，取路径部分再相对 basePath
	decPath := dec
	if u, err := url.Parse(dec); err == nil && u.Scheme != "" {
		decPath = u.Path
	}
	basePathOnly := basePath
	if u, err := url.Parse(basePath); err == nil && u.Scheme != "" {
		basePathOnly = u.Path
	}
	rel := strings.TrimSuffix(decPath, "/")
	rel = strings.TrimPrefix(rel, strings.TrimSuffix(basePathOnly, "/"))
	rel = strings.TrimPrefix(rel, "/")
	name := rel
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		name = rel[i+1:]
	}
	return vfs.Info{
		Path: rel, Name: name, Size: size, IsDir: isDir, ModTime: modTime, ETag: etag,
	}, true
}

func (f *FS) Stat(ctx context.Context, path string) (*vfs.Info, error) {
	if path == "." || path == "" || path == "/" {
		// 根：Depth 0 的响应只含根自身，parseHref 会把它当"目录自身"剔除，
		// 故根的 Stat 直接构造（123 盘根 displayname 固定，无大小/ETag 概念）
		return &vfs.Info{Path: ".", Name: "", IsDir: true}, nil
	}
	items, err := f.propfind(ctx, path, "0", true)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, vfs.ErrNotExist
	}
	info := items[0]
	// Depth:0 以自身路径为基准，rel 推导出的 Name 即目标名；Path 统一修正为请求的 vpath
	info.Path = path
	info.Name = path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		info.Name = path[i+1:]
	}
	return &info, nil
}

func (f *FS) List(ctx context.Context, path string) ([]vfs.Info, error) {
	if path == "." || path == "" {
		path = ""
	}
	items, err := f.propfind(ctx, path, "1", false)
	if err != nil {
		return nil, err
	}
	return items, nil
}

// walkFallbackErr 判断 infinity PROPFIND 失败后是否值得回退逐层遍历：
// 400/403/501 表示服务器不支持 Depth: infinity（或无权限递归）；502/503/504
// 是网关超时——大树全树扫描服务端自己扛不住（客户端等多久都没用）；
// 响应头超时同理。逐层短请求慢但稳。逐层放大请求数可能加剧限流，但
// 索引是用户显式触发的低频操作，可接受。
func walkFallbackErr(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		if se.code == -1 {
			return true // 响应头正常但 body 截断/解析失败：逐层短请求大概率成功
		}
		return se.code == http.StatusBadRequest || se.code == http.StatusForbidden ||
			se.code == http.StatusNotImplemented
	}
	var he *httpError
	if errors.As(err, &he) {
		// 网关超时/不可用（502/503/504）：服务端扛不住全树扫描，等多久
		// 都没用，回退逐层
		return he.code == http.StatusBadGateway || he.code == http.StatusServiceUnavailable ||
			he.code == http.StatusGatewayTimeout
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		var ne net.Error
		if errors.As(ue.Err, &ne) && ne.Timeout() {
			return true // 响应头超时：大树扫描超出了超时上限，回退逐层
		}
	}
	return false
}

func (f *FS) Walk(ctx context.Context, root string, fn func(vfs.Info) error) error {
	// 123 盘支持 Depth: infinity，优先尝试（长超时 client：全树扫描服务端
	// 响应头可能要数分钟）；keepSelf=false 剔除 root 自身——Walk 语义是
	// root 之下的条目。
	items, err := f.propfindWith(ctx, f.long, root, "infinity", false)
	if err == nil && len(items) == 0 {
		// 空结果可信度校验：Depth:1 列根有内容而 infinity 返回空，说明
		// 服务端对超大树悄悄回了空 207（实测 123 盘大树扫描扛不住时的
		// 行为），静默采信会把整棵树当空删光缓存——回退逐层。
		// probe 失败（perr != nil）：无法区分"真空树"与"校验请求恰好
		// 失败"，同样不能采信空结果——回退逐层（空树逐层也快）。
		probe, perr := f.List(ctx, root)
		if perr != nil || len(probe) > 0 {
			return f.walkShallow(ctx, root, fn)
		}
		// probe 成功且为空：云端确实是空树，返回 0 条目
	}
	if err == nil && len(items) > 0 {
		// 非空但可能不完整：限流也会让 infinity 响应**部分截断**（实测
		// 同一网盘连续重建索引得 34/43/71/72 项，每次不同），静默采信会
		// 漏掉整支子树。抽样复核：取结果里 path 最深的几个目录，Depth:1
		// 列它们，出现"目录里有而 infinity 结果里没有"的条目即判定截断，
		// 回退逐层（慢但完整）。
		if f.infinityTruncated(ctx, root, items) {
			return f.walkShallow(ctx, root, fn)
		}
	}
	if err != nil {
		if !walkFallbackErr(err) {
			return err
		}
		// 回退逐层遍历（Walk 语义不含根自身，与缓存"根不入库"约定一致）
		return f.walkShallow(ctx, root, fn)
	}
	for _, it := range items {
		if err := fn(it); err != nil {
			return err
		}
	}
	return nil
}

// infinityTruncated 抽样复核 infinity 全树结果是否被服务端截断：取条目
// 里路径最深的 sample 个目录，Depth:1 列出，比对返回的子项是否都在
// items 里。任何一个缺失即判定截断。
func (f *FS) infinityTruncated(ctx context.Context, root string, items []vfs.Info) bool {
	// 目录 → 是否在结果里
	have := make(map[string]bool, len(items))
	var dirs []vfs.Info
	for _, it := range items {
		have[it.Path] = true
		if it.IsDir {
			dirs = append(dirs, it)
		}
	}
	if len(dirs) == 0 {
		return false // 没有目录可抽查
	}
	// 抽样两类（截断可能丢深层也可能丢浅层分支）：路径最深的几个 +
	// 根的直接子目录（depth==root 深度+1）。
	sort.Slice(dirs, func(i, j int) bool {
		return strings.Count(dirs[i].Path, "/") > strings.Count(dirs[j].Path, "/")
	})
	const sample = 3
	var picks []vfs.Info
	if len(dirs) > sample {
		picks = append(picks, dirs[:sample]...)
	} else {
		picks = append(picks, dirs...)
	}
	rootDepth := strings.Count(strings.Trim(root, "/"), "/")
	var shallow []vfs.Info
	for _, d := range dirs {
		if strings.Count(d.Path, "/") == rootDepth+1 {
			shallow = append(shallow, d)
			if len(shallow) >= sample {
				break
			}
		}
	}
	picks = append(picks, shallow...)
	seen := map[string]bool{}
	var uniq []vfs.Info
	for _, d := range picks {
		if !seen[d.Path] {
			seen[d.Path] = true
			uniq = append(uniq, d)
		}
	}
	dirs = uniq
	for _, d := range dirs {
		children, err := f.List(ctx, d.Path)
		if err != nil {
			return true // 复核请求失败：宁可回退也不采信可能截断的结果
		}
		for _, c := range children {
			if !have[c.Path] {
				return true
			}
		}
	}
	return false
}

// WalkConcurrency 逐层遍历的并发 List 数。网络 IO 密集，并发主要在等
// 123 盘响应；过大易触发限流（429 退避会拖慢整体），默认 16。
var WalkConcurrency = 16

// walkShallow 并发逐层遍历：串行对几十万目录要几十万次串行往返，太慢。
// 每个目录一个 goroutine，semaphore 限 WalkConcurrency 路并发；子目录由
// 拉取方直接递归建任务。所有条目经 channel 送回主 goroutine 由 fn 串行
// 消费——回调语义与串行版一致，上层无需加锁。123 盘限流由 do() 的 429
// 退避重试兜底。
func (f *FS) walkShallow(ctx context.Context, root string, fn func(vfs.Info) error) error {
	sem := make(chan struct{}, WalkConcurrency)
	items := make(chan vfs.Info, 256)
	errCh := make(chan error, 1) // 首个 List 错误

	// 消费者：主 goroutine 串行回调；fn 报错则取消 ctx 停止整个遍历
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var consumeErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for it := range items {
			if err := fn(it); err != nil {
				consumeErr = err
				cancel()
				for range items { // 排空，让生产者不再阻塞
				}
				return
			}
		}
	}()

	// 生产者：递归拉目录。sem 在各 goroutine 内部获取、defer 释放——
	// 对称成对，父 goroutine 永不阻塞在 sem 上（只在 items 上，而消费者
	// 一直在收），无死锁。walk 先声明再赋值：闭包体内自引用要求变量
	// 已声明（:= 的初始化表达式里看不到变量自身）。
	var wg sync.WaitGroup
	var walk func(path string)
	walk = func(path string) {
		sem <- struct{}{}
		defer wg.Done()
		defer func() { <-sem }()
		list, err := f.List(ctx, path)
		if err != nil {
			select {
			case errCh <- fmt.Errorf("walk %q: %w", path, err):
			default:
			}
			// 首个错误即取消整个遍历（旧串行版的 fail-fast 语义）：凭据
			// 失效/持续 4xx 时不再对剩余几万目录空转
			cancel()
			return
		}
		for _, it := range list {
			if !it.IsDir {
				continue
			}
			wg.Add(1)
			go walk(it.Path)
		}
		for _, it := range list {
			select {
			case items <- it:
			case <-ctx.Done():
				return
			}
		}
	}
	wg.Add(1)
	go walk(root)

	wg.Wait()
	close(items)
	<-done
	if consumeErr != nil {
		return consumeErr
	}
	select {
	case err := <-errCh:
		return err
	default:
	}
	return nil
}

func (f *FS) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	resp, err := f.do(ctx, "GET", path, "", nil, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// OpenRange 从 offset 字节处开始读（断点续传）。CDN/服务器不支持 Range
// 时（状态 200 而非 206，说明整个文件被重发）报错，调用方退回整文件。
func (f *FS) OpenRange(ctx context.Context, path string, offset int64) (io.ReadCloser, error) {
	if offset <= 0 {
		return f.Open(ctx, path)
	}
	req, err := f.newReq(ctx, "GET", f.url(path), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		resp.Body.Close()
		return nil, fmt.Errorf("webdav: Range 起点越界（%d，文件可能已变小）", offset)
	}
	// 200 = 服务器忽略 Range 重发整个文件；续传前提不成立必须报错，
	// 否则把整文件追加到半截文件后面会得到损坏的数据
	if resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil, fmt.Errorf("webdav: 服务器不支持 Range（返回 %d）", resp.StatusCode)
	}
	return resp.Body, nil
}

// resolveConflict 检查目标是否存在，按策略返回：ok=false 表示跳过。
func (f *FS) resolveConflict(ctx context.Context, path string, conflict vfs.Conflict) (newPath string, existingETag string, ok bool, err error) {
	info, statErr := f.Stat(ctx, path)
	if statErr == nil {
		// 已存在
		switch conflict {
		case vfs.ConflictOverwrite:
			return path, info.ETag, true, nil
		case vfs.ConflictSkip:
			return path, "", false, nil
		case vfs.ConflictRename:
			np, err := f.uniquePath(ctx, path)
			return np, "", err == nil, err
		default: // fail
			return path, "", false, vfs.ErrExist
		}
	}
	if statErr != vfs.ErrNotExist {
		return path, "", false, statErr
	}
	return path, "", true, nil
}

// uniquePath 生成 name(1).ext、name(2).ext……第一个不存在的路径。
func (f *FS) uniquePath(ctx context.Context, path string) (string, error) {
	i := strings.LastIndex(path, "/")
	dir, name := "", path
	if i >= 0 {
		dir, name = path[:i+1], path[i+1:]
	}
	ext := ""
	base := name
	if j := strings.LastIndex(name, "."); j > 0 {
		ext, base = name[j:], name[:j]
	}
	for n := 1; n < 1000; n++ {
		candidate := fmt.Sprintf("%s%s(%d)%s", dir, base, n, ext)
		_, err := f.Stat(ctx, candidate)
		if err == vfs.ErrNotExist {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("webdav: 无法为 %s 生成不冲突的名称", path)
}

func (f *FS) Put(ctx context.Context, path string, r io.Reader, size int64, conflict vfs.Conflict) (*vfs.Info, error) {
	if path == "." || path == "" {
		return nil, fmt.Errorf("webdav: 非法目标路径 %q", path)
	}
	finalPath, existingETag, ok, err := f.resolveConflict(ctx, path, conflict)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil // skip
	}
	req, err := f.newReq(ctx, "PUT", f.url(finalPath), r)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	// If-Match 条件写：覆盖语义下把 resolveConflict 时看到的 ETag 交给
	// 服务器原子校验（TOCTOU 防护，RFC 7232）。
	// 注意：123 盘实测完全忽略 If-Match（带虚构 ETag 也返回 201），此保护
	// 只对遵守条件请求的其他 WebDAV 后端生效；123 盘上的覆盖校验靠下方
	// If-None-Match 探测与 ETag 回读比对兜底。ETag 不可用时退回无条件写。
	if conflict == vfs.ConflictOverwrite && existingETag != "" {
		// 重建规范形态：弱 ETag 前缀 W/，opaque 值统一加引号
		w := ""
		v := strings.TrimPrefix(existingETag, "W/")
		if v != existingETag {
			w = "W/"
		}
		req.Header.Set("If-Match", w+`"`+v+`"`)
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return nil, fmt.Errorf("webdav: PUT %s 被拒绝（云端文件在覆盖前刚被其他端修改），未写入", finalPath)
	}
	if resp.StatusCode >= 400 {
		return nil, f.statusErr("PUT", finalPath, resp.StatusCode)
	}
	// 保存后校验：Stat 结果受 123 盘 ~2s 最终一致性影响（可能读到旧值/404），
	// 校验不一致或 Stat 失败时等 1s 重查一次再下结论
	info, err := f.statWithConsistency(ctx, finalPath)
	if err != nil {
		return nil, fmt.Errorf("webdav: 上传后校验失败 %s: %w", finalPath, err)
	}
	if info.Size != size {
		return nil, fmt.Errorf("webdav: 上传校验大小不一致 %s: 本地 %d, 云端 %d", finalPath, size, info.Size)
	}
	// ETag 回读比对（If-Match 的替代防线）：覆盖语义下云端已有 ETag 时，
	// 若写入前后 ETag 没变，说明覆盖没有真正落到文件上——要么服务器忽略
	// 条件写后被第三方抢先改回，要么写入了别的对象。123 盘 PUT 后 ETag
	// 稳定且内容变更必然换 ETag（实测），此比对在主后端有效。
	// 一致性窗口内（刚 PUT 完）ETag 可能尚未更新，等 1s 复查过一次再判。
	if conflict == vfs.ConflictOverwrite && existingETag != "" && info.ETag != "" && info.ETag == existingETag {
		time.Sleep(time.Second)
		if re, err := f.Stat(ctx, finalPath); err == nil && re.ETag == existingETag {
			return nil, fmt.Errorf("webdav: 覆盖校验失败 %s: 云端 ETag 未变化，覆盖可能未生效或被并发修改", finalPath)
		}
	}
	return info, nil
}

// statWithConsistency 带一致性窗口容忍的 Stat：首次结果为 404 时（刚写入
// 的对象 PROPFIND 可能暂不可见），等 1s 再查一次。
func (f *FS) statWithConsistency(ctx context.Context, path string) (*vfs.Info, error) {
	info, err := f.Stat(ctx, path)
	if err == nil {
		return info, nil
	}
	if err != vfs.ErrNotExist {
		return nil, err
	}
	select {
	case <-time.After(time.Second):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return f.Stat(ctx, path)
}

func (f *FS) MkdirAll(ctx context.Context, path string) error {
	if path == "." || path == "" || path == "/" {
		return nil
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	cur := ""
	for _, p := range parts {
		cur = cur + "/" + p
		info, err := f.Stat(ctx, strings.TrimPrefix(cur, "/"))
		if err == nil {
			// 路径已存在：必须是目录，同名文件会让后续 MKCOL/PUT 全部
			// 失败且报错落在子路径上（偏离根因），这里直接报清楚
			if !info.IsDir {
				return fmt.Errorf("webdav: MkdirAll %s: %s 已存在且是文件，无法作为目录", path, strings.TrimPrefix(cur, "/"))
			}
			continue
		}
		if err != vfs.ErrNotExist {
			return err
		}
		resp, err := f.do(ctx, "MKCOL", strings.TrimPrefix(cur, "/"), "", nil, "")
		if err != nil {
			return err
		}
		resp.Body.Close()
	}
	return nil
}

func (f *FS) Rename(ctx context.Context, oldPath, newPath string) error {
	if _, err := f.Stat(ctx, oldPath); err != nil {
		return err
	}
	// 目标存在检查只是一层快筛：123 盘最终一致性窗口里结果不可靠
	//（误报存在/不存在），真正的约束交给 MOVE 的 Overwrite:F——服务器
	// 端原子拒绝，此处误判最多让错误信息更友好
	if _, err := f.Stat(ctx, newPath); err == nil {
		return vfs.ErrExist
	}
	if err := f.rl.wait(ctx); err != nil {
		return err
	}
	req, err := f.newReq(ctx, "MOVE", f.url(oldPath), nil)
	if err != nil {
		return err
	}
	dst, err := url.Parse(f.url(newPath))
	if err != nil {
		return fmt.Errorf("webdav: 目标路径非法 %s: %w", newPath, err)
	}
	req.Header.Set("Destination", dst.String())
	req.Header.Set("Overwrite", "F")
	resp, err := f.http.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return f.statusErr("MOVE", oldPath, resp.StatusCode)
	}
	return nil
}

func (f *FS) Delete(ctx context.Context, path string) error {
	resp, err := f.do(ctx, "DELETE", path, "", nil, "")
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
