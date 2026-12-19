package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testBase        = "https://acc.example"
	challengeKey    = "f655ba9d09a112d4968c63579db590b4"
	challengeIV     = "98344c2eee86c3994890592585b49f80"
	challengeCipher = "8fbae59d41b1c3db1bb4243bdd2ba796"
	challengeCookie = "3c5b2bd82a6e6c7b5685664632a22650"
)

func challengeHTML(target string) string {
	return fmt.Sprintf(`<html><body><script type="text/javascript" src="/aes.js"></script><script>function toNumbers(d){return []}function toHex(){}var a=toNumbers("%s"),b=toNumbers("%s"),c=toNumbers("%s");document.cookie="__test="+toHex(slowAES.decrypt(c,2,a,b))+"; max-age=21600; expires=Thu, 31-Dec-37 23:55:55 GMT; path=/"; location.href="%s";</script><noscript>requires JS</noscript></body></html>`,
		challengeKey, challengeIV, challengeCipher, target)
}

type mockOrigin struct {
	server *httptest.Server

	mu               sync.Mutex
	hits             map[string]int
	failTxt          bool
	htmlTxt          bool
	requireChallenge bool
	sawCookie        bool
}

func newMockOrigin(t *testing.T) *mockOrigin {
	t.Helper()
	m := &mockOrigin{hits: make(map[string]int)}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockOrigin) URL() string { return m.server.URL }

func (m *mockOrigin) hitCount(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hits[path]
}

func (m *mockOrigin) handle(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	m.mu.Lock()
	m.hits[p]++
	hitNo := m.hits[p]
	requireChallenge := m.requireChallenge
	failTxt := m.failTxt
	htmlTxt := m.htmlTxt
	challengeHost := m.server.URL
	m.mu.Unlock()

	if requireChallenge {
		cookie := r.Header.Get("Cookie")
		if strings.Contains(cookie, "__test="+challengeCookie) {
			m.mu.Lock()
			m.sawCookie = true
			m.mu.Unlock()
		} else {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, challengeHTML(challengeHost+p+"?i=1"))
			return
		}
	}

	if strings.HasPrefix(p, "/data/txt/") {
		if htmlTxt {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<html><body>origin error page</body></html>")
			return
		}
		if failTxt {
			w.WriteHeader(520)
			fmt.Fprint(w, "origin down")
			return
		}
		lists := map[string]string{
			"/data/txt/pc/images.txt": "https://image.oak-ms.top/uploads/1.jpg\n/uploads/2.png\nhttp://image.oak-ms.top/uploads/3.webp\n",
			"/data/txt/pc/young.txt":  "https://image.oak-ms.top/uploads/10.jpg\n",
			"/data/txt/pe/images.txt": "https://image.oak-ms.top/uploads/20.jpg\n/uploads/21.png\n",
			"/data/txt/pe/young.txt":  "",
		}
		body, ok := lists[p]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "not found")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, body)
		return
	}

	images := map[string][2]string{
		"/uploads/1.jpg":  {"image/jpeg", "JPEGDATA"},
		"/uploads/2.png":  {"image/png", "PNGDATA"},
		"/uploads/3.webp": {"image/webp", "WEBPDATA"},
		"/uploads/10.jpg": {"image/jpeg", "YOUNGDATA"},
		"/uploads/20.jpg": {"image/jpeg", "PEDATA"},
		"/uploads/21.png": {"image/png", "PE2DATA"},
	}
	if img, ok := images[p]; ok {
		w.Header().Set("Content-Type", img[0])
		fmt.Fprint(w, img[1])
		return
	}
	switch p {
	case "/uploads/fail.jpg":
		if hitNo == 1 {
			w.WriteHeader(520)
			fmt.Fprint(w, "<html>cloudflare 520</html>")
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		fmt.Fprint(w, "RECOVERED")
	case "/uploads/html.jpg":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html>error page</html>")
	case "/uploads/noct.jpg":
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, "RAWJPG")
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "not found")
	}
}

func newTestApp(origin string, env map[string]string) *app {
	if env == nil {
		env = map[string]string{}
	}
	merged := map[string]string{"ORIGIN_BASE": origin}
	for k, v := range env {
		merged[k] = v
	}
	return &app{
		env:     func(k string) string { return merged[k] },
		client:  &http.Client{Timeout: 5 * time.Second},
		store:   newStore(),
		now:     time.Now,
		cacheFn: newEdgeCache,
		randX:   randomSeed(),
	}
}

const (
	testDesktopUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	testMobileUA  = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1"
)

func doReq(a *app, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

func TestAESCBCDecryptAndChallenge(t *testing.T) {
	got, err := aesCBCDecryptHex(challengeKey, challengeIV, challengeCipher)
	if err != nil {
		t.Fatalf("aesCBCDecryptHex error: %v", err)
	}
	if got != challengeCookie {
		t.Fatalf("cookie = %q, want %q", got, challengeCookie)
	}

	ch := detectChallenge(challengeHTML("https://image.oak-ms.top/uploads/1.jpg"))
	if ch == nil {
		t.Fatal("challenge not detected")
	}
	if ch.cookie != challengeCookie {
		t.Fatalf("challenge cookie = %q, want %q", ch.cookie, challengeCookie)
	}
	if ch.target != "https://image.oak-ms.top/uploads/1.jpg" {
		t.Fatalf("challenge target = %q", ch.target)
	}
	if detectChallenge("<html><body>404</body></html>") != nil {
		t.Fatal("plain HTML must not be detected as challenge")
	}
	if _, err := aesCBCDecryptHex("00", challengeIV, challengeCipher); err == nil {
		t.Fatal("expected error for invalid key length")
	}
}

func TestRandomEndpoints(t *testing.T) {
	m := newMockOrigin(t)
	a := newTestApp(m.URL(), nil)

	pcURLs := map[string]bool{
		testBase + "/uploads/1.jpg":  true,
		testBase + "/uploads/2.png":  true,
		testBase + "/uploads/3.webp": true,
	}
	for i := 0; i < 10; i++ {
		rec := doReq(a, "GET", testBase+"/api/pc", nil)
		if rec.Code != http.StatusFound {
			t.Fatalf("pc status = %d, want 302", rec.Code)
		}
		if loc := rec.Header().Get("Location"); !pcURLs[loc] {
			t.Fatalf("unexpected pc Location %q", loc)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("pc Cache-Control = %q", cc)
		}
		if rec.Header().Get("X-Accelerator") != acceleratorHeader {
			t.Fatal("missing X-Accelerator header")
		}
	}

	recJSON := doReq(a, "GET", testBase+"/api/pc?json=1", nil)
	if recJSON.Code != http.StatusOK {
		t.Fatalf("json status = %d", recJSON.Code)
	}
	var j struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(recJSON.Body.Bytes(), &j); err != nil {
		t.Fatalf("json decode: %v", err)
	}
	if !pcURLs[j.URL] {
		t.Fatalf("unexpected json url %q", j.URL)
	}

	young := doReq(a, "GET", testBase+"/api/pc?type=young", nil)
	if loc := young.Header().Get("Location"); loc != testBase+"/uploads/10.jpg" {
		t.Fatalf("young Location = %q", loc)
	}

	pe := doReq(a, "GET", testBase+"/api/pe", nil)
	if loc := pe.Header().Get("Location"); loc != testBase+"/uploads/20.jpg" && loc != testBase+"/uploads/21.png" {
		t.Fatalf("pe Location = %q", loc)
	}

	autoOK := map[string]bool{
		testBase + "/uploads/1.jpg":  true,
		testBase + "/uploads/2.png":  true,
		testBase + "/uploads/3.webp": true,
	}
	desktopHeaders := map[string]string{"User-Agent": testDesktopUA}
	for i := 0; i < 10; i++ {
		rec := doReq(a, "GET", testBase+"/api/auto?json=1", desktopHeaders)
		var out struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("auto json decode: %v", err)
		}
		if !autoOK[out.URL] {
			t.Fatalf("desktop auto returned non-pc url %q", out.URL)
		}
	}
}

// TestAutoDeviceSelection 验证 /api/auto 按设备选库：电脑横图、手机竖图，且支持强制覆盖。
func TestAutoDeviceSelection(t *testing.T) {
	m := newMockOrigin(t)
	a := newTestApp(m.URL(), nil)

	pcOK := map[string]bool{
		testBase + "/uploads/1.jpg":  true,
		testBase + "/uploads/2.png":  true,
		testBase + "/uploads/3.webp": true,
	}
	peOK := map[string]bool{
		testBase + "/uploads/20.jpg": true,
		testBase + "/uploads/21.png": true,
	}
	decodeURL := func(rec *httptest.ResponseRecorder) string {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
		}
		var out struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("json decode: %v", err)
		}
		return out.URL
	}

	desktop := map[string]string{"User-Agent": testDesktopUA, "CF-Ray": "auto-desktop"}
	mobile := map[string]string{"User-Agent": testMobileUA, "CF-Ray": "auto-mobile"}
	for i := 0; i < 10; i++ {
		if u := decodeURL(doReq(a, "GET", testBase+"/api/auto?json=1", desktop)); !pcOK[u] {
			t.Fatalf("desktop auto returned %q, want pc image", u)
		}
		if u := decodeURL(doReq(a, "GET", testBase+"/api/auto?json=1", mobile)); !peOK[u] {
			t.Fatalf("mobile auto returned %q, want pe image", u)
		}
	}

	// 客户端提示优先：Sec-CH-UA-Mobile: ?1 视为手机端
	chMobile := map[string]string{"User-Agent": testDesktopUA, "Sec-Ch-Ua-Mobile": "?1"}
	if u := decodeURL(doReq(a, "GET", testBase+"/api/auto?json=1", chMobile)); !peOK[u] {
		t.Fatalf("Sec-CH-UA-Mobile auto returned %q, want pe image", u)
	}

	// 查询参数强制指定设备
	if u := decodeURL(doReq(a, "GET", testBase+"/api/auto?device=pe&json=1", desktop)); !peOK[u] {
		t.Fatalf("auto?device=pe returned %q, want pe image", u)
	}
	if u := decodeURL(doReq(a, "GET", testBase+"/api/auto?device=pc&json=1", mobile)); !pcOK[u] {
		t.Fatalf("auto?device=pc returned %q, want pc image", u)
	}

	// type=young 在 auto 下同样生效
	if u := decodeURL(doReq(a, "GET", testBase+"/api/auto?type=young&json=1", desktop)); u != testBase+"/uploads/10.jpg" {
		t.Fatalf("auto?type=young returned %q, want pc young image", u)
	}
}

// TestFreshInstanceRandomness 模拟 Workers 每请求新建 Wasm 实例，
// 验证不会因为随机种子重置而一直返回同一张图片。
func TestFreshInstanceRandomness(t *testing.T) {
	m := newMockOrigin(t)
	seen := make(map[string]bool)
	for i := 0; i < 12; i++ {
		a := newTestApp(m.URL(), nil) // 每次新建 app，等价于 Workers 每请求新实例
		headers := map[string]string{
			"User-Agent": testDesktopUA,
			"CF-Ray":     fmt.Sprintf("ray-%d-singapore", i),
		}
		rec := doReq(a, "GET", testBase+"/api/pc?json=1", headers)
		var out struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("json decode: %v", err)
		}
		seen[out.URL] = true
	}
	if len(seen) < 2 {
		t.Fatalf("fresh instances returned the same image every time: %v", seen)
	}
}

func TestPublicBaseOverride(t *testing.T) {
	m := newMockOrigin(t)
	a := newTestApp(m.URL(), map[string]string{"PUBLIC_BASE": "https://cdn.example/"})
	rec := doReq(a, "GET", testBase+"/api/pc?json=1", nil)
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.URL, "https://cdn.example/uploads/") {
		t.Fatalf("url = %q, want PUBLIC_BASE prefix", out.URL)
	}
}

func TestListAndInfo(t *testing.T) {
	m := newMockOrigin(t)
	a := newTestApp(m.URL(), nil)

	rec := doReq(a, "GET", testBase+"/api/list", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var data struct {
		Count int      `json:"count"`
		Base  string   `json:"base"`
		URLs  []string `json:"urls"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	want := []string{
		testBase + "/uploads/1.jpg",
		testBase + "/uploads/2.png",
		testBase + "/uploads/3.webp",
		testBase + "/uploads/20.jpg",
		testBase + "/uploads/21.png",
	}
	if data.Count != len(want) || data.Base != testBase || len(data.URLs) != len(want) {
		t.Fatalf("list = %+v", data)
	}
	for i := range want {
		if data.URLs[i] != want[i] {
			t.Fatalf("urls[%d] = %q, want %q", i, data.URLs[i], want[i])
		}
	}

	pc := doReq(a, "GET", testBase+"/api/list?folder=pc", nil)
	var pcData struct {
		Count int `json:"count"`
	}
	json.Unmarshal(pc.Body.Bytes(), &pcData)
	if pcData.Count != 3 {
		t.Fatalf("pc list count = %d, want 3", pcData.Count)
	}

	txt := doReq(a, "GET", testBase+"/api/list?folder=pe&format=txt", nil)
	if ct := txt.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("txt content-type = %q", ct)
	}
	lines := strings.Split(strings.TrimSpace(txt.Body.String()), "\n")
	if len(lines) != 2 || lines[0] != testBase+"/uploads/20.jpg" {
		t.Fatalf("txt body = %q", txt.Body.String())
	}

	info := doReq(a, "GET", testBase+"/api/info", nil)
	if info.Code != http.StatusOK {
		t.Fatalf("info status = %d", info.Code)
	}
	var infoData struct {
		OK         bool   `json:"ok"`
		Origin     string `json:"origin"`
		PublicBase string `json:"publicBase"`
		Cache      struct {
			ListTTLMs int64 `json:"listTtlMs"`
		} `json:"cache"`
		Lists map[string]struct {
			Cached bool `json:"cached"`
			Count  int  `json:"count"`
		} `json:"lists"`
	}
	if err := json.Unmarshal(info.Body.Bytes(), &infoData); err != nil {
		t.Fatal(err)
	}
	if !infoData.OK || infoData.Origin != m.URL() || infoData.PublicBase != testBase {
		t.Fatalf("info = %+v", infoData)
	}
	if infoData.Cache.ListTTLMs != defaultListTTLMS {
		t.Fatalf("listTtlMs = %d, want %d", infoData.Cache.ListTTLMs, defaultListTTLMS)
	}
	if !infoData.Lists["pc/images"].Cached || infoData.Lists["pc/images"].Count != 3 {
		t.Fatalf("pc/images cache info = %+v", infoData.Lists["pc/images"])
	}
}

func TestImageProxyAndCache(t *testing.T) {
	m := newMockOrigin(t)
	a := newTestApp(m.URL(), nil)

	rec := doReq(a, "GET", testBase+"/uploads/1.jpg", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "JPEGDATA" {
		t.Fatalf("first image response: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("X-Cache = %q, want MISS", rec.Header().Get("X-Cache"))
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") || !strings.Contains(cc, "31536000") {
		t.Fatalf("Cache-Control = %q", cc)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("missing CORS header")
	}
	if rec.Header().Get("Content-Length") != "8" {
		t.Fatalf("Content-Length = %q", rec.Header().Get("Content-Length"))
	}

	// 第二次命中边缘缓存，不再回源
	rec2 := doReq(a, "GET", testBase+"/uploads/1.jpg", nil)
	if rec2.Code != http.StatusOK || rec2.Body.String() != "JPEGDATA" {
		t.Fatalf("second image response: code=%d body=%q", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("second X-Cache = %q, want HIT", rec2.Header().Get("X-Cache"))
	}
	if hits := m.hitCount("/uploads/1.jpg"); hits != 1 {
		t.Fatalf("origin hits = %d, want 1", hits)
	}

	// 带查询参数仍共享同一份缓存（缓存键忽略 query）
	recQuery := doReq(a, "GET", testBase+"/uploads/1.jpg?v=123", nil)
	if recQuery.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("query X-Cache = %q, want HIT", recQuery.Header().Get("X-Cache"))
	}
	if hits := m.hitCount("/uploads/1.jpg"); hits != 1 {
		t.Fatalf("origin hits after query = %d, want 1", hits)
	}

	// HEAD 复用缓存且无响应体
	recHead := doReq(a, "HEAD", testBase+"/uploads/1.jpg", nil)
	if recHead.Code != http.StatusOK || recHead.Body.Len() != 0 {
		t.Fatalf("HEAD: code=%d bodyLen=%d", recHead.Code, recHead.Body.Len())
	}
	// HEAD 不携带 Content-Length（Cloudflare 运行时要求 body 与 Content-Length 一致）
	if recHead.Header().Get("X-Cache") != "HIT" || recHead.Header().Get("Content-Length") != "" {
		t.Fatalf("HEAD headers: X-Cache=%q CL=%q", recHead.Header().Get("X-Cache"), recHead.Header().Get("Content-Length"))
	}
}

func TestImageEdgeCases(t *testing.T) {
	m := newMockOrigin(t)
	a := newTestApp(m.URL(), nil)

	// 非法路径一律 404，且不回源
	badPaths := []string{
		"/uploads/pending/1.jpg",
		"/uploads/1.txt",
		"/uploads/a/b.jpg",
		"/uploads/",
	}
	for _, p := range badPaths {
		rec := doReq(a, "GET", testBase+p, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", p, rec.Code)
		}
	}
	if m.hitCount("/uploads/pending/1.jpg") != 0 {
		t.Fatal("pending image must never reach origin")
	}

	// HTML 错误页不能当作图片缓存
	htmlRec := doReq(a, "GET", testBase+"/uploads/html.jpg", nil)
	if htmlRec.Code != http.StatusBadGateway {
		t.Fatalf("html image status = %d, want 502", htmlRec.Code)
	}
	doReq(a, "GET", testBase+"/uploads/html.jpg", nil)
	if hits := m.hitCount("/uploads/html.jpg"); hits != 2 {
		t.Fatalf("html image origin hits = %d, want 2 (must not cache)", hits)
	}

	// application/octet-stream 按扩展名推断 MIME
	noct := doReq(a, "GET", testBase+"/uploads/noct.jpg", nil)
	if noct.Code != http.StatusOK || noct.Header().Get("Content-Type") != "image/jpeg" || noct.Body.String() != "RAWJPG" {
		t.Fatalf("octet-stream image: code=%d ct=%q body=%q", noct.Code, noct.Header().Get("Content-Type"), noct.Body.String())
	}

	// 源站 404 → 404 且不写缓存
	nf := doReq(a, "GET", testBase+"/uploads/missing.jpg", nil)
	if nf.Code != http.StatusNotFound {
		t.Fatalf("missing image status = %d, want 404", nf.Code)
	}

	// 源站 520 重试一次后成功
	fail := doReq(a, "GET", testBase+"/uploads/fail.jpg", nil)
	if fail.Code != http.StatusOK || fail.Body.String() != "RECOVERED" {
		t.Fatalf("fail.jpg: code=%d body=%q", fail.Code, fail.Body.String())
	}
	if hits := m.hitCount("/uploads/fail.jpg"); hits != 2 {
		t.Fatalf("fail.jpg origin hits = %d, want 2 (one retry)", hits)
	}
}

func TestChallengeAutoSolve(t *testing.T) {
	m := newMockOrigin(t)
	m.requireChallenge = true
	a := newTestApp(m.URL(), nil)

	rec := doReq(a, "GET", testBase+"/api/pc?json=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("challenge api status = %d, body=%q", rec.Code, rec.Body.String())
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.URL, testBase+"/uploads/") {
		t.Fatalf("challenge url = %q", out.URL)
	}
	if got := a.store.currentChallengeCookie(); got != challengeCookie {
		t.Fatalf("stored challenge cookie = %q, want %q", got, challengeCookie)
	}
	m.mu.Lock()
	saw := m.sawCookie
	m.mu.Unlock()
	if !saw {
		t.Fatal("origin never received __test cookie")
	}

	// 图片代理复用已求解的 Cookie
	img := doReq(a, "GET", testBase+"/uploads/2.png", nil)
	if img.Code != http.StatusOK || img.Body.String() != "PNGDATA" {
		t.Fatalf("challenge image: code=%d body=%q", img.Code, img.Body.String())
	}
}

func TestHTMLListRejected(t *testing.T) {
	m := newMockOrigin(t)
	m.htmlTxt = true
	a := newTestApp(m.URL(), nil)

	rec := doReq(a, "GET", testBase+"/api/pc", nil)
	if rec.Code != http.StatusBadGateway || rec.Body.String() != "upstream unavailable" {
		t.Fatalf("html txt: code=%d body=%q", rec.Code, rec.Body.String())
	}
	j := doReq(a, "GET", testBase+"/api/pc?json=1", nil)
	if j.Code != http.StatusBadGateway {
		t.Fatalf("html txt json status = %d", j.Code)
	}
	var out map[string]string
	if err := json.Unmarshal(j.Body.Bytes(), &out); err != nil || out["error"] != "upstream unavailable" {
		t.Fatalf("html txt json body = %q", j.Body.String())
	}
	listRec := doReq(a, "GET", testBase+"/api/list", nil)
	if listRec.Code != http.StatusBadGateway {
		t.Fatalf("html txt list status = %d", listRec.Code)
	}
	a.store.mu.Lock()
	cached := len(a.store.lists)
	a.store.mu.Unlock()
	if cached != 0 {
		t.Fatalf("HTML must not be cached as list, got %d cache entries", cached)
	}
}

func TestListCacheStaleAndFailure(t *testing.T) {
	m := newMockOrigin(t)
	a := newTestApp(m.URL(), map[string]string{"LIST_TTL_MS": "60", "LIST_STALE_MS": "60000"})

	rec := doReq(a, "GET", testBase+"/api/pc", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("first pc status = %d", rec.Code)
	}
	hits := m.hitCount("/data/txt/pc/images.txt")
	if hits != 1 {
		t.Fatalf("first txt hits = %d, want 1", hits)
	}
	for i := 0; i < 5; i++ {
		doReq(a, "GET", testBase+"/api/pc", nil)
	}
	if h := m.hitCount("/data/txt/pc/images.txt"); h != hits {
		t.Fatalf("cache hit should avoid origin, hits = %d, want %d", h, hits)
	}

	// 过期后源站异常：使用旧列表兜底
	time.Sleep(90 * time.Millisecond)
	m.mu.Lock()
	m.failTxt = true
	m.mu.Unlock()
	stale := doReq(a, "GET", testBase+"/api/pc", nil)
	if stale.Code != http.StatusFound {
		t.Fatalf("stale status = %d, want 302", stale.Code)
	}
	if got := stale.Header().Get("X-List-Cache"); !strings.Contains(got, "pc/images:stale") {
		t.Fatalf("X-List-Cache = %q, want stale", got)
	}
	if h := m.hitCount("/data/txt/pc/images.txt"); h != hits+2 {
		t.Fatalf("stale retries hits = %d, want %d", h, hits+2)
	}

	// 没有缓存且源站失败：502
	fresh := newTestApp(m.URL(), nil)
	failRec := doReq(fresh, "GET", testBase+"/api/pc", nil)
	if failRec.Code != http.StatusBadGateway || failRec.Body.String() != "upstream unavailable" {
		t.Fatalf("no-cache fail: code=%d body=%q", failRec.Code, failRec.Body.String())
	}
	failJSON := doReq(fresh, "GET", testBase+"/api/pe?json=1", nil)
	if failJSON.Code != http.StatusBadGateway {
		t.Fatalf("no-cache fail json status = %d", failJSON.Code)
	}
}

func TestEmptyListAndMethods(t *testing.T) {
	m := newMockOrigin(t)
	a := newTestApp(m.URL(), nil)

	// pe/young.txt 为空 → 404 no images available
	empty := doReq(a, "GET", testBase+"/api/pe?type=young", nil)
	if empty.Code != http.StatusNotFound || empty.Body.String() != "no images available" {
		t.Fatalf("empty list: code=%d body=%q", empty.Code, empty.Body.String())
	}

	opt := doReq(a, "OPTIONS", testBase+"/api/pc", nil)
	if opt.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d", opt.Code)
	}
	if opt.Header().Get("Access-Control-Allow-Methods") == "" {
		t.Fatal("missing Access-Control-Allow-Methods")
	}

	post := doReq(a, "POST", testBase+"/api/pc", nil)
	if post.Code != http.StatusMethodNotAllowed || post.Header().Get("Allow") == "" {
		t.Fatalf("POST: code=%d Allow=%q", post.Code, post.Header().Get("Allow"))
	}

	root := doReq(a, "GET", testBase+"/", nil)
	if root.Code != http.StatusNotFound {
		t.Fatalf("root status = %d, want 404", root.Code)
	}
}

func TestParseListStrict(t *testing.T) {
	lines, err := parseList("https://image.oak-ms.top/uploads/1.jpg\n/uploads/2.png\n\n/uploads/2.png\n# comment\n")
	if err != nil {
		t.Fatalf("parseList error: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("lines = %v", lines)
	}
	if _, err := parseList("<html><body>challenge</body></html>"); err == nil {
		t.Fatal("HTML must be rejected")
	}
	if _, err := parseList("/uploads/pending/1.jpg\n"); err == nil {
		t.Fatal("pending path must be rejected")
	}
}

// 确保 response body 被完整读取（避免 vet/lint 误报未使用 io）。
var _ = io.Discard
