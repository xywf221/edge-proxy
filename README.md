# edge-proxy

Go 客户端库，把普通 HTTP(S) 请求通过边缘函数的 `/any/<目标URL>` 反代发出去（ESA `/any/` 与 EdgeOne 版的 `/any/` 都兼容）。支持**指定边缘 IP（优选 IP）**：连接打到选定 IP，但 Host 头与 TLS SNI 仍是代理域名。

- 模块：`github.com/xywf221/edge-proxy`
- 包名：`edgeproxy`
- 无第三方依赖，仅用 Go 标准库

## 快速开始

像配 SOCKS5 / HTTP 代理 URL 一样传一个代理串：

```go
package main

import (
	"fmt"
	"io"
	"net/http"

	"github.com/xywf221/edge-proxy"
)

func main() {
	rt, err := edgeproxy.New("edge://proxy.esa.proce.top?ip=163.181.78.165")
	if err != nil {
		panic(err)
	}
	client := &http.Client{Transport: rt, Timeout: 30 * time.Second}

	resp, err := client.Get("https://ipv4.icanhazip.com/")
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	fmt.Println(resp.StatusCode, string(body))
}
```

默认用 HTTPS 连边缘。若用 HTTP 连边缘（`?scheme=http`），等价于：

```bash
curl --location 'http://163.181.78.165/any/https://ipv4.icanhazip.com/' \
  --header 'Host: proxy.esa.proce.top'
```

也提供 `edgeproxy.NewClient("edge://proxy.esa.proce.top?ip=163.181.78.165")` 直接拿到 `*http.Client`（等价于 `New` + `(*Transport).Client()`）。

## 代理串格式（proxy spec）

`New` / `NewClient` 只接受 `edge://` 代理串，不兼容裸 host、`http(s)://`、`edge+http://` 等历史写法：

| 写法 | 含义 |
|---|---|
| `edge://proxy.esa.proce.top` | 走 DNS 连代理域名，默认 HTTPS，前缀 `/any/` |
| `edge://proxy.esa.proce.top?ip=163.181.78.165` | 代理域名 + 指定边缘 IP（优选 IP）；`ip` 可重复或用逗号分隔，按顺序回退 |
| `edge://163.181.78.165?host=proxy.esa.proce.top` | URL 主机是边缘 IP，`host=` 指定 Host/SNI 代理域名 |
| `edge://163.181.78.165/any?host=proxy.esa.proce.top&scheme=http` | 用 HTTP 连边缘（默认是 HTTPS） |
| `edge://proxy.esa.proce.top/custom/any` | 自定义路径前缀（等价于 `?prefix=custom/any`） |

查询参数：`host`（Host/SNI 域名，URL 主机是 IP 时必填）、`ip`（追加的边缘端点，可重复/逗号分隔）、`prefix`（覆盖路径前缀）、`scheme`（连边缘的协议 `http`/`https`，默认 `https`；也可用 `edgeproxy.WithScheme` 覆盖）。未知参数、重复出现的非 `ip` 参数、空值、非法转义都会被拒绝。

## 复用现有 http.Client

`*edgeproxy.Transport` 实现了 `http.RoundTripper`，可以直接塞进自己的 `http.Client`：

```go
rt, err := edgeproxy.New("edge://proxy.esa.proce.top?ip=163.181.78.165,163.181.78.166:80")
if err != nil {
	log.Fatal(err)
}

client := &http.Client{
	Transport: rt,
	Timeout:   30 * time.Second,
	// Jar / CheckRedirect 等按需设置
}
defer rt.CloseIdleConnections()
```

### 和 SOCKS5 / HTTP 代理的区别

SOCKS5 是 TCP 隧道，HTTP 代理的 CONNECT 也是隧道，所以可以直接 `&http.Transport{Dial: dialer.Dial}` 或 `Proxy: http.ProxyURL(...)`，对上层完全透明。ESA 的 `/any/` 是**应用层 HTTP 反代**（靠路径前缀 + Host 路由），既不支持 CONNECT，也不会把 `GET https://target/` 这种代理请求转成 `/any/...`，所以：

- 只换 `http.Transport.Dial` 改不了 HTTP 请求行和 Host，到不了 `/any/`；
- 也不能直接配成系统/第三方工具的 HTTP(S) proxy URL 来用；
- 正确接入层是 `http.RoundTripper`（本库的 `*Transport`）：它负责把请求改写成 `http(s)://<代理域名>/any/<目标URL>`。

如果只是想换拨号实现（比如沿用现有 dialer），可以用 `WithDialer` / `WithDialContext` 注入，而 Host 改写仍由本库完成。

## edge-proxy-server（本地 HTTP 代理）

仓库自带一个本地 HTTP 正向代理，内部用本库把请求转发到边缘 `/any/`：

```bash
# 直接运行（默认监听 127.0.0.1:8080，代理串默认 edge://proxy.esa.proce.top）
go run ./cmd/edge-proxy-server \
  -listen 127.0.0.1:8080 \
  -proxy 'edge://proxy.esa.proce.top?ip=163.181.78.165&scheme=http'

# 编译
go build -o edge-proxy-server ./cmd/edge-proxy-server
```

客户端把本机地址当 HTTP 代理用（仅明文 `http://` 目标）：

```bash
curl -x http://127.0.0.1:8080 http://example.com/
# 或 HTTP_PROXY=http://127.0.0.1:8080 ...
```

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-listen` | `127.0.0.1:8080` | 本地监听地址 |
| `-proxy` | `edge://proxy.esa.proce.top` | 传给 `edgeproxy.New` 的 `edge://` 代理串 |
| `-insecure` | `false` | 跳过到边缘的 TLS 证书校验 |
| `-v` | `false` | 打印每个转发请求的日志 |

限制说明：

- **不支持 `CONNECT`**（返回 501）：边缘 `/any/` 是应用层 HTTP 反代，不是 TCP 隧道，无法给客户端提供端到端 TLS 隧道，因此标准客户端通过 `HTTP(S)_PROXY` 访问 `https://` 目标会失败；HTTPS 目标请直接在 Go 代码中使用本库的 `RoundTripper`。
- 只接受绝对 URI 形式的代理请求（`GET http://host/path HTTP/1.1`）；`GET /healthz` 返回 `ok`，`GET /` 返回用法提示，其他 origin-form 请求返回 400。
- 请求/响应头会过滤 hop-by-hop 头；响应体流式转发并逐块 flush，不整包缓冲；不设读写超时以支持长时间流式响应。
- 收到 `SIGINT` / `SIGTERM` 时优雅关闭（10s 超时）。

## 选项

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithScheme("http"\|"https")` | 取代理串的 `scheme=`，未写时 `"https"` | 覆盖到边缘节点的连接协议。`https` 时用代理域名做 SNI 和证书校验 |
| `WithPort(port)` | 协议默认端口 | 边缘端口；不能与已带端口的代理串（URL authority 或 `host=`）同时使用 |
| `WithIPs(ips...)` | 无（走 DNS） | 追加自定义边缘 IP/端点，按传入顺序拨号，失败自动试下一个；可多次调用追加 |
| `WithPrefix(prefix)` | `"/any/"` | 代理路径前缀，自动补首尾 `/`；`"/"` 表示直接用完整 URL 形式 |
| `WithConnectTimeout(d)` | `5s` | 单次 TCP 连接超时 |
| `WithResponseHeaderTimeout(d)` | 0（不限） | 等待边缘响应头的超时 |
| `WithTLSConfig(cfg)` | 默认校验 | 自定义 TLS 配置（如自签证书、`InsecureSkipVerify`） |
| `WithDialer(d *net.Dialer)` | 内置 5s 超时 dialer | 替换底层 dialer（会复制，不改调用方的值） |
| `WithDialContext(fn)` | 无 | 完全替换拨号函数；收到最终端点地址（有 IP 时是 `IP:port`）。设置后 `WithConnectTimeout` / `WithDialer` 不再生效 |

`WithIPs` 条目支持：`163.181.78.165`、`163.181.78.165:8080`、`2001:db8::1`、`[2001:db8::1]:443`。没写端口时沿用边缘 URL 的端口（http 80 / https 443）。

## 行为说明

- 请求被改写为 `http(s)://<host><prefix><目标URL>`：保留 method、请求头、body 和 context；原 `Host` 会被改成代理域名。目标 URL 的 fragment 不会发送。
- 响应体**流式返回**，不整包缓冲；`resp.Request` 指回原始目标请求，cookie jar 和客户端重定向都按目标 URL 工作。
- 使用 `WithIPs` 时，URL 里的 `Host` 仍保持代理域名，因此 TLS SNI、证书校验、HTTP `Host` 头都无需手工处理；只有底层 TCP 拨号被换成指定 IP。
- 同一条连接会复用（keep-alive），所以已建立的连接会固定留在某个 IP 上；需要换 IP 时等连接自然断开或调用 `CloseIdleConnections()`，也可以按需要只创建一个客户端对应一个 IP。
- 多个 IP 按顺序尝试，前面的 IP 优选/可用时不会用到后面的；重试仅发生在 TCP 连接失败时（不会自动重试业务请求）。
- 目标 URL 仅支持 `http` / `https`。边缘 `/any/` 会拦截回环、内网和云元数据地址；ESA 的 `fetch` 还只支持域名不支持 IP 目标地址。
- 上游的重定向由边缘函数在服务端 `redirect: 'follow'` 跟随（ESA 单次执行最多 4 个子请求，每次重定向占 1 个）；如果边缘本身返回 3xx，Go 客户端会通过同一个 Transport 继续请求。
- 默认用 `https` 连边缘（`scheme=https`）；代理域名证书无效/环境不支持 TLS 时用 `?scheme=http` 或 `WithScheme("http")`；临时跳过校验可用 `WithTLSConfig(&tls.Config{InsecureSkipVerify: true})`。
- 到边缘这一跳不会自动加 `Accept-Encoding` 或自动解压（`DisableCompression = true`），请求/响应头保持透明；上游的编码处理由边缘函数负责。

## 测试

```bash
go test ./...
```

单测用 `httptest` 起假的边缘服务并把 IP 指向它，覆盖代理串解析、URL 改写与编码保留、Host/SNI、IPv4/IPv6 端点解析、多 IP 回退、自定义前缀、自定义 dialer/dial 函数、流式响应、客户端重定向和并发安全；`cmd/edge-proxy-server` 另有端到端测试覆盖 HTTP 转发、头过滤、流式响应、CONNECT 拒绝和本地端点。