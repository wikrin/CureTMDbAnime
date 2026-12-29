# CureTMDbAnime (TMDB Cure Proxy)

为 TMDB 提供番剧分季修正的代理服务。它会结合人工规则、TVDB、Bangumi 和播出信息整理季集结构，并兼容使用 TMDB API 的客户端。

## 功能特点

- **自动修正分季**：结合人工规则、TVDB、Bangumi 和播出信息整理季集结构，补齐可确认的后续季度。
- **直接接入**：作为 TMDB API 代理使用；需要修正的番剧返回整理后的数据，其他请求正常转发。
- **简单部署**：提供 Docker Compose 示例，也支持从源码运行。

## 快速开始

<details>
<summary>从源码运行</summary>

### 本地运行

1.  **环境要求**
    - Go 1.24+

2.  **安装依赖**
    ```bash
    go mod download
    ```

3.  **运行服务**
    ```bash
    # 直接运行
    go run main.go

    # 或者编译后运行
    go build -o curetmdbanime .
    ./curetmdbanime
    ```

</details>

### Docker Compose 部署

可以使用 Docker Compose 快速启动服务。管理接口默认不鉴权；如服务可被其他网络访问，请设置 `MANAGEMENT_TOKEN`。

1.  **创建 `docker-compose.yml` 文件**

    ```yaml
    services:
      curetmdbanime:
          image: celebsev/curetmdbanime:latest
          container_name: curetmdbanime
          network_mode: bridge
          ports:
             - "8632:8632"
          volumes:
            - ./data:/opt/data # 持久化
          environment:
             - TZ=Asia/Shanghai
             # 可选：管理接口 Bearer 令牌
             # - MANAGEMENT_TOKEN=replace-with-a-random-secret
             # 如果需要配置上游或代理，可以在此处添加环境变量
             # - PROXY=http://host.docker.internal:7890
          restart: unless-stopped
    ```

2.  **启动服务**

    ```bash
    docker-compose up -d
    ```

启动后，将 MoviePilot 或其他客户端的 TMDB API 地址指向服务地址，例如 `http://服务器地址:8632`。

## 常用设置

| 设置 | 默认值 | 说明 |
|---|---|---|
| `PORT` | `8632` | 服务端口；Docker 部署时通常无需修改 |
| `MANAGEMENT_TOKEN` | 未设置 | 管理接口令牌；对外提供服务时建议设置 |
| `DATA_DIR` | `/opt/data` | 数据目录；Docker 部署时请保留卷挂载以持久化数据 |
| `REFERENCE_PRIORITY` | `tvdb,bangumi` | CureTMDb 未覆盖时查询其他分季依据的顺序 |

<details>
<summary>查看全部配置项和命令行参数</summary>

## 配置说明

项目支持环境变量和命令行参数配置，优先级为：命令行参数 > 环境变量 > 默认值。空环境变量视为未设置，命令行支持显式传入空值。使用 `--help` 查看完整说明。

| 环境变量 | 命令行参数 | 默认值 | 说明 |
|--------|------------|--------|------|
| `MANAGEMENT_TOKEN` | `--management-token` | 空 | 可选管理令牌，设置后日志和上游检测接口要求 Bearer 鉴权 |
| `HOST` | `--host` | `0.0.0.0` | 服务监听地址 |
| `PORT` | `--port` | `8632` | 服务监听端口 |
| `DEBUG` | `--debug` | `false` | 启用调试日志 |
| `TMDB_API_URL` | `--tmdb-api-url` | `https://api.themoviedb.org` | TMDB API 上游地址 |
| `CURE_SOURCE` | `--cure-source` | `https://raw.githubusercontent.com/wikrin/CureTMDb/main/tv.json` | 修正规则的源数据 URL (JSON) |
| `PROXY` | `--proxy` | 空 | 可选：请求上游时使用的 HTTP/HTTPS 代理 |
| `DATA_DIR` | `--data-dir` | `/opt/data` | 数据存储目录，日志位于 `logs/` 子目录 |
| `LOG_MAX_SIZE_MIB` | `--log-max-size-mib` | `10` | 单个日志文件上限（MiB），正整数 |
| `LOG_MAX_FILES` | `--log-max-files` | `5` | 日志文件总数上限（含当前文件），正整数 |
| `BANGUMI_API_URL` | `--bangumi-api-url` | `https://api.bgm.tv/` | Bangumi API 上游地址 |
| `BANGUMI_USE_PROXY` | `--bangumi-use-proxy` | `false` | Bangumi API 请求是否使用 `PROXY` |
| `REFERENCE_PRIORITY` | `--reference-priority` | `tvdb,bangumi` | 分季参照源优先级，逗号分隔 |
| `TVDB_API_KEY` | `--tvdb-api-key` | 官方产物内置；源码构建为空 | TVDB API 密钥，可覆盖构建时内置密钥 |
| `TVDB_API_URL` | `--tvdb-api-url` | `https://api4.thetvdb.com/v4` | TVDB API 上游地址 |

示例：

```bash
BANGUMI_API_URL=https://api.bgm.tv/ BANGUMI_USE_PROXY=true ./curetmdbanime

./curetmdbanime --bangumi-api-url=https://api.bgm.tv/ --bangumi-use-proxy

# 使用 TVDB 优先
REFERENCE_PRIORITY=tvdb,bangumi TVDB_API_KEY=your-api-key ./curetmdbanime
```

`REFERENCE_PRIORITY` 只控制 `bangumi` 和 `tvdb` 的启用及顺序。CureTMDb 始终优先。

</details>

## 分季行为与缓存

服务优先采用 CureTMDb 规则。未收录的日本动画可按配置顺序查询 TVDB 和 Bangumi。参照源更新滞后时，可以一次补齐多个后续季，只返回 TMDB 已收录的剧集。

<details>
<summary>查看完整分季判断流程</summary>

```mermaid
flowchart TD
    A[获取 TMDB 剧集详情] --> B{CureTMDb 有规则?}
    B -->|是| C[使用 CureTMDb 主参照]
    B -->|否| D[按优先级查询 TVDB 或 Bangumi]
    D --> E{获得有效参照?}
    E -->|否| F[保留 TMDB 原始结构]
    E -->|是| G{需要分季修正?}
    C --> G
    G -->|否| F
    G -->|是| H[获取 TMDB 季详情]
    H --> I[跨季去重及播出日期排序]
    I --> J[处理显式引用并按参照分配剧集]
    J --> K{存在溢出集数?}
    K -->|否| Z[完成分季]
    K -->|是| L[分析播出周期及候选断点]
    L --> M[读取已确认的历史季首]
    M --> N{历史记录有效且覆盖充分?}
    N -->|是| O[复用历史季首]
    N -->|否| P[检查其他参照源缓存]
    P --> Q{满足补查条件?}
    Q -->|是| R[按优先级补查 TVDB 或 Bangumi]
    Q -->|否| S[对齐已有参照边界]
    R --> S
    S --> T[合并已确认的季首]
    O --> U[检查仍未覆盖的剧集]
    T --> U
    U --> V{存在原始新季边界?}
    V -->|是| W[保留原始季首]
    V -->|否| X{长休播及历史规律支持?}
    X -->|是| Y[推断新季]
    X -->|否| AA[追加到当前季]
    W --> Z
    Y --> Z
    AA --> Z
```

</details>

| TMDB 集数 | 主参照 | 补充依据 | 返回各季集数 |
|---|---|---|---|
| 10 | TVDB 8 | 连续周更，无新季依据 | 10 |
| 26 | CureTMDb 12 | 第 15 集与第二季首播日期吻合 | 14 + 12 |
| 60 | CureTMDb 24 + 24 | TVDB 第三季从第 49 集开始，预期 24 集 | 24 + 24 + 12 |
| 96 | CureTMDb 24 + 24 | 后续季从第 49、61、73 集开始 | 24 + 24 + 12 + 12 + 24 |

**何时补查？** 缓存未覆盖的正片中出现长休播、原始新季或至少 6 集时，按 `REFERENCE_PRIORITY` 补查其他已启用的来源。

<details>
<summary>季首判断、显式引用和去重规则</summary>

- **人工规则**允许季号不连续。`include` 指定的特殊篇、电影和跨剧引用优先占位，即使集数一致也生效。本剧已引用的集不会重复分配。跨剧引用作为季首时沿用剧级海报，首播日期留空。新增季从最大季号加一开始编号。
- **外部参照**按正片累计集数和首播日期对齐 TVDB，按原名、日期范围和明确季号匹配 Bangumi。首播日期允许相差一天。有歧义时不单凭日期拆季。后半、Part 2 等标记表示同季续播。
- **播出间隔**同时超过 28 天和正间隔中位数的 4 倍时视为长休播。CureTMDb 未覆盖的剧集若日期完整、播出规律、间隔至少 180 天，且有相似的历史季间休播或季终标记支持，可额外推断一次分季。制作延期导致误判时可用人工规则纠正。
- **跨季去重**按有效播出日期配对。同日连播按各季当天的原始集序逐一匹配，保留未配对的集。重复集沿用最早的季号、集号和 ID，合并更完整的信息。无效或缺失日期的集不参与去重，排序时放在最后。

</details>

### 缓存

分季结果会缓存；刷新失败时可继续使用最近一次完整映射。

<details>
<summary>查看缓存有效期和回退规则</summary>

### 缓存与回退

| 缓存内容 | 有效期 | 刷新失败时 |
|---|---|---|
| 分季结果，包括已检查后保持原样的剧集 | 5 小时 | 不缓存失败或不完整的结果，后续请求可重试 |
| 最近一次完整映射 | 自构建成功起 10 小时 | 继续使用有效快照，失败不续期 |
| 外部确认的季首 | 7 天 | 重启后仍可复用，补查失败不续期 |

季首保存在 `DATA_DIR/boundaries/<TMDB ID>.json`，写入失败时仅保留在内存中。补查只确认部分季度时，继续使用未过期且不冲突的历史季首，沿用各自原有的到期时间。明确标为同季续播的位置会从历史记录中移除。人工规则、参照顺序或原始首集身份变化时会重新判断。

服务每次启动时清理一次已全部过期的季首缓存文件。只要文件中仍有有效季首，就会保留该文件。

<details>
<summary>并发请求与上游失败处理</summary>

同一 TMDB ID 的并发请求共享一次构建，使用首个请求的查询参数，超时 30 秒。缓存不区分语言。各调用方可独立取消等待。

主参照查询或必要的原始季详情不完整时，服务会放弃本次构建。没有可用映射时，整剧详情可沿用 TMDB 数据。首次构建因本地配额繁忙而中止时，季详情也可回退到原始季。虚拟季缺少必要的来源数据或映射单集时返回错误，避免混入同编号的原始季。映射查询接口只读取快照，不触发构建。

前一来源已返回参照资料不完整时，即使后续来源因配额繁忙、排队超时或冷却期而中止，也会保留此前的资料不足错误；没有有效的完整修正映射时，整剧、季和单集详情均返回构建错误，不回退到原始编号，也不附带仅适用于纯资料不足错误的重试头。

</details>

</details>

<details>
<summary>查看 Bangumi、缓存与上游请求细节</summary>

### Bangumi 集数来源

Bangumi 季详情优先取正数 `eps`，其次取正数 `total_episodes`，两者都不可用时按 12 集估算。同季条目的集数相加，任一条目使用估算值时整季标为估算。该标记仅供内部记录。

### 上游请求限制

分季元数据构建的额外 HTTP 请求按来源限制并发：TMDB 默认最多 4 个、TVDB 最多 2 个、Bangumi 最多 2 个；每个来源的等待队列长度等于其并发上限，排队最多等待 2 秒。共享构建使用独立的 30 秒超时；各调用方可取消自己的等待，不会取消其他调用方共享的构建。限制在实际出站请求处生效，缓存命中不占用名额；来源由客户端显式指定，因此自定义地址或多个来源共用同一主机也能独立限流。原始 TV 详情、普通详情和透明代理请求不加入此限制。

这些是**单进程内的并发限制，不是 QPS 配额**；多个进程或副本各自计数，不能替代上游服务的速率限制。等待队列满、排队超时或来源处于冷却期时，本次元数据构建会中止来源回退，避免继续增加出站流量。元数据请求收到带有效 `Retry-After` 的 HTTP 429 时，该来源在进程内共享冷却期（支持秒数和 HTTP 日期，最多 30 秒），冷却期间新的元数据请求直接返回繁忙错误，不自动重试；普通详情和透明代理请求不受冷却影响。

源码不包含 TVDB API 密钥。官方 Release 二进制及 Docker 镜像在构建时注入密钥，运行时仍可通过 `TVDB_API_KEY` 或 `--tvdb-api-key` 覆盖。源码构建默认没有密钥，未配置时跳过 TVDB 查询，其他功能不受影响。空环境变量视为未设置；可通过 `--tvdb-api-key=` 显式禁用内置密钥。

</details>

## API 接口

服务兼容 TMDB API。将客户端地址指向本服务后，普通请求会转发到 TMDB，支持的番剧请求会返回修正后的分季信息。

<details>
<summary>查看具体 API 路径</summary>

服务处理以下路径：

- `GET /3/tv/{tmdb_id}`: 获取剧集详情（可能返回修正后的数据）。
- `GET /3/tv/{tmdb_id}/season/{season_number}`: 获取季度详情（支持虚拟季度）。
- `GET /3/tv/{tmdb_id}/season/{season_number}/episode/{episode_number}`: 获取单集详情。

其他未注册的普通 API 请求直接代理到 TMDB 上游。`/management` 路径仅在本地处理，不会将管理令牌转发给上游。

</details>

管理接口默认无需鉴权。公网或共享网络部署时，建议设置 `MANAGEMENT_TOKEN`，并通过 HTTPS 和网络访问控制保护日志及管理操作。

<details>
<summary>查看管理接口、日志与鉴权细节</summary>

### 管理接口

| 接口 | 说明 |
|------|------|
| `GET /management/health` | 公开健康检查，返回版本、运行时长、鉴权要求和日志存储状态，不检测上游 |
| `GET /management/logs` | 查询持久化日志，支持分页、级别和关键词筛选 |
| `GET /management/logs/stream` | SSE 实时日志，支持筛选和断线续传 |
| `GET /management/upstreams` | 检测 TMDB、TVDB 和 Bangumi 的可达性、HTTP 状态及耗时 |

上游检测单项超时 5 秒，不提交上游账户凭据；401/403 不代表网络故障。同一时间仅允许一次检测，重复请求返回 429。

#### 历史日志查询

| 参数 | 说明 |
|------|------|
| `limit` | 单页条数，默认 200，范围 1–2,000 |
| `after` | 查询指定 ID 之后的日志；`after=0` 从最旧保留记录开始 |
| `before` | 查询指定 ID 之前的日志，必须为正整数，与 `after` 互斥 |
| `level` | 按 `debug/info/warn/error/fatal` 筛选，不区分大小写 |
| `keyword` | 按正文子串筛选，不区分大小写，支持中文；与 `level` 同时生效 |

不带游标时返回最近一页。`items` 按 ID 升序排列，每条包含 `id/timestamp/level/message`。

- 查询更早记录：当 `has_older=true` 时，使用 `before=next_before` 继续翻页。
- 正向读取：使用 `after=next_after` 继续，`has_more` 表示是否还有更新的匹配记录。**应保存返回游标，而不是最后一条日志的 ID**，因为筛选可能跳过记录。
- `retention` 表示日志保留范围；`gap/reset` 提示历史已淘汰或游标超出范围，已删除日志无法恢复。

```bash
# 最近 200 条日志
curl -sS http://localhost:8632/management/logs

# 查询更早的日志，901 替换为上一页的 next_before
curl -sS 'http://localhost:8632/management/logs?before=901&limit=200'

# 从最旧保留记录开始，筛选包含“番剧”的错误
curl -sS --get http://localhost:8632/management/logs \
  --data-urlencode 'after=0' \
  --data-urlencode 'level=error' --data-urlencode 'keyword=番剧'
```

翻页时保持筛选条件一致。无效参数返回 400，日志存储不可用返回 503；过旧的 `before` 返回空页并提示历史已淘汰。

#### SSE 实时流

支持与历史查询相同的 `level/keyword` 筛选，默认只推送新日志。传入 `after` 或 `Last-Event-ID` 可补发保留日志后继续实时推送，`after` 优先；不支持 `before`。

```bash
# 实时查看新日志，-N 禁用 curl 输出缓冲
curl -N -sS http://localhost:8632/management/logs/stream

# 从上次收到的事件 ID 续传
curl -N -sS -H 'Last-Event-ID: 42' \
  'http://localhost:8632/management/logs/stream?level=error&keyword=tmdb'
```

事件包括 `log`（日志）、`cursor`（游标更新）、`reset`（游标失效）和 `error`（补发失败）。客户端应保存 `log` 和 `cursor` 的事件 ID，用于断线续传。

每 15 秒发送心跳，最多同时 16 个连接，超限返回 429；慢消费者会被断开。使用反向代理时需关闭缓冲，并设置足够长的读超时。

#### 日志存储

日志保存到 `DATA_DIR/logs/curetmdb.log`，按大小自动轮转，重启后仍可查询。默认每个文件最多 10 MiB，最多保留 5 个文件（含当前文件）；超限时删除旧日志，不按时间过期、不压缩。

```bash
# 调整日志保留大小和数量
DATA_DIR=./data LOG_MAX_SIZE_MIB=20 LOG_MAX_FILES=3 ./curetmdbanime

# 跟踪当前日志，轮转后继续读取
tail -F ./data/logs/curetmdb.log
```

- 仅保存应用日志，调试日志由 `DEBUG` 控制，不额外捕获 Gin、panic 或标准库的控制台输出。
- 挂载目录需可写，同一数据目录仅支持一个进程写入。缩小保留限制可能在启动时删除既有日志。
- 初始化失败会终止启动；运行中存储故障会导致历史查询或补发失败，修复后需重启。未写入或已删除的日志无法补回，突然断电可能丢失未同步记录。
- 文件、查询和实时流会脱敏常见凭据，正文最多保留 4,096 字节；**控制台输出不受此脱敏和截断保护**。

#### 可选管理鉴权

`MANAGEMENT_TOKEN`（或 `--management-token`）可选，不影响日志写入或普通代理 API：

- 未设置：管理接口无需鉴权。
- 已设置：日志查询、实时流和上游检测要求 `Authorization: Bearer <token>`，缺失或错误返回 401；健康检查仍公开。

```bash
# 令牌通过请求头传递，不放进 URL
curl -N -H "Authorization: Bearer $MANAGEMENT_TOKEN" \
  http://localhost:8632/management/logs/stream
```

日志可能包含私有信息，脱敏不能替代访问控制。公网部署建议设置独立管理令牌、使用 HTTPS 并限制网络访问。

</details>
