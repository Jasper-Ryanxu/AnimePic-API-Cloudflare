package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultOrigin          = "https://image.oak-ms.top"
	defaultListTTLMS       = 5 * 60 * 1000  // TXT 列表进程内缓存 5 分钟
	defaultListStaleMS     = 30 * 60 * 1000 // 源站异常时允许使用旧列表 30 分钟
	defaultUpstreamTOMS    = 12 * 1000
	imageCacheSeconds      = 31536000 // 图片文件名全局递增不复用，可缓存一年
	acceleratorHeader      = "Cloudflare-Workers"
	challengeCookieTTL     = 5 * time.Hour
	challengeCookieName    = "__test"
	maxTXTBytes            = 8 << 20
	maxOriginHTMLBytes     = 1 << 20
	maxImageBytes          = 64 << 20
	originFetchMaxHops     = 5
	listFetchRetryCount    = 2
	imageFetchRetryCount   = 2
	listRetryDelayMS       = 150
	imageRetryDelayMS      = 200
	originBrowserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// 说明：为了控制 Wasm 体积，路径与 HTML 判断使用手写扫描，不引入 regexp 包。

var mimeByExt = map[string]string{
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
	"png":  "image/png",
	"gif":  "image/gif",
	"webp": "image/webp",
	"avif": "image/avif",
	"bmp":  "image/bmp",
}

type config struct {
	origin          string
	publicBase      string
	listTTL         time.Duration
	listStale       time.Duration
	upstreamTimeout time.Duration
}

func envString(env func(string) string, name, fallback string) string {
	v := strings.TrimSpace(env(name))
	if v == "" {
		return fallback
	}
	return v
}

func envPositiveInt(env func(string) string, name string, fallback int) int {
	raw := strings.TrimSpace(env(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func loadConfig(env func(string) string) config {
	origin := envString(env, "ORIGIN_BASE", defaultOrigin)
	if !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
		origin = "https://" + origin
	}
	return config{
		origin:          strings.TrimRight(origin, "/"),
		publicBase:      strings.TrimRight(strings.TrimSpace(env("PUBLIC_BASE")), "/"),
		listTTL:         time.Duration(envPositiveInt(env, "LIST_TTL_MS", defaultListTTLMS)) * time.Millisecond,
		listStale:       time.Duration(envPositiveInt(env, "LIST_STALE_MS", defaultListStaleMS)) * time.Millisecond,
		upstreamTimeout: time.Duration(envPositiveInt(env, "UPSTREAM_TIMEOUT_MS", defaultUpstreamTOMS)) * time.Millisecond,
	}
}

// isValidImagePath 只允许站点生成的标准图片路径：/uploads/<字母数字文件名>.<图片后缀>
// 明确排除 /uploads/pending/（待审核图片），只允许一级文件名，天然阻断 ../ 路径穿越。
func isValidImagePath(p string) bool {
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	const prefix = "/uploads/"
	if !strings.HasPrefix(lower, prefix) || strings.HasPrefix(lower, prefix+"pending/") {
		return false
	}
	rest := p[len(prefix):]
	if rest == "" || strings.ContainsAny(rest, "/\\") {
		return false
	}
	dot := strings.LastIndexByte(rest, '.')
	if dot <= 0 || dot >= len(rest)-1 {
		return false
	}
	name := rest[:dot]
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	switch strings.ToLower(rest[dot+1:]) {
	case "jpg", "jpeg", "png", "gif", "webp", "avif", "bmp":
		return true
	}
	return false
}

func isValidListLine(line string) bool {
	if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
		u, err := url.Parse(line)
		if err != nil {
			return false
		}
		return isValidImagePath(u.Path)
	}
	return isValidImagePath(line)
}

// looksLikeHTMLDocument 判断文本是否像一整段 HTML 文档（用于拒绝被当成 TXT 的 HTML 错误页/校验页）。
func looksLikeHTMLDocument(text string) bool {
	t := strings.TrimLeft(text, " \t\r\n\ufeff")
	if hasPrefixFold(t, "<!doctype html") {
		return true
	}
	if hasPrefixFold(t, "<html") && len(t) > 5 {
		switch t[5] {
		case '>', ' ', '\t', '\n', '\r', '/':
			return true
		}
	}
	return false
}

func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	return strings.EqualFold(s[:len(prefix)], prefix)
}

var errInvalidList = errors.New("invalid list content")

// parseList 解析 TXT 图库列表：去空行/注释/重复项；只要出现非图片地址的行就整体拒绝，
// 避免把 HTML 错误页或校验页当成了图库。
func parseList(text string) ([]string, error) {
	lines := make([]string, 0, 64)
	seen := make(map[string]struct{}, 64)
	invalid := 0
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !isValidListLine(line) {
			invalid++
			continue
		}
		if _, ok := seen[line]; !ok {
			seen[line] = struct{}{}
			lines = append(lines, line)
		}
	}
	if invalid > 0 {
		return nil, fmt.Errorf("%w: %d invalid line(s)", errInvalidList, invalid)
	}
	return lines, nil
}

// extractAcceleratedPath 从 TXT 的原始地址中提取加速站内的图片路径（/uploads/xx.jpg）。
func extractAcceleratedPath(line string) (string, bool) {
	raw := strings.TrimSpace(line)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path == "" || !isValidImagePath(u.Path) {
		return "", false
	}
	p := u.Path
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return p, true
}

/* ---------------- 进程内缓存与源站校验 Cookie ---------------- */

type listEntry struct {
	lines []string
	at    time.Time
}

type listResult struct {
	key   string
	lines []string
	cache string // hit | edge | refresh | stale
	age   time.Duration
	text  string // 仅 refresh 时携带原始 TXT，用于写入边缘缓存
}

type listCall struct {
	done chan struct{}
	res  listResult
	err  error
}

type store struct {
	mu          sync.Mutex
	lists       map[string]*listEntry
	inflight    map[string]*listCall
	challenge   string
	challengeAt time.Time
}

func newStore() *store {
	return &store{
		lists:    make(map[string]*listEntry),
		inflight: make(map[string]*listCall),
	}
}

func (s *store) currentChallengeCookie() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.challenge != "" && time.Since(s.challengeAt) < challengeCookieTTL {
		return s.challenge
	}
	return ""
}

func (s *store) rememberChallengeCookie(cookie string) {
	s.mu.Lock()
	s.challenge = cookie
	s.challengeAt = time.Now()
	s.mu.Unlock()
}

/* ---------------- 源站请求（自动处理主机商浏览器校验） ---------------- */

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func isHTMLContentType(ct string) bool {
	ct = strings.ToLower(ct)
	return strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml")
}

// fetchFromOrigin 请求源站；如果遇到 InfinityFree 的 slowAES 浏览器校验页，
// 计算出 __test Cookie 后自动重试。普通 HTML 响应原样返回，交由调用方拒绝。
func (a *app) fetchFromOrigin(ctx context.Context, cfg config, rawURL string, accept string) (*http.Response, error) {
	currentURL := rawURL
	originHost := ""
	if u, err := url.Parse(cfg.origin); err == nil {
		originHost = u.Host
	}
	solved := false

	for hop := 0; hop < originFetchMaxHops; hop++ {
		reqCtx, cancel := context.WithTimeout(ctx, cfg.upstreamTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, currentURL, nil)
		if err != nil {
			cancel()
			return nil, err
		}
		req.Header.Set("User-Agent", originBrowserUserAgent)
		req.Header.Set("Accept", accept)
		req.Header.Set("Cache-Control", "no-cache")
		if c := a.store.currentChallengeCookie(); c != "" {
			req.Header.Set("Cookie", challengeCookieName+"="+c)
		}

		res, err := a.client.Do(req)
		if err != nil {
			cancel()
			return nil, err
		}
		res.Body = &cancelReadCloser{ReadCloser: res.Body, cancel: cancel}

		if !isHTMLContentType(res.Header.Get("Content-Type")) {
			return res, nil
		}

		body, readErr := io.ReadAll(io.LimitReader(res.Body, maxOriginHTMLBytes))
		res.Body.Close() // 同时释放超时 context
		if readErr != nil {
			return nil, readErr
		}

		ch := detectChallenge(string(body))
		if ch == nil {
			// 普通 HTML 页面（错误页等）：按原状态返回，由调用方拒绝，绝不当作 TXT/图片缓存
			res.Body = io.NopCloser(bytes.NewReader(body))
			res.ContentLength = int64(len(body))
			res.Header.Del("Content-Encoding")
			return res, nil
		}

		if solved {
			return nil, errors.New("origin browser challenge still present after solving")
		}
		a.store.rememberChallengeCookie(ch.cookie)
		solved = true

		if ch.target != "" {
			if tu, err := url.Parse(ch.target); err == nil && tu.Host == originHost {
				currentURL = tu.String()
			}
		}
	}
	return nil, errors.New("too many hops while fetching origin")
}

func (a *app) fetchText(ctx context.Context, cfg config, rawURL string) (string, error) {
	res, err := a.fetchFromOrigin(ctx, cfg, rawURL, "text/plain,*/*;q=0.8")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		return "", fmt.Errorf("origin txt responded %d", res.StatusCode)
	}
	text, err := io.ReadAll(io.LimitReader(res.Body, maxTXTBytes))
	if err != nil {
		return "", err
	}
	s := string(text)
	if detectChallenge(s) != nil || looksLikeHTMLDocument(s) {
		return "", errors.New("origin returned HTML page instead of TXT list")
	}
	return s, nil
}

/* ---------------- TXT 列表加载与缓存 ---------------- */

// loadList 读取一个 TXT 列表（pc/images、pc/young、pe/images、pe/young）：
//   - 命中未过期的进程内缓存：直接返回，不回源
//   - 进程内未命中时查询边缘缓存（Workers Cache API），供跨请求复用
//     （workers-go 每个请求都会重新实例化 Wasm，进程内存无法跨请求保留）
//   - 过期时并发请求合并为一次回源
//   - 回源失败但存在未超过 listStale 的旧数据（内存或边缘缓存）：降级返回旧数据（stale）
func (a *app) loadList(r *http.Request, cfg config, folder, name string) (listResult, error) {
	ctx := r.Context()
	key := folder + "/" + name
	s := a.store
	now := time.Now()

	s.mu.Lock()
	cached := s.lists[key]
	if cached != nil && now.Sub(cached.at) < cfg.listTTL {
		res := listResult{key: key, lines: cached.lines, cache: "hit", age: now.Sub(cached.at)}
		s.mu.Unlock()
		return res, nil
	}
	if call, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.res, call.err
		case <-ctx.Done():
			return listResult{}, ctx.Err()
		}
	}
	call := &listCall{done: make(chan struct{})}
	s.inflight[key] = call
	s.mu.Unlock()

	// 跨请求边缘缓存：新鲜数据直接返回
	freshURL := a.listCacheURL(r, folder, name, false)
	if text, cachedAt, ok := a.edgeGetText(r, freshURL); ok && text != "" {
		age := time.Since(time.UnixMilli(cachedAt))
		if cachedAt > 0 && age >= 0 && age < cfg.listTTL {
			if lines, perr := parseList(text); perr == nil {
				s.mu.Lock()
				s.lists[key] = &listEntry{lines: lines, at: time.UnixMilli(cachedAt)}
				s.mu.Unlock()
				return listResult{key: key, lines: lines, cache: "edge", age: age}, nil
			}
		}
	}

	// 共享的回源任务不随首个请求的取消而中断
	bgCtx := context.WithoutCancel(ctx)
	go func() {
		res, err := a.fetchListRemote(bgCtx, cfg, key, folder, name, cached, r)
		s.mu.Lock()
		if err == nil && res.cache == "refresh" {
			s.lists[key] = &listEntry{lines: res.lines, at: time.Now()}
		}
		if err != nil {
			fmt.Printf("[list] origin failed for %s: %v\n", key, err)
		}
		call.res, call.err = res, err
		delete(s.inflight, key)
		close(call.done)
		s.mu.Unlock()
	}()

	select {
	case <-call.done:
		return call.res, call.err
	case <-ctx.Done():
		return listResult{}, ctx.Err()
	}
}

func (a *app) fetchListRemote(ctx context.Context, cfg config, key, folder, name string, cached *listEntry, r *http.Request) (listResult, error) {
	u := cfg.origin + "/data/txt/" + folder + "/" + name + ".txt"
	var lastErr error
	for attempt := 0; attempt < listFetchRetryCount; attempt++ {
		text, err := a.fetchText(ctx, cfg, u)
		if err == nil {
			lines, perr := parseList(text)
			if perr == nil {
				// 写入边缘缓存：新鲜副本（listTTL）+ 兜底副本（listTTL + listStale）
				a.edgePutText(r, a.listCacheURL(r, folder, name, false), text, cfg.listTTL)
				a.edgePutText(r, a.listCacheURL(r, folder, name, true), text, cfg.listTTL+cfg.listStale)
				return listResult{key: key, lines: lines, cache: "refresh", text: text}, nil
			}
			err = perr
		}
		lastErr = err
		if attempt == 0 {
			if !sleepContext(ctx, listRetryDelayMS*time.Millisecond) {
				return listResult{}, ctx.Err()
			}
		}
	}
	// 源站故障：优先尝试边缘缓存里的兜底副本（跨请求可用）
	if text, cachedAt, ok := a.edgeGetText(r, a.listCacheURL(r, folder, name, true)); ok && text != "" {
		if lines, perr := parseList(text); perr == nil {
			age := time.Since(time.UnixMilli(cachedAt))
			if cachedAt == 0 || age <= cfg.listTTL+cfg.listStale {
				return listResult{key: key, lines: lines, cache: "stale", age: age}, nil
			}
		}
	}
	// 再尝试进程内旧数据
	if cached != nil && time.Since(cached.at) <= cfg.listStale {
		return listResult{
			key:   key,
			lines: cached.lines,
			cache: "stale",
			age:   time.Since(cached.at),
		}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("failed to load list %s", key)
	}
	return listResult{}, lastErr
}

/* ---------------- 跨请求文本缓存（基于 Workers Cache API） ---------------- */

func (a *app) listCacheURL(r *http.Request, folder, name string, stale bool) string {
	origin := requestOrigin(r)
	if origin == "" {
		origin = "https://cache.local"
	}
	suffix := ".txt"
	if stale {
		suffix = ".stale"
	}
	return origin + "/__animepic_edge_cache/lists/" + folder + "/" + name + suffix
}

func (a *app) edgeGetText(r *http.Request, rawURL string) (string, int64, bool) {
	c := a.getCache()
	if c == nil {
		return "", 0, false
	}
	key, err := http.NewRequestWithContext(r.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, false
	}
	res, err := c.Get(key)
	if err != nil || res == nil {
		return "", 0, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		return "", 0, false
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxTXTBytes))
	if err != nil {
		return "", 0, false
	}
	cachedAt, _ := strconv.ParseInt(res.Header.Get("X-Cached-At"), 10, 64)
	return string(body), cachedAt, true
}

func (a *app) edgePutText(r *http.Request, rawURL string, text string, ttl time.Duration) {
	c := a.getCache()
	if c == nil || ttl <= 0 {
		return
	}
	seconds := int64(ttl / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	key, err := http.NewRequestWithContext(r.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		return
	}
	headers := make(http.Header)
	headers.Set("Content-Type", "text/plain; charset=utf-8")
	headers.Set("Cache-Control", fmt.Sprintf("public, max-age=%d", seconds))
	headers.Set("X-Cached-At", strconv.FormatInt(time.Now().UnixMilli(), 10))
	headers.Set("Content-Length", strconv.Itoa(len(text)))
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Header:        headers,
		Body:          io.NopCloser(strings.NewReader(text)),
		ContentLength: int64(len(text)),
		Request:       key,
	}
	if err := c.Put(key, resp); err != nil {
		fmt.Printf("[list] edge cache put skipped: %v\n", err)
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
