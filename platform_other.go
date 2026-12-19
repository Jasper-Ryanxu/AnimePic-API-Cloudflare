//go:build !(js && wasm)

package main

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
)

// envGet 本地运行 / 单元测试时从进程环境变量读取配置。
func envGet(name string) string {
	return os.Getenv(name)
}

// newHTTPClient 本地运行 / 单元测试时使用标准 HTTP 客户端（请求超时由 context 控制）。
func newHTTPClient() *http.Client {
	return &http.Client{}
}

type memCacheEntry struct {
	status int
	header http.Header
	body   []byte
}

// memCache 是 Cache API 的本地内存替身，便于 `go run .` 与单元测试验证缓存逻辑。
type memCache struct {
	mu      sync.Mutex
	entries map[string]*memCacheEntry
	order   []string
}

const memCacheMaxEntries = 64

func newEdgeCache() edgeCache {
	return &memCache{entries: make(map[string]*memCacheEntry)}
}

func (m *memCache) Get(req *http.Request) (*http.Response, error) {
	key := req.URL.String()
	m.mu.Lock()
	e := m.entries[key]
	m.mu.Unlock()
	if e == nil {
		return nil, errCacheMiss
	}
	h := e.header.Clone()
	h.Set("Content-Length", strconv.Itoa(len(e.body)))
	return &http.Response{
		StatusCode:    e.status,
		Status:        strconv.Itoa(e.status) + " " + http.StatusText(e.status),
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(e.body)),
		ContentLength: int64(len(e.body)),
	}, nil
}

func (m *memCache) Put(req *http.Request, res *http.Response) error {
	if res == nil || res.Body == nil {
		return nil
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	key := req.URL.String()
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.entries[key]; !exists {
		if len(m.order) >= memCacheMaxEntries {
			oldest := m.order[0]
			m.order = m.order[1:]
			delete(m.entries, oldest)
		}
		m.order = append(m.order, key)
	}
	m.entries[key] = &memCacheEntry{
		status: res.StatusCode,
		header: res.Header.Clone(),
		body:   body,
	}
	return nil
}
