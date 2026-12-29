# 配置说明

[返回首页](../README.md) · [分季行为](behavior.md) · [API 与管理接口](api.md)

## 配置优先级

配置优先级为 **命令行参数 > 环境变量 > 默认值**。空环境变量视为未设置；命令行可显式传入空值，例如 `--cure-source=`。通过 `./bin/curetmdbanime --help` 或 `go run . --help` 查看参数。

## 全部配置项

| 环境变量 | 命令行参数 | 默认值 | 说明 |
|---|---|---|---|
| `MANAGEMENT_TOKEN` | `--management-token` | 空 | 管理令牌；设置后日志和上游检测接口要求 Bearer 鉴权，健康检查仍公开 |
| `HOST` | `--host` | `0.0.0.0` | 服务监听地址 |
| `PORT` | `--port` | `8632` | 服务监听端口 |
| `DEBUG` | `--debug` | `false` | 启用调试日志 |
| `TMDB_API_URL` | `--tmdb-api-url` | `https://api.themoviedb.org` | TMDB API 上游地址 |
| `CURE_SOURCE` | `--cure-source` | `https://raw.githubusercontent.com/wikrin/CureTMDb/main/tv.json` | CureTMDb 人工修正规则的 JSON 地址；显式传空时只读取本地规则 |
| `PROXY` | `--proxy` | 空 | 请求上游使用的 HTTP/HTTPS 代理 |
| `DATA_DIR` | `--data-dir` | `/opt/data` | 数据存储目录，需可写且每个进程独立使用 |
| `LOG_MAX_SIZE_MIB` | `--log-max-size-mib` | `10` | 单个日志文件上限（MiB），正整数 |
| `LOG_MAX_FILES` | `--log-max-files` | `5` | 日志文件总数上限（含当前文件），正整数 |
| `BANGUMI_API_URL` | `--bangumi-api-url` | `https://api.bgm.tv/` | Bangumi API 上游地址 |
| `BANGUMI_USE_PROXY` | `--bangumi-use-proxy` | `false` | Bangumi API 请求是否使用 `PROXY` |
| `REFERENCE_PRIORITY` | `--reference-priority` | `tvdb,bangumi` | TVDB、Bangumi 的启用及查询顺序，逗号分隔 |
| `TVDB_API_KEY` | `--tvdb-api-key` | 官方产物内置；源码构建为空 | TVDB API 密钥，可覆盖构建时内置密钥 |
| `TVDB_API_URL` | `--tvdb-api-url` | `https://api4.thetvdb.com/v4` | TVDB API 上游地址 |

配置定义见 [Settings](../internal/config/config.go)，日志的存储、轮转和查询见 [API 文档](api.md#日志存储)。

## 从源码运行与构建

需要 Go 1.24 或更高版本，工具链版本见 [go.mod](../go.mod)。以下命令均在仓库根目录运行。

```bash
go mod download

# 本地运行，使用当前目录下的可写数据目录
go run . --host=127.0.0.1 --data-dir=./data
```

也可以编译后运行：

```bash
go build -o bin/curetmdbanime .
./bin/curetmdbanime --host=127.0.0.1 --data-dir=./data
```

源码构建的版本默认为 `dev`，TVDB 密钥默认为空。官方构建通过链接参数注入版本和内置密钥，具体见[发布工作流](../.github/workflows/release.yml)。

`DATA_DIR` 保存 `curetmdb.json`、`boundaries/` 和 `logs/`。容器默认使用 `/opt/data`，本地运行可改为 `./data`。每个进程使用独立、可写的目录；升级时保留数据。

## 代理与自定义上游

设置 `PROXY` 后，TMDB、TVDB 和远程 CureTMDb 规则请求会使用该代理。Bangumi 默认直连，需设置 `BANGUMI_USE_PROXY=true` 才会使用同一代理。

```bash
PROXY=http://127.0.0.1:7890 BANGUMI_USE_PROXY=true \
  ./bin/curetmdbanime --data-dir=./data
```

Docker 中的代理地址须能从容器访问，容器内的 `127.0.0.1` 指向容器自身。自定义 TMDB、TVDB 或 Bangumi 上游时，分别设置对应的 `*_API_URL`。例如：

```bash
./bin/curetmdbanime --data-dir=./data \
  --bangumi-api-url=https://api.bgm.tv/ --bangumi-use-proxy
```

## 参照顺序与 TVDB 密钥

CureTMDb 人工规则始终优先。`REFERENCE_PRIORITY` 只控制 `tvdb` 和 `bangumi`：

| 设置 | 查询顺序 |
|---|---|
| `tvdb,bangumi` | CureTMDb → TVDB → Bangumi |
| `bangumi,tvdb` | CureTMDb → Bangumi → TVDB |
| `bangumi` | CureTMDb → Bangumi |
| `tvdb` | CureTMDb → TVDB |

空值会恢复默认顺序，不能用于禁用所有参照源。不接受重复项、未知来源或 `curetmdb`。完整的选源及补查条件见[分季行为](behavior.md#判断流程)。

官方 Release 二进制及 Docker 镜像在构建时注入 TVDB 密钥。源码构建默认没有密钥，未配置时跳过 TVDB 查询。运行时可通过环境变量或命令行覆盖：

```bash
TVDB_API_KEY=your-api-key REFERENCE_PRIORITY=tvdb,bangumi \
  ./bin/curetmdbanime --data-dir=./data
```

空环境变量视为未设置，不会清除内置密钥；需要显式禁用内置密钥时，使用 `--tvdb-api-key=`。

## 远程与离线人工规则

默认从 `CURE_SOURCE` 下载规则，每 2 小时刷新一次。新规则全部通过校验后才替换本地快照；刷新失败时保留已有可用规则。

使用本地规则时，将文件放到 `DATA_DIR/curetmdb.json`，并显式清空远程地址：

```bash
./bin/curetmdbanime --data-dir=./data --cure-source=
```

文件不存在或内容为 `{}` 表示没有人工规则，仍可使用已启用的其他参照源。整个 JSON 损坏会导致读取失败；读取已有文件时按剧解析，单条规则错误只影响对应剧集，其他有效规则仍可使用。

规则允许指定季号和 `include` 引用。`include.type` 支持 `tv` 与 `movie`；省略类型且仅提供 `tmdbid`、未指定季集号时按电影处理，其余按剧集处理。`count` 省略时默认为 1。引用、非连续季号和特别篇的处理见[人工规则与去重](behavior.md#人工规则与去重)，字段定义见[规则模型](../internal/model/entry.go)。
