//go:build js && wasm

package main

import (
	"net/http"

	"github.com/syumai/workers-go/cloudflare"
	"github.com/syumai/workers-go/cloudflare/cache"
	"github.com/syumai/workers-go/cloudflare/fetch"
)

// envGet 读取 Cloudflare Workers 的绑定/环境变量（wrangler.jsonc vars 或控制台变量）。
func envGet(name string) string {
	return cloudflare.Getenv(name)
}

// newHTTPClient 使用 Workers 原生 fetch 作为出站客户端。
func newHTTPClient() *http.Client {
	return fetch.NewClient().HTTPClient(fetch.RedirectModeFollow)
}

type workersCache struct {
	c *cache.Cache
}

func newEdgeCache() edgeCache {
	return &workersCache{c: cache.New()}
}

func (w *workersCache) Get(req *http.Request) (*http.Response, error) {
	res, err := w.c.Match(req, &cache.MatchOptions{IgnoreMethod: true})
	if err != nil {
		return nil, errCacheMiss
	}
	return res, nil
}

func (w *workersCache) Put(req *http.Request, res *http.Response) error {
	return w.c.Put(req, res)
}
