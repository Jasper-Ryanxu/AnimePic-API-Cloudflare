package main

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errCacheMiss = errors.New("cache miss")

// edgeCache 抽象边缘节点缓存：Workers 环境使用 Cache API，本地测试使用内存实现。
type edgeCache interface {
	Get(req *http.Request) (*http.Response, error)
	Put(req *http.Request, res *http.Response) error
}

type app struct {
	env    func(string) string
	client *http.Client
	store  *store
	now    func() time.Time

	cacheMu sync.Mutex
	cache   edgeCache
	cacheFn func() edgeCache

	randMu sync.Mutex
	randX  uint64
}

func newApp() *app {
	return &app{
		env:     envGet,
		client:  newHTTPClient(),
		store:   newStore(),
		now:     time.Now,
		cacheFn: newEdgeCache,
		randX:   randomSeed(),
	}
}

// randomSeed 生成随机状态初始值。
// Workers 每个请求都会重新实例化 Wasm，固定从 0 开始会导致每次选到同一张图，
// 因此优先使用 crypto/rand（Workers 中走 crypto.getRandomValues），失败时退回时间戳。
func randomSeed() uint64 {
	var b [8]byte
	if _, err := cryptorand.Read(b[:]); err == nil {
		x := uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
			uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
		if x != 0 {
			return x
		}
	}
	x := uint64(time.Now().UnixNano()) ^ 0x9e3779b97f4a7c15
	if x == 0 {
		x = 0x6a09e667f3bcc909
	}
	return x
}

// seedFromRequest 把每个请求独有的信息混入随机状态（Cloudflare 会自动注入唯一的 CF-Ray），
// 避免同一毫秒内并发的新实例得到相同选图结果。
func (a *app) seedFromRequest(r *http.Request) {
	entropy := r.Header.Get("CF-Ray")
	if entropy == "" {
		return
	}
	var x uint64 = 14695981039346656037
	for i := 0; i < len(entropy); i++ {
		x ^= uint64(entropy[i])
		x *= 1099511628211
	}
	a.randMu.Lock()
	a.randX ^= x
	a.randMu.Unlock()
}

// isMobileRequest 根据 UA 客户端提示与 User-Agent 判断是否为手机端。
func isMobileRequest(r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("Sec-Ch-Ua-Mobile")) == "?1" {
		return true
	}
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	for _, kw := range mobileUAKeywords {
		if strings.Contains(ua, kw) {
			return true
		}
	}
	return false
}

var mobileUAKeywords = []string{
	"mobi", "iphone", "ipod", "windows phone", "iemobile",
	"blackberry", "opera mini", "webos", "symbian",
}

// autoFolder 为 /api/auto 选择图库目录：电脑 → pc（横图），手机 → pe（竖图）。
// 支持 ?device=pc|pe 强制指定。
func autoFolder(r *http.Request) string {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("device"))) {
	case "pc", "desktop":
		return "pc"
	case "pe", "mobile", "phone":
		return "pe"
	}
	if isMobileRequest(r) {
		return "pe"
	}
	return "pc"
}

// getCache 延迟初始化边缘缓存（Cache API 在请求上下文内访问最稳妥）。
func (a *app) getCache() edgeCache {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if a.cache == nil && a.cacheFn != nil {
		a.cache = a.cacheFn()
	}
	return a.cache
}

// randInt 返回 [0, n) 的伪随机数（splitmix64，并发安全，避免引入 math/rand 包）。
func (a *app) randInt(n int) int {
	if n <= 0 {
		return 0
	}
	a.randMu.Lock()
	a.randX += 0x9e3779b97f4a7c15
	x := a.randX
	a.randMu.Unlock()
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	x ^= x >> 31
	return int(x % uint64(n))
}

/* ---------------- 通用响应工具 ---------------- */

func setBaseHeaders(h http.Header) {
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("X-Accelerator", acceleratorHeader)
}

func writeText(w http.ResponseWriter, r *http.Request, status int, body, cacheControl string, extra map[string]string) {
	h := w.Header()
	setBaseHeaders(h)
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", cacheControl)
	if r.Method != http.MethodHead {
		// HEAD 响应不发送 body；Cloudflare 运行时不允许 Content-Length 与实际 body 长度不一致
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	for k, v := range extra {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		io.WriteString(w, body)
	}
}

// appendJSONValue 是精简的 JSON 编码器，支持本项目用到的类型：
// nil、bool、string、int/int64、[]string、[]any、map[string]string、map[string]any。
func appendJSONValue(b *strings.Builder, v any) {
	switch val := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if val {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		appendJSONString(b, val)
	case int:
		b.WriteString(strconv.Itoa(val))
	case int64:
		b.WriteString(strconv.FormatInt(val, 10))
	case []string:
		b.WriteByte('[')
		for i, s := range val {
			if i > 0 {
				b.WriteByte(',')
			}
			appendJSONString(b, s)
		}
		b.WriteByte(']')
	case []any:
		b.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				b.WriteByte(',')
			}
			appendJSONValue(b, item)
		}
		b.WriteByte(']')
	case map[string]string:
		b.WriteByte('{')
		first := true
		for k, v := range val {
			if !first {
				b.WriteByte(',')
			}
			first = false
			appendJSONString(b, k)
			b.WriteByte(':')
			appendJSONString(b, v)
		}
		b.WriteByte('}')
	case map[string]any:
		b.WriteByte('{')
		first := true
		for k, v := range val {
			if !first {
				b.WriteByte(',')
			}
			first = false
			appendJSONString(b, k)
			b.WriteByte(':')
			appendJSONValue(b, v)
		}
		b.WriteByte('}')
	default:
		appendJSONString(b, fmt.Sprint(val))
	}
}

func appendJSONString(b *strings.Builder, s string) {
	const hexDigits = "0123456789abcdef"
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hexDigits[c>>4])
				b.WriteByte(hexDigits[c&0x0f])
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}

func marshalJSON(payload any) []byte {
	var b strings.Builder
	b.Grow(256)
	appendJSONValue(&b, payload)
	return []byte(b.String())
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, payload any, extra map[string]string) {
	data := marshalJSON(payload)
	h := w.Header()
	setBaseHeaders(h)
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	if r.Method != http.MethodHead {
		h.Set("Content-Length", strconv.Itoa(len(data)))
	}
	for k, v := range extra {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		w.Write(data)
	}
}

// handlePreflight 处理 OPTIONS 预检与非法方法；返回 true 表示已响应、无需继续。
func handlePreflight(w http.ResponseWriter, r *http.Request) bool {
	switch r.Method {
	case http.MethodOptions:
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Range, If-None-Match, If-Modified-Since")
		h.Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
		return true
	case http.MethodGet, http.MethodHead:
		return false
	default:
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		writeText(w, r, http.StatusMethodNotAllowed, "Method Not Allowed", "no-store", nil)
		return true
	}
}

/* ---------------- 地址生成 ---------------- */

func requestOrigin(r *http.Request) string {
	scheme := r.URL.Scheme
	if scheme == "" {
		scheme = "https"
	}
	host := r.URL.Host
	if host == "" {
		host = r.Host
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

func (a *app) publicOrigin(r *http.Request, cfg config) string {
	if cfg.publicBase != "" {
		return cfg.publicBase
	}
	return requestOrigin(r)
}

func (a *app) acceleratedURL(r *http.Request, cfg config, line string) string {
	trimmed := strings.TrimSpace(line)
	p, ok := extractAcceleratedPath(trimmed)
	if !ok {
		return trimmed
	}
	return a.publicOrigin(r, cfg) + p
}

/* ---------------- 路由 ---------------- */

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/api/pc":
		a.handleRandom(w, r, "pc", false)
	case path == "/api/pe":
		a.handleRandom(w, r, "pe", false)
	case path == "/api/auto":
		a.handleRandom(w, r, "", true)
	case path == "/api/info":
		a.handleInfo(w, r)
	case path == "/api/list":
		a.handleList(w, r)
	case strings.HasPrefix(path, "/uploads/"):
		a.handleImage(w, r)
	default:
		writeText(w, r, http.StatusNotFound, "not found", "no-store", nil)
	}
}

/* ---------------- /api/pc、/api/pe、/api/auto ---------------- */

type listSpec struct {
	folder string
	name   string
}

func (a *app) loadSpecs(r *http.Request, cfg config, specs []listSpec) ([]listResult, []error) {
	results := make([]listResult, len(specs))
	errs := make([]error, len(specs))
	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(i int, sp listSpec) {
			defer wg.Done()
			results[i], errs[i] = a.loadList(r, cfg, sp.folder, sp.name)
		}(i, sp)
	}
	wg.Wait()
	return results, errs
}

func (a *app) handleRandom(w http.ResponseWriter, r *http.Request, folder string, auto bool) {
	if handlePreflight(w, r) {
		return
	}
	cfg := loadConfig(a.env)
	q := r.URL.Query()
	wantJSON := q.Has("json")

	specs := make([]listSpec, 0, 2)
	if auto {
		// 按访问设备自适应：电脑返回横图（pc），手机返回竖图（pe），
		// 避免把两个图库合并随机后电脑端也随机到竖图。
		name := "images"
		if q.Get("type") == "young" {
			name = "young"
		}
		specs = append(specs, listSpec{autoFolder(r), name})
	} else {
		name := "images"
		if q.Get("type") == "young" {
			name = "young"
		}
		specs = append(specs, listSpec{folder, name})
	}

	results, errs := a.loadSpecs(r, cfg, specs)

	lines := make([]string, 0, 128)
	meta := make([]string, 0, len(specs))
	var lastErr error
	for i := range specs {
		if errs[i] == nil {
			lines = append(lines, results[i].lines...)
			meta = append(meta, fmt.Sprintf("%s:%s", results[i].key, results[i].cache))
		} else {
			lastErr = errs[i]
		}
	}

	if len(meta) == 0 && lastErr != nil {
		log.Printf("[random] all lists failed: %v", lastErr)
		if wantJSON {
			writeJSON(w, r, http.StatusBadGateway, map[string]string{"error": "upstream unavailable"},
				map[string]string{"Retry-After": "1"})
			return
		}
		writeText(w, r, http.StatusBadGateway, "upstream unavailable", "no-store",
			map[string]string{"Retry-After": "1"})
		return
	}

	if len(lines) == 0 {
		writeText(w, r, http.StatusNotFound, "no images available", "no-store", nil)
		return
	}

	a.seedFromRequest(r)
	picked := lines[a.randInt(len(lines))]
	target := a.acceleratedURL(r, cfg, picked)
	listCache := strings.Join(meta, ", ")

	if wantJSON {
		writeJSON(w, r, http.StatusOK, map[string]string{"url": target}, map[string]string{
			"X-List-Cache": listCache,
			"X-List-Count": strconv.Itoa(len(lines)),
		})
		return
	}

	h := w.Header()
	setBaseHeaders(h)
	h.Set("Location", target)
	h.Set("Cache-Control", "no-store")
	h.Set("X-List-Cache", listCache)
	h.Set("X-List-Count", strconv.Itoa(len(lines)))
	w.WriteHeader(http.StatusFound)
}

/* ---------------- /api/info ---------------- */

func (a *app) handleInfo(w http.ResponseWriter, r *http.Request) {
	if handlePreflight(w, r) {
		return
	}
	cfg := loadConfig(a.env)
	now := a.now()
	listNames := []string{"pc/images", "pc/young", "pe/images", "pe/young"}
	lists := make(map[string]any, len(listNames))

	a.store.mu.Lock()
	for _, key := range listNames {
		entry := a.store.lists[key]
		if entry != nil {
			lists[key] = map[string]any{
				"cached": true,
				"count":  len(entry.lines),
				"ageMs":  now.Sub(entry.at).Milliseconds(),
			}
		} else {
			lists[key] = map[string]any{
				"cached": false,
				"count":  nil,
				"ageMs":  nil,
			}
		}
	}
	a.store.mu.Unlock()

	payload := map[string]any{
		"ok":         true,
		"service":    "AnimePic Cloudflare Workers Accelerator",
		"runtime":    "cloudflare-workers/go-wasm",
		"version":    "1.0.0",
		"origin":     cfg.origin,
		"publicBase": a.publicOrigin(r, cfg),
		"cache": map[string]any{
			"listTtlMs":                cfg.listTTL.Milliseconds(),
			"listStaleMs":              cfg.listStale.Milliseconds(),
			"upstreamTimeoutMs":        cfg.upstreamTimeout.Milliseconds(),
			"imageEdgeCacheSeconds":    7776000,
			"imageBrowserCacheSeconds": imageCacheSeconds,
		},
		"endpoints": map[string]any{
			"pc":    []string{"/api/pc", "/api/pc?type=young", "/api/pc?json=1"},
			"pe":    []string{"/api/pe", "/api/pe?type=young", "/api/pe?json=1"},
			"auto":  []string{"/api/auto", "/api/auto?json=1", "/api/auto?device=pc", "/api/auto?device=pe"},
			"list":  "/api/list",
			"image": "/uploads/<id>.<ext>",
		},
		"lists": lists,
	}
	writeJSON(w, r, http.StatusOK, payload, nil)
}

/* ---------------- /api/list ---------------- */

func (a *app) handleList(w http.ResponseWriter, r *http.Request) {
	if handlePreflight(w, r) {
		return
	}
	cfg := loadConfig(a.env)
	q := r.URL.Query()

	folderParam := strings.ToLower(strings.TrimSpace(q.Get("folder")))
	if folderParam == "" {
		folderParam = "auto"
	}
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "json"
	}

	folders := []string{"pc", "pe"}
	switch folderParam {
	case "pc":
		folders = []string{"pc"}
	case "pe":
		folders = []string{"pe"}
	}

	specs := make([]listSpec, len(folders))
	for i, f := range folders {
		specs[i] = listSpec{f, "images"}
	}
	results, errs := a.loadSpecs(r, cfg, specs)

	paths := make([]string, 0, 512)
	seen := make(map[string]struct{}, 512)
	var lastErr error
	okLists := 0
	for i := range specs {
		if errs[i] != nil {
			lastErr = errs[i]
			continue
		}
		okLists++
		for _, line := range results[i].lines {
			if p, ok := extractAcceleratedPath(line); ok {
				if _, dup := seen[p]; !dup {
					seen[p] = struct{}{}
					paths = append(paths, p)
				}
			}
		}
	}

	if okLists == 0 && lastErr != nil {
		log.Printf("[list] all lists failed: %v", lastErr)
		writeText(w, r, http.StatusBadGateway, "upstream unavailable", "no-store",
			map[string]string{"Retry-After": "1"})
		return
	}

	base := a.publicOrigin(r, cfg)
	urls := make([]string, len(paths))
	for i, p := range paths {
		urls[i] = base + p
	}
	extra := map[string]string{"X-List-Count": strconv.Itoa(len(urls))}

	if format == "txt" {
		body := strings.Join(urls, "\n")
		if len(urls) > 0 {
			body += "\n"
		}
		writeText(w, r, http.StatusOK, body, "no-store", extra)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"count": len(urls),
		"base":  base,
		"urls":  urls,
	}, extra)
}

/* ---------------- /uploads/* 图片回源代理 ---------------- */

// imageCacheKey 构造 Cache API 使用的缓存键：
// 统一使用 GET 方法并去掉查询参数，使 HEAD 请求与 ?v=1 之类的参数共享同一份图片缓存。
func imageCacheKey(r *http.Request) *http.Request {
	key := r.Clone(r.Context())
	key.Method = http.MethodGet
	u := *r.URL
	u.RawQuery = ""
	u.Fragment = ""
	key.URL = &u
	key.RequestURI = u.RequestURI()
	return key
}

func (a *app) fetchOriginImage(ctx context.Context, cfg config, upstreamURL string) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < imageFetchRetryCount; attempt++ {
		res, err := a.fetchFromOrigin(ctx, cfg, upstreamURL, "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")
		if err == nil && res.StatusCode < 500 && res.StatusCode != http.StatusTooManyRequests && res.StatusCode != http.StatusRequestTimeout {
			return res, nil
		}
		if err == nil {
			status := res.StatusCode
			io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
			res.Body.Close()
			lastErr = fmt.Errorf("origin image responded %d", status)
		} else {
			lastErr = err
		}
		if attempt == 0 {
			if !sleepContext(ctx, imageRetryDelayMS*time.Millisecond) {
				return nil, ctx.Err()
			}
		}
	}
	if lastErr == nil {
		lastErr = errors.New("origin image fetch failed")
	}
	return nil, lastErr
}

func (a *app) writeCachedImage(w http.ResponseWriter, r *http.Request, res *http.Response) {
	defer res.Body.Close()
	dst := w.Header()
	for k, vals := range res.Header {
		if strings.EqualFold(k, "X-Cache") {
			continue
		}
		if r.Method == http.MethodHead && strings.EqualFold(k, "Content-Length") {
			continue
		}
		dst[k] = vals
	}
	dst.Set("X-Cache", "HIT")
	dst.Set("X-Accelerator", acceleratorHeader)
	w.WriteHeader(res.StatusCode)
	if r.Method != http.MethodHead {
		io.Copy(w, res.Body)
	}
}

func (a *app) handleImage(w http.ResponseWriter, r *http.Request) {
	if handlePreflight(w, r) {
		return
	}
	path := r.URL.Path
	if !isValidImagePath(path) {
		writeText(w, r, http.StatusNotFound, "not found", "no-store", nil)
		return
	}
	cfg := loadConfig(a.env)
	keyReq := imageCacheKey(r)
	cache := a.getCache()

	// 1) 边缘缓存命中：直接返回，不再回源
	if cache != nil {
		if res, err := cache.Get(keyReq); err == nil && res != nil {
			a.writeCachedImage(w, r, res)
			return
		}
	}

	// 2) 回源拉取
	upstreamURL := cfg.origin + path
	res, err := a.fetchOriginImage(r.Context(), cfg, upstreamURL)
	if err != nil {
		log.Printf("[image] origin fetch failed: %s %v", path, err)
		writeText(w, r, http.StatusBadGateway, "upstream unavailable", "no-store",
			map[string]string{"Retry-After": "1"})
		return
	}
	defer res.Body.Close()

	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
		io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		writeText(w, r, http.StatusNotFound, "not found", "public, max-age=60, s-maxage=60", nil)
		return
	case res.StatusCode != http.StatusOK:
		io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		log.Printf("[image] origin returned status %d: %s", res.StatusCode, path)
		writeText(w, r, http.StatusBadGateway, "upstream unavailable", "no-store",
			map[string]string{"Retry-After": "1"})
		return
	}

	originType := strings.ToLower(strings.TrimSpace(strings.Split(res.Header.Get("Content-Type"), ";")[0]))
	ext := ""
	if i := strings.LastIndexByte(path, '.'); i >= 0 {
		ext = strings.ToLower(path[i+1:])
	}
	isImageType := strings.HasPrefix(originType, "image/")
	isGenericType := originType == "" || originType == "application/octet-stream"

	// 源站若返回 HTML 错误页等非图片内容，不能当作图片缓存
	if !isImageType && !isGenericType {
		io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		log.Printf("[image] unexpected origin content-type %q: %s", originType, path)
		writeText(w, r, http.StatusBadGateway, "upstream unavailable", "no-store",
			map[string]string{"Retry-After": "1"})
		return
	}
	contentType := originType
	if !isImageType {
		contentType = mimeByExt[ext]
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}

	body, err := io.ReadAll(io.LimitReader(res.Body, maxImageBytes+1))
	if err != nil || len(body) > maxImageBytes {
		log.Printf("[image] read origin body failed: %s %v", path, err)
		writeText(w, r, http.StatusBadGateway, "upstream unavailable", "no-store",
			map[string]string{"Retry-After": "1"})
		return
	}

	headers := make(http.Header)
	headers.Set("Content-Type", contentType)
	headers.Set("Content-Length", strconv.Itoa(len(body)))
	headers.Set("Cache-Control", fmt.Sprintf("public, max-age=%d, s-maxage=%d, immutable", imageCacheSeconds, imageCacheSeconds))
	headers.Set("CDN-Cache-Control", fmt.Sprintf("public, max-age=%d", imageCacheSeconds))
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Cross-Origin-Resource-Policy", "cross-origin")
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("X-Accelerator", acceleratorHeader)

	// 3) 写入边缘缓存（Workers Cache API），失败不影响本次响应
	if cache != nil {
		cacheResp := &http.Response{
			StatusCode:    http.StatusOK,
			Status:        "200 OK",
			Header:        headers.Clone(),
			Body:          io.NopCloser(bytes.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       keyReq,
		}
		if perr := cache.Put(keyReq, cacheResp); perr != nil {
			log.Printf("[image] cache put skipped: %v", perr)
		}
	}

	// 4) 返回给客户端（HEAD 不写 body，同时不能带 Content-Length）
	dst := w.Header()
	for k, vals := range headers {
		if r.Method == http.MethodHead && strings.EqualFold(k, "Content-Length") {
			continue
		}
		dst[k] = vals
	}
	dst.Set("X-Cache", "MISS")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(body)
	}
}
