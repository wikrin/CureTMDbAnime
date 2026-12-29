# CureTMDbAnime (TMDB Cure Proxy)

为 TMDB 提供番剧分季修正的代理服务。

## 功能特点

- **自动修正分季**：结合 CureTMDb 人工规则、TVDB、Bangumi 和播出信息整理季集结构。
- **直接接入**：将客户端的 TMDB API 地址指向本服务，即可获取修正后的番剧数据。
- **持久化与管理**：保留已确认的季首，提供健康检查、日志查询和上游连通性检测。

## 快速开始

创建 `docker-compose.yml`：

```yaml
services:
  curetmdbanime:
    image: celebsev/curetmdbanime:latest
    container_name: curetmdbanime
    ports:
      - "8632:8632"
    volumes:
      - ./data:/opt/data
    environment:
      TZ: Asia/Shanghai
      # 服务可被其他网络访问时，请设置独立的管理令牌
      # MANAGEMENT_TOKEN: replace-with-a-random-secret
      # 需要代理时取消注释，并改为容器可访问的地址
      # PROXY: http://proxy-host:7890
    restart: unless-stopped
```

在文件所在目录启动服务：

```bash
docker compose up -d
```

通过健康检查确认服务已启动：

```bash
curl -sS http://localhost:8632/management/health
```

服务启动后，将客户端的 TMDB API 地址设为 `http://服务器地址:8632`；若客户端要求带 API 版本的完整地址，填写 `http://服务器地址:8632/3`。

客户端需通过 `api_key` 查询参数传入自己的 TMDB 密钥；整剧、季和单集详情接口目前不支持仅使用 `Authorization: Bearer …` 的 TMDB 鉴权。凭据用途与兼容范围见 [API 文档](docs/api.md#tmdb-兼容接口)。

`./data` 保存规则、季首缓存和日志，升级容器时请保留。管理接口默认无需鉴权；公网或共享网络部署时，请设置 `MANAGEMENT_TOKEN`，并使用 HTTPS 和网络访问控制。健康检查始终公开。

从源码运行、编译及代理设置见[配置说明](docs/configuration.md)。

## 常用设置

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `PORT` | `8632` | 服务监听端口；Docker 部署通常只需调整端口映射 |
| `DATA_DIR` | `/opt/data` | 数据目录；Docker 部署请保留卷挂载 |
| `PROXY` | 空 | 请求上游使用的 HTTP/HTTPS 代理；Bangumi 需另行启用 |
| `MANAGEMENT_TOKEN` | 空 | 日志查询、实时流和上游检测的 Bearer 令牌 |
| `REFERENCE_PRIORITY` | `tvdb,bangumi` | TVDB、Bangumi 的启用及查询顺序；CureTMDb 始终优先 |

支持环境变量和命令行参数，优先级为 **命令行参数 > 环境变量 > 默认值**。空环境变量视为未设置，命令行可显式传空。全部选项及 TVDB 密钥设置见[配置说明](docs/configuration.md)。

## 分季如何修正

服务优先采用 CureTMDb 人工规则。未收录且符合条件的日本动画，按 `REFERENCE_PRIORITY` 查询 TVDB 和 Bangumi；参照源更新滞后时，结合已确认的季首和播出信息补齐后续季。

例如，TMDB 收录了 60 集，CureTMDb 只定义前两季各 24 集，而 TVDB 确认第三季从第 49 集开始：

| TMDB 原始结构 | 已有参照 | 修正后返回 |
|---|---|---|
| 1 季，共 60 集 | 24 + 24，第三季从第 49 集开始 | 24 + 24 + 12 |

只返回 TMDB 已收录的剧集，不会按参照源的预期集数补出尚未收录的集。普通未匹配请求转发到 TMDB，查询参数和响应扩展字段会保留。

分季结果有缓存。仅因参照资料暂不完整导致构建失败时，优先沿用有效的完整结果；没有可用结果则返回 `503` 和 `Retry-After: 60`，客户端可稍后重试。混合错误及其他情况的处理、缓存期限见[分季行为说明](docs/behavior.md)。

## 详细文档

| 文档 | 内容 |
|---|---|
| [配置说明](docs/configuration.md) | 全部配置项、源码运行与构建、代理、TVDB 密钥、离线规则 |
| [分季行为说明](docs/behavior.md) | 判断流程与示例、人工引用、去重、缓存、回退和并发限制 |
| [API 与管理接口](docs/api.md) | TMDB 兼容路径、映射快照、鉴权、历史日志、SSE 和排障 |
