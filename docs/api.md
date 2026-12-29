# API 与管理接口

[返回首页](../README.md) · [配置说明](configuration.md) · [分季行为](behavior.md)

## TMDB 兼容接口

将客户端的 TMDB API 地址指向本服务。以下接口可能返回修正后的季集数据：

| 方法与路径 | 说明 |
|---|---|
| `GET /3/tv/{tmdb_id}` | 整剧详情 |
| `GET /3/tv/{tmdb_id}/season/{season_number}` | 季详情，支持虚拟季 |
| `GET /3/tv/{tmdb_id}/season/{season_number}/episode/{episode_number}` | 单集详情 |

这三个接口通过查询参数 `api_key` 接收并转发客户端的 TMDB 凭据，不转发入站 `Authorization` 请求头，因此仅使用 TMDB Bearer 鉴权的客户端暂不支持这三个接口。服务本身不提供 TMDB 密钥。`TVDB_API_KEY` 用于查询 TVDB，`MANAGEMENT_TOKEN` 用于本地管理接口，均不能代替 TMDB 凭据。

查询参数会传给 TMDB 上游。整剧、普通季和单集详情保留响应扩展字段；虚拟季由映射重新组装，仅返回固定季字段和映射集列表，不保留来源季根级的额外字段，包括 `append_to_response=credits,images` 等追加结果。其他未匹配的普通请求透明代理到 TMDB 上游。

仅参照资料暂不完整且没有有效完整结果时，三个详情接口返回 `503` 和 `Retry-After: 60`；混合错误及其他情况的回退规则见[分季行为](behavior.md#失败时返回什么)。

`/management` 及其路径别名始终在本地处理，包括未知路径和错误方法，防止管理令牌发往上游。

## 映射快照

`GET /cache/mapping/{tmdb_id}` 只读取当前缓存快照，不触发构建或刷新。无映射时返回 `{}`，包括尚未构建以及确认无需修正的情况。该接口不属于管理鉴权范围。

响应按原始季号、集号索引，值为修正后的季号和集号。例如：

```json
{
  "1": {
    "13": {
      "season": 2,
      "episode": 1
    }
  }
}
```

上例表示原始 `S01E13` 对应修正后的 `S02E01`。

## 管理接口与鉴权

| 方法与路径 | 说明 |
|---|---|
| `GET /management/health` | 公开健康检查，返回版本、运行时长、鉴权要求和日志存储状态，不检测上游 |
| `GET /management/logs` | 查询持久化日志，支持分页、级别和关键词筛选 |
| `GET /management/logs/stream` | SSE 实时日志，支持筛选和断线续传 |
| `GET /management/upstreams` | 检测 TMDB、TVDB 和 Bangumi 的可达性、HTTP 状态及耗时 |

管理接口默认无需鉴权。设置 `MANAGEMENT_TOKEN` 或 `--management-token` 后，日志查询、实时流和上游检测要求 `Authorization: Bearer <token>`，令牌缺失或错误返回 `401`；健康检查仍公开。管理令牌不影响日志写入或普通代理 API。

```bash
# 令牌通过请求头传递，不放进 URL
curl -N -H "Authorization: Bearer $MANAGEMENT_TOKEN" \
  http://localhost:8632/management/logs/stream
```

以下日志示例按未启用鉴权编写；已设置令牌时，添加同样的请求头。日志可能包含私有信息，公网或共享网络部署应设置独立管理令牌、使用 HTTPS 并限制网络访问。

### 上游连通性检测

上游检测单项超时 5 秒，不提交上游账户凭据。返回 `401` / `403` 表示网络可达，但未验证业务或认证可用性。同一时间仅允许一次检测，重复请求返回 `429`。

## 历史日志查询

请求 `GET /management/logs`：

| 参数 | 说明 |
|---|---|
| `limit` | 单页条数，默认 200，范围 1–2,000 |
| `after` | 查询指定 ID 之后的日志；`after=0` 从最旧保留记录开始 |
| `before` | 查询指定 ID 之前的日志，必须为正整数，与 `after` 互斥 |
| `level` | 按 `debug/info/warn/error/fatal` 筛选，不区分大小写 |
| `keyword` | 正文子串筛选，不区分大小写，支持中文；与 `level` 同时生效 |

不带游标时返回最近一页。`items` 按 ID 升序排列，每条包含 `id/timestamp/level/message`。

- 查询更早记录：当 `has_older=true` 时，使用 `before=next_before` 继续。
- 正向读取：使用 `after=next_after` 继续，`has_more` 表示是否还有更新的匹配记录。应保存返回游标，而不是最后一条日志的 ID，因为筛选可能跳过记录。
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

翻页时保持筛选条件一致。无效参数返回 `400`，日志存储不可用返回 `503`；过旧的 `before` 返回空页并提示历史已淘汰。

## SSE 实时流

`GET /management/logs/stream` 支持与历史查询相同的 `level/keyword` 筛选，默认只推送新日志。传入 `after` 或 `Last-Event-ID` 可补发保留日志后继续实时推送，`after` 优先；不支持 `before`。

```bash
# 实时查看新日志，-N 禁用 curl 输出缓冲
curl -N -sS http://localhost:8632/management/logs/stream

# 从上次收到的事件 ID 续传
curl -N -sS -H 'Last-Event-ID: 42' \
  'http://localhost:8632/management/logs/stream?level=error&keyword=tmdb'
```

事件包括 `log`（日志）、`cursor`（游标更新）、`reset`（游标失效）和 `error`（补发失败）。客户端应保存 `log` 和 `cursor` 的事件 ID，用于断线续传。

每 15 秒发送心跳，最多同时 16 个连接，超限返回 `429`；慢消费者会被断开。使用反向代理时需关闭缓冲，并设置足够长的读超时。

## 日志存储

日志保存到 `DATA_DIR/logs/curetmdb.log`，按大小自动轮转，重启后仍可查询。默认每个文件最多 10 MiB，最多保留 5 个文件（含当前文件）；超限时删除旧日志，不按时间过期、不压缩。

```bash
# 调整日志保留大小和数量
DATA_DIR=./data LOG_MAX_SIZE_MIB=20 LOG_MAX_FILES=3 ./bin/curetmdbanime

# 跟踪当前日志，轮转后继续读取
tail -F ./data/logs/curetmdb.log
```

- 仅保存应用日志，调试日志由 `DEBUG` 控制，不额外捕获 Gin、panic 或标准库的控制台输出。
- 挂载目录需可写，同一数据目录仅支持一个进程写入。缩小保留限制可能在启动时删除既有日志。
- 初始化失败会终止启动；运行中存储故障会导致历史查询或补发失败，修复后需重启。未写入或已删除的日志无法补回，突然断电可能丢失未同步记录。
- 文件、查询和实时流会脱敏常见凭据，正文最多保留 4,096 字节；控制台输出不受此脱敏和截断保护。

## 常见排查

| 现象 | 检查方式 |
|---|---|
| 服务可启动，但请求上游失败 | 查看 `/management/upstreams` 的各来源结果，并核对[代理与上游配置](configuration.md#代理与自定义上游)；`401/403` 不代表网络故障 |
| Bangumi 剧集列表为空或缺少集序 | 属于[参照资料暂不完整](behavior.md#bangumi-资料不完整时)，检查后续来源是否可用，收到 `Retry-After` 时按提示稍后重试 |
| 映射查询返回 `{}` | 该接口只读快照；先查询整剧或季详情，再核对是否符合[自动参照条件](behavior.md#判断流程) |
| 历史日志返回 `503` 或无法补发 | 查看健康检查中的日志存储状态，检查数据目录权限和磁盘空间，修复后重启 |
| SSE 连接被断开 | 检查连接数、消费速度、反向代理缓冲与超时设置，并保存事件 ID 用于续传 |
