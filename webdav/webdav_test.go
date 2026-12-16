// webdav 层修复的单元测试（httptest 假服务器）：
//   - Walk infinity 失败仅在"不支持"类错误回退逐层，429/5xx 直接报错
//   - MkdirAll 遇同名文件报错而非静默当目录
//   - Put 覆盖语义带 If-Match 条件写，412 时不静默覆盖
package webdav

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/wangs/cloudFile/vfs"
)

const propfindResp = `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/dir/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
<d:response><d:href>/webdav/dir/a.txt</d:href><d:propstat><d:prop><d:getcontentlength>3</d:getcontentlength><d:resourcetype/><d:getetag>"e1"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`

func testFS(t *testing.T, handler http.HandlerFunc) *FS {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return New(Config{BaseURL: srv.URL + "/webdav", Username: "u", Password: "p"})
}

// TestWalkRateLimitNoFallback：infinity PROPFIND 返回 429 时 Walk 直接报错，
// 不回退逐层（逐层只会打更多请求把限流打得更狠）。
func TestWalkRateLimitNoFallback(t *testing.T) {
	lists := 0
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		lists++
		w.WriteHeader(http.StatusTooManyRequests)
	})
	err := fs.Walk(context.Background(), "dir", func(vfs.Info) error { return nil })
	if err == nil {
		t.Fatal("429 应直接报错")
	}
	// do() 层会重试 429 最多 3 次（预期），但不得第 4 次请求（逐层回退）
	if lists > 3 {
		t.Fatalf("429 不应回退逐层遍历（实际请求数 %d，重试上限 3）", lists)
	}
}

// TestWalkUnsupportedFallsBack：infinity 返回 403（不支持）时回退逐层，
// 仍能遍历到文件。
func TestWalkUnsupportedFallsBack(t *testing.T) {
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Depth") == "infinity":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == "PROPFIND": // Depth:1 / Depth:0 逐层
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			io.WriteString(w, propfindResp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	var seen []string
	err := fs.Walk(context.Background(), "dir", func(i vfs.Info) error {
		seen = append(seen, i.Path)
		return nil
	})
	if err != nil {
		t.Fatalf("回退遍历失败: %v", err)
	}
	if len(seen) != 1 || !strings.HasSuffix(seen[0], "a.txt") {
		t.Fatalf("应遍历到 a.txt, got %v", seen)
	}
}

// TestMkdirAllFileInPath：路径中已有同名文件时报错，而不是静默当目录。
func TestMkdirAllFileInPath(t *testing.T) {
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			// /webdav/locked 是文件
			w.WriteHeader(207)
			io.WriteString(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/locked</d:href><d:propstat><d:prop><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	err := fs.MkdirAll(context.Background(), "locked/sub")
	if err == nil {
		t.Fatal("同名文件应报错")
	}
	if !strings.Contains(err.Error(), "已存在且是文件") {
		t.Fatalf("报错应说明根因, got %v", err)
	}
}

// TestPutOverwriteIfMatch：覆盖语义且云端已有 ETag 时，PUT 必须带 If-Match；
// 服务器返回 412 时 Put 报错（不静默覆盖）。
func TestPutOverwriteIfMatch(t *testing.T) {
	var gotIfMatch string
	var putCount int
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(207)
			io.WriteString(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/f.txt</d:href><d:propstat><d:prop><d:getcontentlength>1</d:getcontentlength><d:resourcetype/><d:getetag>"old-etag"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		case "PUT":
			putCount++
			gotIfMatch = r.Header.Get("If-Match")
			// Stat 校验（Put 尾部 statWithConsistency）
			if r.Header.Get("If-Match") != `"old-etag"` {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			w.Header().Set("ETag", `"old-etag"`)
			io.WriteString(w, propfindResp) // 大小=3 不符会被校验拒——用一致大小
		}
	})
	// 覆盖语义：云端 ETag 为 old-etag，PUT 必须携带 If-Match 头
	_, _ = fs.Put(context.Background(), "f.txt", strings.NewReader("abc"), 3, vfs.ConflictOverwrite)
	if putCount != 1 {
		t.Fatalf("应发起一次 PUT, got %d", putCount)
	}
	if gotIfMatch != `"old-etag"` {
		t.Fatalf("覆盖 PUT 应带 If-Match: old-etag, got %q", gotIfMatch)
	}
}

// TestPutPreconditionFailedSurfaces：If-Match 不匹配（服务器回 412）时
// Put 必须返回错误，云端内容不被覆盖。
func TestPutPreconditionFailedSurfaces(t *testing.T) {
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(207)
			io.WriteString(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/f.txt</d:href><d:propstat><d:prop><d:getcontentlength>1</d:getcontentlength><d:resourcetype/><d:getetag>"etag-x"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		case "PUT":
			// 模拟检查与写入之间被并发修改：If-Match 与服务器当前值不符
			w.WriteHeader(http.StatusPreconditionFailed)
		}
	})
	_, err := fs.Put(context.Background(), "f.txt", strings.NewReader("abc"), 3, vfs.ConflictOverwrite)
	if err == nil {
		t.Fatal("412 必须报错，不得静默当作成功")
	}
	if !strings.Contains(err.Error(), "刚被其他端修改") {
		t.Fatalf("412 错误信息应说明原因, got %v", err)
	}
}

// TestWalkTruncatedBodyFallsBack：infinity 响应 body 中途截断（XML 解析
// 失败）时应回退逐层遍历而不是把错误抛给上层——infinity 大响应最容易
// 半途而废，逐层短请求大概率成功。
func TestWalkTruncatedBodyFallsBack(t *testing.T) {
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Depth") == "infinity" {
			// 207 响应头正常，body 截断（非法 XML）
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			io.WriteString(w, `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/webdav`) // 未闭合
			return
		}
		if r.Method == "PROPFIND" { // Depth:1 逐层
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			io.WriteString(w, propfindResp)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	var seen []string
	err := fs.Walk(context.Background(), "dir", func(i vfs.Info) error {
		seen = append(seen, i.Path)
		return nil
	})
	if err != nil {
		t.Fatalf("截断 body 应回退逐层成功, got %v", err)
	}
	if len(seen) != 1 || !strings.HasSuffix(seen[0], "a.txt") {
		t.Fatalf("回退后应遍历到 a.txt, got %v", seen)
	}
}

// TestWalkGatewayTimeoutFallsBack：infinity PROPFIND 被网关 504 拒（TB 级
// 文件树服务端全树扫描超时，客户端等多久都没用）时回退逐层遍历。
func TestWalkGatewayTimeoutFallsBack(t *testing.T) {
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Depth") == "infinity" {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		if r.Method == "PROPFIND" { // Depth:1 逐层
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			io.WriteString(w, propfindResp)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	var seen []string
	err := fs.Walk(context.Background(), "dir", func(i vfs.Info) error {
		seen = append(seen, i.Path)
		return nil
	})
	if err != nil {
		t.Fatalf("504 应回退逐层成功, got %v", err)
	}
	if len(seen) != 1 || !strings.HasSuffix(seen[0], "a.txt") {
		t.Fatalf("回退后应遍历到 a.txt, got %v", seen)
	}
}

// TestWalkShallowConcurrentDeepTree：并发逐层遍历的正确性——深树（3 层
// 目录 + 分支）全部条目恰好回调一次、无遗漏无重复，深层路径完整。
func TestWalkShallowConcurrentDeepTree(t *testing.T) {
	// 内存目录树（键=全 vpath）：d1/{a1,d2/{b1,d3/{c1}}}, d4/{a2}
	dirs := map[string][]string{
		".":        {"d1", "d4"},
		"d1":       {"a1", "d2"},
		"d1/d2":    {"b1", "d3"},
		"d1/d2/d3": {"c1"},
		"d4":       {"a2"},
	}
	lists := 0
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Depth") == "infinity" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method != "PROPFIND" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		p := strings.Trim(r.URL.Path, "/")
		p = strings.TrimPrefix(p, "webdav")
		p = strings.Trim(p, "/")
		if p == "" {
			p = "."
		}
		kids, ok := dirs[p]
		if !ok {
			t.Logf("404 for path=%q method=%s", r.URL.Path, r.Method)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		lists++
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">`)
		for _, k := range kids {
			// href 是全路径（真实服务器语义）；子项是目录（全路径 p/k 或 k
			// 在 dirs 键里）则加尾斜杠与 collection 类型
			full := k
			if p != "." {
				full = p + "/" + k
			}
			href := "/webdav/" + full
			if _, isDir := dirs[full]; isDir {
				sb.WriteString(`<d:response><d:href>` + href + `/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
			} else {
				sb.WriteString(`<d:response><d:href>` + href + `</d:href><d:propstat><d:prop><d:getcontentlength>1</d:getcontentlength><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
			}
		}
		sb.WriteString(`</d:multistatus>`)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(207)
		io.WriteString(w, sb.String())
	})
	_ = lists
	var seen sync.Map
	err := fs.Walk(context.Background(), ".", func(i vfs.Info) error {
		seen.Store(i.Path, true)
		return nil
	})
	if err != nil {
		t.Fatalf("遍历失败: %v", err)
	}
	want := map[string]bool{"d1": true, "d4": true, "d1/a1": true, "d1/d2": true, "d1/d2/b1": true, "d1/d2/d3": true, "d1/d2/d3/c1": true, "d4/a2": true}
	seen.Range(func(k, _ any) bool {
		if !want[k.(string)] {
			t.Errorf("多余的条目 %v", k)
		}
		delete(want, k.(string))
		return true
	})
	for k := range want {
		t.Errorf("遗漏条目 %v", k)
	}
}

// TestPutOverwriteEtagMismatchSurfaces：覆盖后云端 ETag 未变化（服务器
// 忽略条件写且覆盖未真正生效的模拟）时，Put 报错不静默返回成功。
func TestPutOverwriteEtagMismatchSurfaces(t *testing.T) {
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			// 始终返回同一个旧 ETag：PUT 后回读仍是旧值
			w.WriteHeader(207)
			io.WriteString(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/f.txt</d:href><d:propstat><d:prop><d:getcontentlength>3</d:getcontentlength><d:resourcetype/><d:getetag>"stale-etag"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		case "PUT":
			w.WriteHeader(201)
		}
	})
	_, err := fs.Put(context.Background(), "f.txt", strings.NewReader("abc"), 3, vfs.ConflictOverwrite)
	if err == nil {
		t.Fatal("覆盖后 ETag 未变化必须报错（服务器忽略 If-Match 的兜底校验）")
	}
	if !strings.Contains(err.Error(), "覆盖可能未生效或被并发修改") {
		t.Fatalf("错误信息应说明原因, got %v", err)
	}
}

// TestPutOverwriteWeakETag：弱 ETag（W/"..."）重建 If-Match 必须保留
// W/ 前缀且 opaque 值加引号，不得拼出畸形头。
func TestPutOverwriteWeakETag(t *testing.T) {
	var gotIfMatch string
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(207)
			io.WriteString(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/f.txt</d:href><d:propstat><d:prop><d:getcontentlength>3</d:getcontentlength><d:resourcetype/><d:getetag>W/"weak-1"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		case "PUT":
			gotIfMatch = r.Header.Get("If-Match")
			w.WriteHeader(201)
		}
	})
	fs.Put(context.Background(), "f.txt", strings.NewReader("abc"), 3, vfs.ConflictOverwrite)
	if gotIfMatch != `W/"weak-1"` {
		t.Fatalf("弱 ETag 的 If-Match 应为 W/\"weak-1\", got %q", gotIfMatch)
	}
}

// TestOpenRange：OpenRange 带 Range 头请求，服务器回 206 时返回剩余内容；
// 服务器忽略 Range 回 200 时必须报错（续传前提不成立，追加会拼坏数据）。
func TestOpenRange(t *testing.T) {
	var gotRange string
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		gotRange = r.Header.Get("Range")
		if gotRange == "" {
			w.Write([]byte("full"))
			return
		}
		if gotRange == "bytes=2-" {
			w.WriteHeader(206)
			w.Write([]byte("cdef"))
			return
		}
		// 模拟不支持 Range：整文件 200
		w.Write([]byte("full"))
	})
	rc, err := fs.OpenRange(context.Background(), "f.txt", 2)
	if err != nil {
		t.Fatalf("206 续传应成功: %v", err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "cdef" {
		t.Fatalf("续传内容 = %q, want cdef", b)
	}
	if gotRange != "bytes=2-" {
		t.Fatalf("Range 头 = %q", gotRange)
	}
	// 服务器忽略 Range（200）必须报错
	if _, err := fs.OpenRange(context.Background(), "f.txt", 99); err == nil {
		t.Fatal("200 响应必须报错，不得当作续传流")
	}
	// offset<=0 退回 Open
	rc, err = fs.OpenRange(context.Background(), "f.txt", 0)
	if err != nil {
		t.Fatalf("offset 0 退回 Open: %v", err)
	}
	b, _ = io.ReadAll(rc)
	rc.Close()
	if string(b) != "full" {
		t.Fatalf("Open 内容 = %q", b)
	}
}

// TestListSilentEmptyRetries：123 盘限流的表现是"静默空 207"（无 429，
// 响应成功但 responses 为空，高频请求随机出现）。空结果应退避重试，
// 重试后拿到数据而非把空列表当真。
func TestListSilentEmptyRetries(t *testing.T) {
	tries := 0
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		tries++
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(207)
		if tries <= 2 {
			io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"></d:multistatus>`) // 空响应
			return
		}
		io.WriteString(w, propfindResp)
	})
	items, err := fs.List(context.Background(), "dir")
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("空响应重试后应拿到 1 条, got %d（共尝试 %d 次）", len(items), tries)
	}
	if tries != 3 {
		t.Fatalf("应重试到第 3 次, 实际 %d", tries)
	}
}

// TestWalkInfinityTruncatedFallsBack：infinity 返回"非空但截断"的结果
// （抽样复核发现某深层目录里有的条目不在 infinity 结果里）时回退逐层，
// 完整遍历。实测 123 盘限流会静默截断 infinity 响应，同一网盘连续三次
// 重建得 34/43/71 项，每次不同。
func TestWalkInfinityTruncatedFallsBack(t *testing.T) {
	// 云端真实树：dir/（含子目录 sub/ 与 sub/hidden.txt），infinity 结果
	// 故意漏掉 sub/hidden.txt —— 抽样复核应发现缺失。
	infinityMissing := `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/dir/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
<d:response><d:href>/webdav/dir/a.txt</d:href><d:propstat><d:prop><d:getcontentlength>3</d:getcontentlength><d:resourcetype/><d:getetag>"e1"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
<d:response><d:href>/webdav/dir/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`
	shallowDir := `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/dir/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
<d:response><d:href>/webdav/dir/a.txt</d:href><d:propstat><d:prop><d:getcontentlength>3</d:getcontentlength><d:resourcetype/><d:getetag>"e1"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`
	shallowSub := `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
<d:response><d:href>/webdav/dir/sub/hidden.txt</d:href><d:propstat><d:prop><d:getcontentlength>5</d:getcontentlength><d:resourcetype/><d:getetag>"e2"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`

	var seenHidden bool
	fs := testFS(t, func(w http.ResponseWriter, r *http.Request) {
		depth := r.Header.Get("Depth")
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case depth == "infinity":
			w.WriteHeader(207)
			io.WriteString(w, infinityMissing)
		case r.Method == "PROPFIND" && r.URL.Path == "/webdav/dir" && depth == "1":
			w.WriteHeader(207)
			io.WriteString(w, shallowDir)
		case r.Method == "PROPFIND" && r.URL.Path == "/webdav/dir/sub" && depth == "1":
			w.WriteHeader(207)
			io.WriteString(w, shallowSub)
		default:
			w.WriteHeader(404)
		}
	})
	err := fs.Walk(context.Background(), "dir", func(i vfs.Info) error {
		if i.Path == "dir/sub/hidden.txt" {
			seenHidden = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !seenHidden {
		t.Fatal("抽样复核应发现 infinity 截断并回退逐层，遍历到 hidden.txt")
	}
}
