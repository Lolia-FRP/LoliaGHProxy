# LoliaGHProxy

为 `gh.lolia.link` 提供 GitHub Release 下载和 REST API 代理。Go 1.24+，HTTP 服务基于 `net/http`，运行时只需要一个二进制、YAML 配置和本地目录，不依赖 Redis、数据库或独立缓存进程。

## 快速启动

在本项目目录执行：

```sh
go build -trimpath -o loliaghproxy .
cp config.example.yaml config.yaml
# 本地试用：修改 config.yaml 中的 server.listen 和 cache.directory
# 分别设为 127.0.0.1:8080 和 ./cache
# 下载前将需要放行的仓库添加到 github.whitelist
./loliaghproxy -config config.yaml
```

另开终端：

```sh
curl -i http://127.0.0.1:8080/healthz
curl -s http://127.0.0.1:8080/metrics
```

默认读取工作目录的 `config.yaml`。部署前确认缓存目录可写，并预留足够磁盘空间。收到 `SIGINT` 或 `SIGTERM` 时停止接收请求，给现有 HTTP 请求 30 秒完成，退出前取消剩余回源并处理临时文件。

## 请求示例

只接受 `GET` 和 `HEAD`。将下面的变量替换为仓库名、已发布标签和附件的实际文件名：

```sh
base=https://gh.lolia.link
repo=owner/repo
tag=v1.0.0
file=tool-linux-amd64.tar.gz

curl -fS "$base/ghapi/repos/$repo/releases/latest"
curl -I "$base/$repo/releases/latest/download/$file"
curl -fL -C - -o "$file" "$base/$repo/releases/download/$tag/$file"
```

| 路径 | 行为 |
| --- | --- |
| `/{owner}/{repo}/releases/download/{tag}/{filename}` | 下载指定版本；域名、协议和上游路径由服务端构造 |
| `/{owner}/{repo}/releases/latest/download/{filename}` | 查询 GitHub 的 `tag_name`，再走指定版本下载 |
| `/ghapi/*` | 代理到 `https://api.github.com/*`，保留查询、媒体类型和 API 版本 |
| `/` | 302 跳转至 `https://lolia.link`，可配置 |
| `/healthz` | 本地 HTTP 存活检查，不消耗 GitHub 配额 |
| `/metrics` | Prometheus 文本格式，建议只开放给监控网络 |

`github.whitelist` 默认为空。省略该项或设为 `[]` 时，所有 Release 下载和仓库 API 请求均返回 403。按 `owner/repo` 匹配，忽略大小写；`*` 不跨 `/`。API 中 `/repos/{owner}/{repo}/...` 同样检查白名单；不提供按数字 ID、旧版路径或任意搜索绕开仓库限制的入口。非仓库接口如 `/ghapi/rate_limit` 可用。标签和文件名各占一个路径段，不能包含路径分隔符、百分号或 `..` 路径段。所有响应允许跨域读取（`Access-Control-Allow-Origin: *`）。

## 配置与缓存

完整配置见 [config.example.yaml](config.example.yaml)。时间使用 Go duration，例如 `60s`、`10m`、`720h`；容量接受整数字节或带单位的整数，`KB`、`MB`、`GB`、`TB` 均按 1024 进制计算，也支持 `KiB` 等写法。修改后重启服务。

| 配置项 | 默认值 | 作用 |
| --- | --- | --- |
| `cache.enabled` | `true` | 关闭后直接回源，不读写文件或内存缓存 |
| `cache.directory` | `/var/cache/loliaghproxy` | 实例独占的本地目录，不要让多个进程共用 |
| `cache.max_size` / `max_file_size` | `50GB` / `5GB` | 文件总预算和单文件上限；超限直接转发 |
| `cache.release_ttl` | `720h` | 指定版本文件保留 30 天 |
| `cache.latest_ttl` / `api_ttl` | `60s` / `60s` | 标签解析与 API 响应独立过期，不会把 latest 固定 30 天 |
| `cache.memory_size` | `64MB` | API 及标签共用内存 LRU；单个 API 响应超过 4 MiB 或内存预算时流式转发 |
| `cache.cleanup_interval` | `10m` | 清理超出可回退窗口的条目 |
| `cache.stale_if_error` | `24h` | 到期后网络错误、429、5xx 可返回旧内容；`0s` 禁用，不覆盖 403、404 |
| `upstream.socks5_proxy` | `""` | 留空直连；填写 `socks5://主机:端口` 或 `socks5://用户名:密码@主机:端口` |
| `upstream.max_concurrent` | `16` | 同时占用回源连接的请求数上限，包括读取响应体的时间 |
| `upstream.connect_timeout` / `response_header_timeout` / `idle_timeout` | `10s` / `30s` / `90s` | 连接及 TLS 握手、等待响应头、连接空闲及单次读取等待超时 |

- 同一仓库、标签和文件名对应一个缓存键；仓库名忽略大小写，标签、文件名区分大小写。Latest 和固定版本共享文件，API 不使用磁盘。
- 完整下载只启动一个写入者。读者分别读取已写入的文件区间，不需要等全部下载完成。任一读者断开不会取消其他读者的回源。支持 `ETag`、`Last-Modified`、`If-Range`、`Content-Disposition` 及条件请求。冷 `HEAD` 只请求响应头；冷 `Range` 透传到 GitHub，206 不当作完整对象存储。
- 只发布长度已知、读取成功且与声明长度一致的完整 200 文件。使用同目录临时文件和原子重命名，持久化元数据；重启恢复有效文件，清除残留和不完整对象。无可靠长度、带鉴权、受限缓存策略、错误或部分响应不写入文件缓存。容量不足按 LRU 淘汰；预算不含文件系统开销及已淘汰但读者尚未关闭的文件，建议保留余量。
- `X-Cache`：`MISS` 首次填充或跟读，`HIT` 命中，`STALE` 回源失败使用过期条目，`BYPASS` 不缓存。`Age` 单位为秒；`Cache-Control` 限制下游有效期，过期回退要求重新验证。若开始下发后源站断流，客户端会收到短读，不能把新旧版本拼接；可用 `curl -C -` 配合固定版本继续下载。

### SOCKS5 出站

在已有 `upstream` 下设置 `socks5_proxy: "socks5://127.0.0.1:1080"` 并重启。启用后，GitHub API、公开性检查、Release 下载及所有重定向均经同一代理。仅本机解析 GitHub 域名，过滤非公网目标后向代理发送 IP，TLS 仍校验原域名。连接超时包括 DNS、代理连接和 SOCKS5 协商。代理失败不会回退直连；无可用过期缓存时返回 502。

代理支持用户名、密码认证，特殊字符需 URL 编码（例如 `@` 写成 `%40`）。SOCKS5 认证本身不加密，应使用可信网络并限制 `config.yaml` 读权限。容器内的 `127.0.0.1` 指容器自身；使用同网络的代理服务名，或 Docker Desktop 的 `host.docker.internal` 连接宿主机代理。

## 安全边界

可选环境变量 `GITHUB_TOKEN`（由 `github.token_env` 指定，空字符串禁用）。使用最小权限、只读且无私有仓库访问权的 Token。解析 latest 前先匿名确认白名单仓库公开，仅在确认后向其 Release 元数据接口发送服务端 Token；无法确认则匿名查询。不把服务端凭据注入 `/ghapi`、文件下载或重定向；不缓存完整鉴权元数据。私有仓库不是此服务的分发目标。

`github.token_env` 填变量名，不是令牌本身。直接运行时先在启动环境设置 `GITHUB_TOKEN`；Docker Compose 可将 `GITHUB_TOKEN=你的令牌` 写入项目目录的 `.env`（权限 `0600`）后运行 `docker compose up -d`；systemd 使用下文的 `/etc/loliaghproxy/env`。更换令牌后重新创建容器或重启进程。

用户的 `Authorization` 只随首次 GitHub 请求发送，携带凭据绕过共享缓存。仅允许 HTTPS 和明确列出的 GitHub、附件存储域名；每跳校验目标，移除 `Authorization` 和 `Referer`，连接时拒绝内网、回环及链路本地地址。不记录请求 URL、签名参数和 Token，不将临时签名 URL 用作缓存键。不要在前置代理中开启包含查询串或凭据的日志。发布目录应由服务用户独占，域名与其他携带敏感 Cookie 的应用隔离。

## 部署

### Docker Compose

`main` 分支通过测试后，GitHub Actions 将 Linux amd64、arm64 镜像发布到 `ghcr.io/lolia-frp/loliaghproxy`，标签为 `latest` 和 `sha-<完整提交 SHA>`。若镜像为私有包，请先用有读取权限的账号登录 `ghcr.io`。镜像拉取凭据与服务运行时的 `GITHUB_TOKEN` 无关。

```sh
cp config.example.yaml config.yaml
# 配置 github.whitelist，容器内保持 0.0.0.0:8080
docker compose pull
docker compose up -d --no-build
docker compose logs -f
```

如需从源码本地构建而不拉取预构建镜像，运行 `docker compose up -d --build --pull never`。

[Dockerfile](Dockerfile) 使用多阶段构建，容器以非 root 用户运行。[docker-compose.yaml](docker-compose.yaml) 仅在宿主机 `127.0.0.1:8080` 发布端口，挂载 `./config.yaml` 和持久化缓存卷。使用自己的绑定目录时确保 UID/GID 10001 可写，配置文件可读。

### systemd

以下命令用于 Linux 首次安装。在目标机上编译或使用同架构构建产物。配合反向代理时把 `server.listen` 改为 `127.0.0.1:8080`。

```sh
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin loliaghproxy
sudo install -m 0755 loliaghproxy /usr/local/bin/loliaghproxy
sudo install -d -m 0755 /etc/loliaghproxy
sudo install -o root -g loliaghproxy -m 0640 config.example.yaml /etc/loliaghproxy/config.yaml
sudoedit /etc/loliaghproxy/config.yaml
sudo install -m 0644 deploy/loliaghproxy.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now loliaghproxy
sudo journalctl -u loliaghproxy -f
```

服务单元自动创建 `/var/cache/loliaghproxy`。可选 `/etc/loliaghproxy/env` 用 `GITHUB_TOKEN=...` 的格式，属主 `root:root`，权限 `0600`。修改缓存路径时同步调整服务单元的可写范围与权限。

## 监控与验证

指标统一以 `loliaghproxy_` 开头。`requests_total` 为总请求；`cache_requests_total{status}` 为四类缓存状态；`upstream_requests_total` 按 HTTP 跳数计，`upstream_errors_total` 统计上游 HTTP 错误及传输错误。`upstream_bytes_total`、`downstream_bytes_total` 为响应体字节数，`active_downloads` 为活跃下载请求，`disk_cache_bytes` 和 `disk_cache_files` 为已完成文件占用与数量。`request_duration_seconds` 为请求耗时直方图。

近 5 分钟命中率（排除不参与缓存的请求）：

```promql
sum(rate(loliaghproxy_cache_requests_total{status="HIT"}[5m]))
/ sum(rate(loliaghproxy_cache_requests_total{status=~"HIT|MISS|STALE"}[5m]))
```

```sh
go test -race ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/loliaghproxy-linux-amd64 .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o dist/loliaghproxy-linux-arm64 .
```

测试通过 `httptest` 模拟 GitHub、签名重定向及源站断流，不需要真实 Token。GitHub Actions 在项目作为仓库根目录时自动测试并构建 Linux amd64、arm64。`internal/config` 负责配置解析，`internal/disk` 负责磁盘事务与恢复，`internal/proxy` 负责路由、回源、合并下载、内存缓存和指标。

## 开源协议

Copyright 2026 LoliaGHProxy Contributors

本项目采用 [Apache License 2.0](LICENSE) 许可。
