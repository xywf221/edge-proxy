# edge-proxy

Go 客户端库，把普通 HTTP(S) 请求通过边缘函数的 `/any/<目标URL>` 反代发出去（ESA `/any/` 与 EdgeOne 版的 `/any/` 都兼容）。支持**指定单个边缘 IP（优选 IP）**：连接打到选定 IP，但 Host 头与 TLS SNI 仍是代理域名。

- 模块：`github.com/xywf221/edge-proxy`
- 包名：`edgeproxy`
- 无第三方依赖，仅用 Go 标准库
- 面向 LLM/代码助手的精简参考：`llms.txt`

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
| `edge://proxy.esa.proce.top?ip=163.181.78.165` | 代理域名 + 指定单个边缘 IP（优选 IP）；不支持多个 IP 或自动回退 |
| `edge://163.181.78.165?host=proxy.esa.proce.top` | URL 主机是边缘 IP，`host=` 指定 Host/SNI 代理域名 |
| `edge://163.181.78.165/any?host=proxy.esa.proce.top&scheme=http` | 用 HTTP 连边缘（默认是 HTTPS） |
| `edge://proxy.esa.proce.top/custom/any` | 自定义路径前缀（等价于 `?prefix=custom/any`） |

查询参数：`host`（Host/SNI 域名，URL 主机是 IP 时必填）、`ip`（钉住单个边缘端点，IP 或 host，可带 `:port`）、`prefix`（覆盖路径前缀）、`scheme`（连边缘的协议 `http`/`https`，默认 `https`；也可用 `edgeproxy.WithScheme` 覆盖）。未知参数、重复出现的参数（包括 `ip`）、空值、逗号分隔的 `ip`、非法转义都会被拒绝；URL 主机已作为边缘端点（与 `host=` 不同）时再写 `ip=` 也会报错，因为只允许一个边缘端点。

## 复用现有 http.Client

`*edgeproxy.Transport` 实现了 `http.RoundTripper`，可以直接塞进自己的 `http.Client`：

```go
rt, err := edgeproxy.New("edge://proxy.esa.proce.top?ip=163.181.78.165")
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

## 选项

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithScheme("http"\|"https")` | 取代理串的 `scheme=`，未写时 `"https"` | 覆盖到边缘节点的连接协议。`https` 时用代理域名做 SNI 和证书校验 |
| `WithPort(port)` | 协议默认端口 | 边缘端口；不能与已带端口的代理串（URL authority、`host=` 或 `ip=` 端点）或带端口的 `WithIP` 同时使用 |
| `WithIP(ip)` | 无（走 DNS） | 钉住单个自定义边缘 IP/端点（IP 或 host，可带 `:port`）；代理串已指定端点或重复调用会报错 |
| `WithPrefix(prefix)` | `"/any/"` | 代理路径前缀，自动补首尾 `/`；`"/"` 表示直接用完整 URL 形式 |
| `WithConnectTimeout(d)` | `5s` | 单次 TCP 连接超时 |
| `WithResponseHeaderTimeout(d)` | 0（不限） | 等待边缘响应头的超时 |
| `WithTLSConfig(cfg)` | 默认校验 | 自定义 TLS 配置（如自签证书、`InsecureSkipVerify`） |
| `WithDialer(d *net.Dialer)` | 内置 5s 超时 dialer | 替换底层 dialer（会复制，不改调用方的值） |
| `WithDialContext(fn)` | 无 | 完全替换拨号函数；收到最终端点地址（有 IP 时是 `IP:port`）。设置后 `WithConnectTimeout` / `WithDialer` 不再生效 |

`WithIP` 条目支持：`163.181.78.165`、`163.181.78.165:8080`、`2001:db8::1`、`[2001:db8::1]:443`。没写端口时沿用边缘 URL 的端口（http 80 / https 443）。库只支持一个边缘端点，不做多 IP 回退或轮询；有多个优选 IP 时请按 IP 建多个 `Transport`（或 `Client`），在调用方自己组池。

```go
ips := []string{"163.181.78.165", "163.181.78.166"}
transports := make([]*edgeproxy.Transport, 0, len(ips))
for _, ip := range ips {
	rt, err := edgeproxy.New("edge://proxy.esa.proce.top", edgeproxy.WithIP(ip))
	if err != nil {
		return err
	}
	transports = append(transports, rt)
}
// 选哪个 Transport 由你的池决定：轮询、健康检查、故障切换都在调用方实现。
// 不再使用时逐个调用 CloseIdleConnections()。
```

## 行为说明

- 请求被改写为 `http(s)://<host><prefix><目标URL>`：保留 method、请求头、body 和 context；原 `Host` 会被改成代理域名。目标 URL 的 fragment 不会发送。
- 响应体**流式返回**，不整包缓冲；`resp.Request` 指回原始目标请求，cookie jar 和客户端重定向都按目标 URL 工作。
- 使用 `WithIP` 或代理串中的 `ip=` 时，URL 里的 `Host` 仍保持代理域名，因此 TLS SNI、证书校验、HTTP `Host` 头都无需手工处理；只有底层 TCP 拨号被换成指定的单个边缘端点。
- 同一条连接会复用（keep-alive），所以已建立的连接会固定留在当前端点上；需要换 IP 时等连接自然断开或调用 `CloseIdleConnections()`，也可以为不同 IP 各建一个 `Transport` / 客户端，由调用方自己组池选择。
- 库不做多 IP 重试或自动回退：拨号失败直接返回错误，重试与切换策略由调用方决定。
- 目标 URL 仅支持 `http` / `https`。边缘 `/any/` 会拦截回环、内网和云元数据地址；ESA 的 `fetch` 还只支持域名不支持 IP 目标地址。
- 上游的重定向由边缘函数在服务端 `redirect: 'follow'` 跟随（ESA 单次执行最多 4 个子请求，每次重定向占 1 个）；如果边缘本身返回 3xx，Go 客户端会通过同一个 Transport 继续请求。
- 默认用 `https` 连边缘（`scheme=https`）；代理域名证书无效/环境不支持 TLS 时用 `?scheme=http` 或 `WithScheme("http")`；临时跳过校验可用 `WithTLSConfig(&tls.Config{InsecureSkipVerify: true})`。
- 到边缘这一跳不会自动加 `Accept-Encoding` 或自动解压（`DisableCompression = true`），请求/响应头保持透明；上游的编码处理由边缘函数负责。

## 测试

```bash
go test ./...
```

单测用 `httptest` 起假的边缘服务并把 IP 指向它，覆盖代理串解析、URL 改写与编码保留、Host/SNI、IPv4/IPv6 端点解析、单 IP 拨号与失败错误、自定义前缀、自定义 dialer/dial 函数、流式响应、客户端重定向和并发安全。