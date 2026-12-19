# AnimePic API · Cloudflare Workers（Go / WebAssembly）

为二次元图片站 `https://image.oak-ms.top` 提供 Cloudflare Workers 边缘加速的纯 API 项目：**用 Go 编写核心逻辑，编译为 WebAssembly 运行在 Cloudflare Workers 上**，与 EdgeOne Makers 版本保持相同的接口、参数与返回格式，不包含任何 HTML 页面。

底层使用 [`github.com/syumai/workers-go`](https://github.com/syumai/workers-go) 把 Go 的 `net/http` 处理器跑在 Workers 上，默认用 **TinyGo 0.45** 编译（产物约 1.3MB，gzip 后约 460KB，冷启动更快）。

## 接口

所有接口均为 `GET`，支持 `HEAD` 与 `OPTIONS`（CORS）。

| 接口 | 说明 |
| --- | --- |
| `/api/pc` | 随机横图，302 跳转到加速域名下的图片地址 |
| `/api/pc?type=young` | 只返回青少年适应的横图 |
| `/api/pc?json=1` | 返回 `{"url":"https://<加速域名>/uploads/xx.jpg"}` |
| `/api/pe` / `/api/pe?type=young` / `/api/pe?json=1` | 随机竖图（同上） |
| `/api/auto` | 按访问设备自适应：**电脑返回随机横图（`pc`）**，**手机返回随机竖图（`pe`）**，302 跳转 |
| `/api/auto?device=pc\|pe` | 强制指定横图 / 竖图（不传时按 `Sec-CH-UA-Mobile` / User-Agent 自动判断；也支持 `desktop` / `mobile`） |
| `/api/auto?type=young` / `/api/auto?json=1` | 自适应图库中的青少年适应图片 / 以 JSON 返回地址 |
| `/api/info` | 返回源站配置、缓存策略与列表缓存状态 |
| `/api/list` | 返回图库全部图片地址（预热/调试），支持 `?folder=pc\\|pe\\|auto`、`?format=txt` |
| `/uploads/<文件名>.<后缀>` | 图片回源代理 + 边缘缓存 |

行为与原站一致：

- 带任意 `json` 查询参数时返回 JSON `{"url": "..."}`；否则返回 `302`，`Location` 为图片地址。
- 随机接口响应统一带 `Cache-Control: no-store`，不会缓存 API 结果；每次请求都会重新随机选图。由于 Workers 每请求都会重建 Wasm 实例，随机种子取自 `crypto/rand`（Workers 的 `crypto.getRandomValues`）并混入请求唯一的 `CF-Ray`，因此不会出现「一直返回同一张图」。
- `/api/auto` 按设备选择图库（电脑 → `pc`，手机 → `pe`），不再把横图和竖图混合随机，因此电脑端不会返回竖图；可用 `?device=pc` 或 `?device=pe` 强制指定。
- 图库为空 → `404 no images available`；源站不可用且无可用缓存 → `502 upstream unavailable`；`?json=1` 时返回 `{"error":"upstream unavailable"}`。
- 仅允许 `/uploads/<字母数字文件名>.<jpg|jpeg|png|gif|webp|avif|bmp>`；`/uploads/pending/` 待审目录与含 `/`、`\\` 的路径一律 `404`。
- 源站若被 InfinityFree 的浏览器校验页（`slowAES.decrypt` + `__test` Cookie）拦截，会自动用 Go 的 `crypto/aes` 算出 Cookie 并重试；普通 HTML 错误页绝不会被当作 TXT 列表或图片缓存，也不会进入 `Location`。
- 图片响应带 `Cache-Control: public, max-age=31536000, s-maxage=31536000, immutable`，并带 `X-Cache: MISS|HIT`、`X-Accelerator: Cloudflare-Workers`。

## 加速原理

| 环节 | 处理方式 |
| --- | --- |
| 随机选图 | 在边缘函数内完成选图，接口响应 `Cache-Control: no-store`（保持随机性） |
| TXT 列表 | 进程内缓存 5 分钟 + **Cache API 跨请求缓存**（新鲜副本 TTL 5 分钟，兜底副本 TTL 35 分钟），源站异常时自动使用旧列表 |
| 图片分发 | `/uploads/*` 首次回源后写入 **Workers Cache API**（数据中心边缘缓存）并配合浏览器一年强缓存，后续请求不再回源；缓存键忽略查询参数，`?v=1` 之类的参数同样命中 |
| 浏览器校验 | 自动求解 InfinityFree slowAES 校验页并重试 |

> 为什么列表需要 Cache API 跨请求缓存：`workers-go` 每个请求都会实例化一次 Wasm 实例，Go 的进程内存无法跨请求保留；因此 TXT 列表除了内存缓存外，还会写入 Workers Cache API，避免每个 API 请求都回源慢源站（实测第二次请求起 `X-List-Cache` 为 `edge`，不再回源 TXT）。

## 目录结构

```text
.
├── main.go                  # 入口：workers.Serve(newApp())
├── app.go                   # 路由、接口处理器、图片代理、精简 JSON 编码器
├── lists.go                 # TXT 列表加载/解析/缓存（内存 + Cache API）、源站请求与挑战处理
├── challenge.go             # InfinityFree slowAES 校验页识别与 AES-128-CBC 求解
├── platform_wasm.go         # js/wasm 平台：Workers fetch、环境变量、Cache API
├── platform_other.go        # 本地/测试平台：标准 http.Client、os.Getenv、内存缓存
├── app_test.go              # 单元测试（mock 源站，覆盖接口、缓存、挑战页、边界情况）
├── scripts/build.mjs        # 构建脚本：TinyGo 优先（可自动下载），失败回退标准 Go
├── scripts/warmup.mjs       # 边缘缓存预热脚本（Node.js 18+，无第三方依赖）
├── package.json             # build / deploy / dev 脚本与 wrangler
├── wrangler.jsonc           # Workers 配置：入口 build/worker.mjs、构建命令、环境变量
├── go.mod / go.sum
└── .gitignore
```

## 快速开始（本地）

前置要求：

- Node.js 18+
- Go 1.24+（标准构建）；想用 TinyGo 构建需要 **Go 1.26~1.27**（TinyGo 0.45 要求）
- TinyGo 0.45+（可选：未安装时 Linux x64 会由构建脚本自动下载到 `.tools/`；Windows/macOS 请自行安装）

```bash
npm install
npm run dev            # wrangler dev，本地 http://localhost:8787
npm test               # go test ./...（本地单元测试，不需要 Workers 环境）
npm run build          # 生成 build/worker.mjs、wasm_exec.js、runtime.mjs、app.wasm
npm run build:go       # 强制使用标准 Go 构建（不使用 TinyGo）
npm run deploy         # wrangler deploy 部署（首次需 npx wrangler login）
```

本地运行 `wrangler dev` 时，可以在命令里临时覆盖环境变量：

```bash
npx wrangler dev --var ORIGIN_BASE:https://image.oak-ms.top --var PUBLIC_BASE:https://example.com
```

构建产物大小（实测）：

| 构建方式 | app.wasm | gzip 后 |
| --- | --- | --- |
| TinyGo 0.45（推荐） | 约 1.3MB | 约 460KB |
| 标准 Go（回退） | 约 10.6MB | 约 2.84MB（免费版 3MB 上限内，但接近上限） |

## 部署到 Cloudflare Workers

### 方式 A：本地 Wrangler 部署（推荐，可拿到 TinyGo 小体积）

```bash
npx wrangler login   # 或设置 CLOUDFLARE_API_TOKEN
npm run deploy
```

`wrangler deploy` 会先执行 `npm run build`：本机装了 TinyGo 就产出约 460KB 的 wasm；没装则自动回退标准 Go 构建。

### 方式 B：GitHub 集成（Workers Builds）

1. 把本项目推送到 GitHub 仓库（`main` 分支）。
2. 打开 Cloudflare Dashboard → **Workers & Pages → Create → Import a repository**，选择该仓库。
3. 构建设置无需填写：`wrangler.jsonc` 已声明入口 `./build/worker.mjs` 与构建命令 `npm run build`。Workers Builds 构建镜像预装 Go 1.27，构建脚本会自动下载 TinyGo 0.45 并把 `build/` 产物上传。
4. 在项目 **Settings → Variables and Secrets** 按需添加环境变量（见下表），然后重新部署。

> 构建机若无法下载 TinyGo，会自动回退到标准 Go 构建（gzip 约 2.84MB，仍可部署），不会导致构建失败。

### 绑定自定义域名（重要）

**Workers Cache API 只在自定义域名（或配置了路由的域名）上生效，`*.workers.dev` 默认子域不支持缓存**。不绑定自定义域名时：接口仍可用，但图片代理每次仍会回源，且 TXT 列表缓存失效，加速效果大打折扣。

1. 在 Workers 项目 → **Settings → Domains & Routes → Add → Custom domain**，绑定例如 `api.oak-ms.top`（域名需已托管在 Cloudflare）。
2. 绑定后把 `PUBLIC_BASE` 设为该域名（如 `https://api.oak-ms.top`）；不设置时默认使用请求域名，通常也正确。
3. 访问 `https://<你的域名>/api/info` 确认 `origin`、`publicBase`、`cache` 配置。

## 环境变量

在 `wrangler.jsonc` 的 `vars` 或 Cloudflare 控制台 **Settings → Variables and Secrets** 配置（不配置时使用默认值）。

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `ORIGIN_BASE` | `https://image.oak-ms.top` | 源站地址；TXT 固定读 `${ORIGIN_BASE}/data/txt/...`，图片固定回源 `${ORIGIN_BASE}/uploads/...` |
| `PUBLIC_BASE` | 空（取请求域名） | 对外输出的图片地址前缀，影响 `Location` 与 `?json=1` 的 `url` |
| `LIST_TTL_MS` | `300000` | TXT 列表缓存时间（毫秒，默认 5 分钟） |
| `LIST_STALE_MS` | `1800000` | 源站异常时允许使用旧列表的最长时间（毫秒，默认 30 分钟） |
| `UPSTREAM_TIMEOUT_MS` | `12000` | 单次源站请求超时（毫秒）；本地/标准客户端生效，Workers 环境同时受平台 fetch 超时约束 |

## 本地测试

```bash
npm test
```

`app_test.go` 使用标准 `net/http` 起 mock 源站并直接调用 Go 处理器，覆盖：

- 随机接口 302 / JSON / `type=young` / `auto` 按设备选库（电脑横图、手机竖图、`device` 覆盖），`PUBLIC_BASE` 覆盖
- 每次新建 app 实例模拟 Workers 新 Wasm 实例时，随机选图结果不会恒为同一张
- `/api/list`（JSON 与 txt、去重）、`/api/info`
- 图片代理：首次 MISS → 再次 HIT 且只回源一次、带查询参数复用同一缓存、HEAD 无响应体且不带 `Content-Length`（Cloudflare 运行时要求）、非法路径/待审目录 404、HTML 错误页 502 且不缓存、octet-stream 推断 MIME、源站 520 重试
- slowAES 校验页识别与 Cookie 求解（`3c5b2bd82a6e6c7b5685664632a22650`）、TXT 返回 HTML 时 502 且不缓存
- TXT 列表缓存命中、过期后源站异常走 stale、无缓存失败 502
- OPTIONS 204 / POST 405 / 未知路径 404

已在 `wrangler dev`（workerd + Miniflare）中用 TinyGo 产物做过端到端验证：接口、Cache API 跨请求复用（`X-List-Cache: edge`）、图片 MISS→HIT、HEAD、查询参数命中缓存、挑战页自动求解均正常。

## 部署后验证与预热

```bash
# 状态与配置
curl "https://<加速域名>/api/info"

# 随机接口
curl -i "https://<加速域名>/api/pc"
curl "https://<加速域名>/api/pc?json=1"

# 图片缓存：第一次 X-Cache: MISS，第二次 X-Cache: HIT
curl -I "https://<加速域名>/uploads/1.jpg"
```

部署（或重新部署）后建议执行一次全量预热，把所有图片提前写进边缘缓存：

```bash
node scripts/warmup.mjs https://<加速域名>
# 可选：--folder pc --concurrency 6 --limit 20
```

脚本会通过 `/api/list` 获取全部图片地址，并发 GET 每张图片并逐张输出 `X-Cache`（MISS/HIT）、大小、耗时，失败项会列出，可重复运行补齐。

## 注意事项与限制

- 源站缓存/域名需正确：源站 `image.oak-ms.top` 的 TXT 必须允许匿名读取；源站本身故障（5xx/520）时，加速站只能在有缓存列表时兜底，不会凭空生成图片。
- 图片缓存长期有效（Cache API + 浏览器缓存一年）。图片文件名全局递增且不复用，因此缓存是安全的；但图片被下架/替换后，已缓存的旧 URL 在缓存过期前仍可能被访问（与所有 CDN 行为一致），如需立刻失效请更换文件名或清除 Workers 缓存。
- 免费版 Workers 限制：每天 10 万次请求、单请求 CPU 时间 10ms、Worker 体积 3MB（压缩后）。TinyGo 产物约 460KB，体积与冷启动都远优于标准 Go 构建。
- `workers-go` 每个请求都会重新实例化 Wasm；TinyGo 冷启动很快，列表与图片缓存通过 Cache API 跨请求保存，因此不依赖 Wasm 进程内存。
- Worker 返回的 `HEAD` 响应不带 `Content-Length`（Cloudflare 运行时不允许 `Content-Length` 与实际 body 长度不一致）。
- 图片体积大仍是体感速度的主要瓶颈（部分原图 3MB+）。CDN 只缩短链路，不压缩文件；建议在上传侧把图片压缩到 1600~1920px、WebP 质量 78~82。
- 根路径 `/` 返回 404 属正常现象（本项目不含任何页面）。
