# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## 项目概述

`github.com/xywf221/edge-proxy`：Go 库（包名 `edgeproxy`），把普通 HTTP(S) 请求通过边缘函数反代的 `/any/<目标URL>` 路由发出，供其他 Go 项目复用。核心需求之一是**自定义边缘 IP 拨号**（优选 IP）：URL 的 Host 永远是代理域名，只有底层 dial 指向指定 IP，因此 Host 头、TLS SNI 和证书校验都自动正确。

无第三方依赖、无构建产物。生产代码是 `edgeproxy.go`，测试是 `edgeproxy_test.go`；`cmd/edge-proxy-server` 是基于本库的本地 HTTP 代理命令行工具。

## 常用命令

```bash
go test ./...
go vet ./...
gofmt -l .            # 应无输出

# 本地 HTTP 代理
go run ./cmd/edge-proxy-server -listen 127.0.0.1:8080 -proxy 'edge://proxy.esa.proce.top?scheme=http'
go build ./...
```

## 架构

- `New(raw string, opts ...Option) (*Transport, error)`：
  - 输入只接受 `edge://` 代理串（拒绝裸 host、`http(s)://`、`edge+http://`、`edgeone://` 等历史写法）。`parseProxySpec` 负责解析：
    - 到边缘默认 HTTPS，`scheme=http` 可切到 HTTP，`WithScheme` 可覆盖；
    - URL 主机是代理域名或边缘 IP；query `host=` 指定 Host/SNI 域名（URL 主机是 IP 时用），未给时用 URL 主机；
    - URL 主机与 Host 域名不同（典型是 IP + `?host=`）时作为首个 endpoint；URL 路径（用 `u.EscapedPath()` 保留编码）或 `prefix=` 作前缀（`normalizePrefix` 规范为 `/.../` 并拒绝空白/控制字符）；
    - query `ip=`（可重复/逗号分隔）追加 endpoint，按顺序回退；
    - 用 `url.ParseQuery` 严格校验参数：只允许 `host/ip/prefix/scheme`，未知参数、非 `ip` 的重复参数、空值、空 ip 项、非法 query 转义、fragment、userinfo、非法 host/port/IP 一律报错。
  - 依次应用 `Option`（可覆盖 scheme/port/prefix，追加 IP，替换 dialer/dial 函数）；最终 `hostHeader = joinHost(hostname, port)`，`base = url.URL{Scheme, Host: hostHeader}`。
  - 用 `newBaseTransport()`（Clone `http.DefaultTransport`，若它被替换成非 `*http.Transport` 则回退到内置默认值）建 `http.Transport`：`Proxy = nil`、`DialContext = t.dialContext`、`DialTLSContext = nil`、`DisableCompression = true`（TLS/SNI 交给 Transport 按 URL 主机名自动处理），按需设置 `ResponseHeaderTimeout` 和 `TLSClientConfig`。
- `Transport.RoundTrip(req)`：
  - 只接受 `http`/`https` 目标且必须带 Host；复制 `req.URL`，去掉 Fragment，小写 scheme；
  - 用字符串拼接 `t.base.String() + t.prefix + target.String()` 后 `url.Parse`（保留目标路径的 `%2F`、`%20`、`//` 等原始编码，不能先 decode 再拼）；
  - `req.Clone(ctx)` → 替换 `URL`、`Host = hostHeader`、清空 `RequestURI` → 交给内部 transport；
  - 错误包装后返回；成功后 `resp.Request = req`（让 cookie/重定向按目标 URL 工作）。
- `Transport.dialContext(ctx, network, addr)`：
  - 无 `endpoints` 时走 `dialOne` 正常拨号（默认 `net.Dialer` DNS，或 `WithDialContext` 注入的 dial 函数）；
  - 有 `endpoints` 时忽略 `addr` 的 host，按顺序对每个 endpoint 用 `ep.port`（缺省用 `addr` 的端口）调用 `dialOne`，首个成功即返回；全部失败用 `errors.Join` 汇总。
  - `http.Transport` 的连接池按 URL 主机（代理域名）缓存连接，所以一条连接会粘在拨通的 IP 上。
- 便捷函数：`NewClient`、`(*Transport).Client()`、`(*Transport).CloseIdleConnections()`。`Transport` 创建后只读，可并发 `RoundTrip`（内部 `http.Transport` 线程安全）；零值/`nil` Transport 的 `RoundTrip` 返回错误、`CloseIdleConnections` 是 no-op，不 panic。
- 设计边界：ESA `/any/` 是应用层 HTTP 反代，不是 TCP 隧道（无 CONNECT/SOCKS5），所以无法做成 `http.Transport.Dial`/`Proxy` 那种透明代理；接入层必须是 `RoundTripper`。

## cmd/edge-proxy-server

- `main.go`：flags `-listen`（默认 `127.0.0.1:8080`）、`-proxy`（默认 `edge://proxy.esa.proce.top`）、`-insecure`（跳过边缘 TLS 校验）、`-v`（请求日志）；用 `edgeproxy.New` 建 `RoundTripper`，`newProxyHandler` 包成 `http.Handler`；`signal.NotifyContext` 优雅关闭，`ReadHeaderTimeout` 10s，不设 Read/WriteTimeout 以支持流式。
- 只支持明文 HTTP 代理请求（绝对 URI 形式）；`CONNECT` 直接返回 501（边缘 `/any/` 是应用层反代不是 TCP 隧道，无法承载端到端 TLS 隧道）；origin-form 的 `/`、`/healthz` 返回本地提示/健康检查，其余 400。
- `forward`：克隆请求，清空 `RequestURI`/`TransferEncoding`/`Trailer`、`Close=false`，移除 hop-by-hop 头（`Connection` 列出的 token + `Proxy-Connection`、`Keep-Alive`、`Proxy-Authenticate`、`Proxy-Authorization`、`TE`、`Trailer`、`Transfer-Encoding`、`Upgrade`）；响应头同样过滤；响应体用 `io.Copy(flushWriter)` 流式写回并逐块 `http.ResponseController.Flush()`。
- 不要改成 `httputil.ReverseProxy` 或缓冲响应体；不要尝试把 CONNECT 原始字节透传给边缘（`/any/` 不支持）。客户端断开（`r.Context().Err() != nil`）时不要写 502。

## 关键不变量

- **Host/SNI 必须保持代理域名**：不要为了指定 IP 把 IP 塞进 `URL.Host`（那样 SNI/Host 头/证书校验都会变成 IP）。只允许在 `dialContext` 里改实际拨号地址。
- **目标 URL 拼接必须保留原始编码与查询串**：`target.String()` 直接拼在 base+prefix 后；不要用 `url.URL{Path: ...}` 重新构造（会把 `%2F`、`?` 等再次转义）。`TestTargetURLEncoding` 守住这些用例。
- **不要缓冲响应体**：库内不能对 `resp.Body` 调 `io.ReadAll` 之类；`TestResponseStreaming` 验证首块在 handler 仍阻塞时就能读到。
- `resp.Request = req` 不能删：重定向解析和 cookie jar 依赖目标 URL。
- `ProxyFromEnvironment` 不能生效：`tr.Proxy = nil` 必须保留，否则宿主的 `HTTP_PROXY` 环境变量会把连边缘的请求也劫持走。
- `DisableCompression = true` 必须保留：代理层不应自动添加 `Accept-Encoding` 或自行解压边缘响应，编码由边缘函数负责。
- `WithPort` 与代理串内端口（URL authority 或 `host=` 带端口）互斥；端口 1–65535 才会接受。
- `WithIPs` 多次调用是追加、按传入顺序拨号；不实现轮询/随机，优选 IP 应排在前面。
- 只在 `http`/`https` 目标之间支持，fragment 被丢弃；`ftp://` 等直接返回错误。
- 默认 `scheme` 是 `https`；代理域名证书无效或环境不支持 TLS 时用 `?scheme=http` 或 `WithScheme("http")`；HTTPS 的 SNI/证书校验仍用代理域名。测试里指向 HTTP `httptest` 假边缘的用例都要显式带 `scheme=http` 或 `WithScheme("http")`。
- 内部 helper（`splitHost`/`validatePort`）的错误不带 `edgeproxy:` 前缀，由上层包裹一次；不要重复加前缀。

## 测试方式

单测完全离线：`httptest.NewServer`（或 TLS server）当假边缘节点，`WithIPs("127.0.0.1:<port>")` 把拨号指到它，然后检查服务端收到的 `RequestURI`（即 `/any/<target>`）、`Host`、method/header/body，以及响应流、重定向、TLS SNI（`GetConfigForClient` 捕获）、请求不被修改、默认不自动压缩、零值 Transport、`http.DefaultTransport` 被替换时的回退等。需要真实环境验证时，用项目外的临时 `_test.go` 或小程序指向实际边缘 IP（如 `edgeproxy.New("edge://proxy.esa.proce.top?ip=163.181.78.165&scheme=http")` 请求 `https://ipv4.icanhazip.com/`），验证完删除，不提交依赖外网的测试。

## 相关项目

- `../esa-proxy`：ESA 边缘函数实现，`/any/<完整URL>` 路由与 `src/index.js`。
- `../opencode2api/internal/config/edge.go` 与 `internal/gateway/pool.go`：同类 `edgeRoundTripper` 的既有实现；本库不再兼容它的 `edge+http://IP/any?host=proxy...` 配置语法，统一用 `edge://...`。