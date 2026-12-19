package main

import "github.com/syumai/workers-go"

func main() {
	// workers.Serve 在 Workers（js/wasm）下把请求交给 Go 的 net/http 处理器；
	// 在本地非 wasm 环境下启动 :9900 的普通 HTTP 服务，便于调试。
	workers.Serve(newApp())
}
