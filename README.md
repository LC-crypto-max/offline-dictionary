# Offline Dictionary

[![Go 1.22+](https://img.shields.io/badge/Go-1.22%2B-007d9c?logo=go&logoColor=white)](go.mod)
[![License MIT](https://img.shields.io/badge/License-MIT-287745)](LICENSE)

**离线中英词典服务** · A self-hosted Chinese–English dictionary API written in Go.

把本地词表编译成可部署的索引，通过 HTTP 查询中文词语、专业术语和固定表达的英文译法。服务只使用 Go 标准库，运行时无需外部数据库或在线翻译服务。

[快速开始](#快速开始) · [HTTP API](#http-api) · [词库与索引](#词库与索引) · [工作原理](#工作原理) · [部署](#部署) · [参与贡献](#参与贡献) · [许可](#许可)

| 使用场景 | 对应能力 |
| --- | --- |
| 在内网应用中查词 | 默认返回首选释义，也可获取多个候选 |
| 维护团队术语表 | 合并多份词表，通过 API 补充译法，重启后重放增量日志 |
| 在离线设备上部署 | 在开发机编译索引，目标机只需可执行文件、索引和可写的增量目录 |

> **匹配范围**　服务去除输入首尾的空白后，优先按完整词头精确查找。当完整词头未命中且输入为多字短语或句子时，会基于内存中已加载的词库自动执行零依赖 DAG + 动态规划切词，并逐词拼接大致英文译文（支持中英混排与标点映射；不做语序重排或复杂语法润色，整句均未命中词条时仍返回 `404`）。

## 快速开始

准备 Go 1.22 或更高版本。仓库不附带第三方词库，下面用两条示例数据完成第一次查询。请在新克隆的仓库中执行，以免覆盖同名示例文件。

```sh
git clone https://github.com/LC-crypto-max/offline-dictionary.git
cd offline-dictionary
```

### 1. 构建并启动

**Linux / macOS**

```sh
mkdir -p data
printf '%s\n' 'word,translation' '车站,station' '请稍等,Please hold on.' > data/demo.csv
go build -trimpath -o offline-dictionary ./cmd/offline-dictionary
./offline-dictionary serve -dict data/demo.csv -custom-dict data/demo-changes.jsonl
```

**Windows PowerShell**

```powershell
New-Item -ItemType Directory -Force -Path data | Out-Null
'word,translation', '车站,station', '请稍等,Please hold on.' | Set-Content -Encoding utf8 data/demo.csv
go build -trimpath -o offline-dictionary.exe ./cmd/offline-dictionary
.\offline-dictionary.exe serve -dict data/demo.csv -custom-dict data/demo-changes.jsonl
```

### 2. 查询一个词

保持服务运行，在另一个终端使用 curl 或 PowerShell 发起请求。

```sh
curl -G --data-urlencode "word=车站" http://127.0.0.1:8080/api/v1/lookup
```

```powershell
$word = [uri]::EscapeDataString('车站')
(Invoke-WebRequest -UseBasicParsing "http://127.0.0.1:8080/api/v1/lookup?word=$word").Content
```

两种方式都应得到以下响应。

```json
{"word":"车站","best":"station","translations":["station"]}
```

将 `word` 换成 `请稍等` 就能查询固定表达。按 `Ctrl+C` 停止服务。

## HTTP API

默认地址为 `http://127.0.0.1:8080`。以下示例沿用快速开始的词表，使用 Bash 和 curl。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| `GET` | `/api/v1/lookup` | 查询完整词头（支持 `?limit=N`、`ETag`/`304` 缓存与整句切词兜底） |
| `POST` | `/api/v1/lookup` | 新建词头或为已有词头置顶补充释义 |
| `DELETE` | `/api/v1/lookup` | 撤销指定词头的运行期自定义覆盖（恢复基线或移除新词） |
| `POST` | `/api/v1/lookup/batch` | 单次请求批量查询最多 100 个词头或句子 |
| `GET` | `/api/v1/suggest` | 基于有序词头二分查找的 $O(\log N)$ 前缀补全建议 |
| `POST` | `/api/v1/admin/reload` | 零停机热重载词库（需配置 `WRITE_TOKEN` 并鉴权） |
| `GET` | `/healthz` | 查看服务状态、词库统计、重载次数与运行时长 |
| `GET` | `/metrics` | 输出 Prometheus 文本格式运行指标 |

### 补充译法

```sh
curl -i http://127.0.0.1:8080/api/v1/lookup \
  -H 'Content-Type: application/json' \
  -d '{"word":"车站","translations":["railway station"]}'
```

首次向示例中的“车站”添加这条释义会返回 `200 OK`。

```json
{"word":"车站","best":"railway station","translations":["railway station","station"]}
```

- 请求体使用 UTF-8 JSON，大小上限为 16 KiB。可传单条 `translation` 或数组 `translations`。
- 新词头返回 `201 Created`，已有词头返回 `200 OK`。新增释义排在原有释义之前，重复提交已有释义不会改变顺序。
- 写入响应包含合并后的全部释义。配置了 `WRITE_TOKEN` 时，需携带 `Authorization: Bearer <token>` 或 `X-API-Token: <token>`。

### 获取候选释义

```sh
curl -G http://127.0.0.1:8080/api/v1/lookup \
  --data-urlencode 'word=车站' \
  --data-urlencode 'limit=0'
```

`word` 必填（自动忽略首尾空白与不可见零宽字符）。`limit` 默认值为 `1`，正整数表示最多返回多少条，`0` 返回当前保留的全部释义。`best` 始终取结果的第一条。响应自带轻量弱 `ETag` 与 `Cache-Control: no-cache`，客户端携带 `If-None-Match` 命中时返回 `304 Not Modified`。当完整词头未命中且输入包含可切分的已收录词条时，接口会自动兜底返回切词拼接后的大致英文译文（响应附带 `"fallback":true`）；若仍需固定精确译法，可通过 `POST /api/v1/lookup` 补录覆盖。

### 撤销自定义覆盖

```sh
curl -i -X DELETE -G --data-urlencode 'word=车站' http://127.0.0.1:8080/api/v1/lookup
```

撤销运行期对指定词头的自定义覆盖并向增量日志追加墓碑记录：若词头存在于静态基线则返回 `{"word":"车站","deleted":true,"restored_base":true}` 并恢复基线释义；若为纯自定义新词则彻底移除；无自定义覆盖时返回 `404`。配置了 `WRITE_TOKEN` 时同样需要写令牌鉴权。

### 批量查词与前缀补全

```sh
# 批量查询（最多 100 词；limit 可选，默认 1，0 为全部）
curl -X POST http://127.0.0.1:8080/api/v1/lookup/batch \
  -H 'Content-Type: application/json' \
  -d '{"words":["车站","请稍等"],"limit":1}'

# 前缀补全建议（limit 默认 10，最大 50，同样支持 ETag / 304）
curl -G http://127.0.0.1:8080/api/v1/suggest \
  --data-urlencode 'q=车' --data-urlencode 'limit=5'
```

### 零停机热重载与观测指标

更新静态索引或增减 `dicts.d/` 词库文件后，无需重启进程即可原子切换新词库（加载失败时自动保留旧快照）：

- **Linux 信号触发**：`sudo systemctl reload offline-dictionary`（向主进程发送 `SIGHUP`）。
- **HTTP 触发**（必须已配置 `WRITE_TOKEN`，未配置时返回 `403`）：
  ```sh
  curl -X POST http://127.0.0.1:8080/api/v1/admin/reload -H 'X-API-Token: <token>'
  ```
- **Prometheus 指标**：`curl http://127.0.0.1:8080/metrics`，包含查词总量、精确/兜底命中、未命中、304 缓存命中、批量/补全请求、写入/删除、热重载与词头规模等实时指标。

### 健康检查

```sh
curl http://127.0.0.1:8080/healthz
```

在全新示例中完成上述写入后，服务仍有两个可查询的词头，其中一个带有自定义释义。

```json
{"status":"ok","entries":2,"headwords":2,"custom_words":1,"sources":1,"uptime_seconds":12}
```

`entries` 统计静态来源的有效记录，`headwords` 统计可查询的词头。一个简繁对照条目可以产生两个词头。

### 错误处理

查词接口的错误响应包含 `error` 字段。未命中时还会返回 `hint`，提示如何补录。

| HTTP 状态 | 常见原因 | 建议处理 |
| --- | --- | --- |
| `400` | 词头为空、`limit` 非法、JSON 无效或缺少有效释义 | 检查参数和请求体 |
| `401` | 写令牌缺失或不匹配 | 检查认证请求头 |
| `404` | 未收录完整词头 | 检查输入或补录该表达 |
| `413` | 写入请求体过大 | 缩小单次提交内容 |
| `500` | 增量记录写入失败 | 检查服务日志、目录权限和可用空间 |

## 词库与索引

### 输入格式

| 格式 | 文件扩展名 | 读取方式 |
| --- | --- | --- |
| CSV / TSV | `.csv`、`.tsv` | 可选表头。无表头时第一列为词头，后续列为释义。单元格内可用竖线分隔多个译法 |
| JSON Lines | `.jsonl`、`.ndjson` | 每行一个对象，支持自定义记录和 Kaikki / Wiktextract 中文词条 |
| CC-CEDICT | `.u8`、`.cedict`、`.txt` | 根据记录建立简体和繁体索引，按 CC-CEDICT 语法解析文本 |
| 预编译索引 | `.odict`、`.odict.gz` | 由 `build` 生成，读取时校验 CRC32 |

以上格式可使用 gzip 压缩。`.zip` 内的受支持文件按名称排序读取，跳过嵌套 ZIP。文本文件请使用 UTF-8 编码。

**简繁对照 CSV**

```csv
simplified,traditional,translations
车站,車站,station|railway station
数据库,數據庫,database
```

**自定义 JSONL**

```jsonl
{"word":"候车室","translations":["waiting room","waiting hall"]}
{"word":"请在站台等我","translation":"Please wait for me on the platform."}
```

### 编译一次，多次启动

小词表可以直接交给 `serve`。多份来源或较大词表适合先用 `build` 合并，部署时只加载一个预编译文件。以下命令在仓库根目录执行，先停止之前的示例进程。

```sh
./offline-dictionary build -in data/demo.csv -out data/demo.odict.gz
./offline-dictionary serve -dict data/demo.odict.gz -custom-dict data/demo-changes.jsonl
```

- **多文件**　重复指定 `build -in` 或 `serve -dict`。也可用 `-in-dir` 或 `-dict-dir` 加载目录顶层的文件。显式路径在前，目录内文件按名称排序。建议将编译产物放在输入目录之外。
- **排序**　静态释义综合来源类型、来源顺序、不同来源的共识和文本特征打分。文件顺序影响权重，不能保证第一份文件的译法总是排第一。
- **数量限制**　`-max-meanings` 限制每个词头在去重和过滤后保留的释义数，默认 `20`，设为 `0` 可取消数量限制。单个预编译索引直接加载，调整上限需要从原始词表重建。查询时的 `limit=0` 无法恢复已经裁掉的释义。

### 维护增量日志

`POST` 只追加增量记录，静态索引保持只读。替换索引时保留原有日志路径，启动后就能重放新增的释义。

长期写入后，可先停止所有写入该文件的服务并备份日志，再合并同一词头的多条记录。`compact` 会替换原文件，并跳过无法解析的记录。

```sh
./offline-dictionary compact -custom-dict data/demo-changes.jsonl
```

### 终端离线查词与索引体检

无需启动 HTTP 服务，可直接在终端验证查词效果或校验 `.odict(.gz)` 文件完整性：

```sh
# 终端查词 / 整句兜底验证
./offline-dictionary query -dict data/demo.odict.gz 车站 "请稍等"

# 流式校验 .odict(.gz) CRC32 并查看词头/释义/内存池体积统计
./offline-dictionary inspect data/demo.odict.gz
```

## 工作原理

```mermaid
flowchart TD
    S["CSV / TSV / JSONL / CC-CEDICT"] --> B["合并、去重、排序"]
    B -->|build| F[".odict 或 .odict.gz"]
    B -->|直接加载文本| I["只读索引"]
    F -->|单文件直载| I
    Q["GET 查询"] --> D{"增量分片命中？"}
    D -->|否| I
    D -->|是| R["返回释义"]
    I -->|命中| R
    I -->|未命中| F2{"切词兜底命中？"}
    F2 -->|是| R
    F2 -->|否| N["404"]
    W["POST 新增"] -->|启用持久化| L["追加并同步 JSONL 日志"]
    W -->|仅内存| U
    L --> U["发布分片快照"]
    U -.-> D
```

**构建阶段**　[加载器](internal/loader) 统一读取多种输入。[排序器](internal/dict/rank.go) 用位图统计前 64 个来源的投票，编号更大的来源按需分配集合。同一来源对同一核心含义只计一票。

**索引布局**　[构建器](internal/dict/index.go) 将词头和释义按固定顺序写入连续字节区，用偏移量和长度定位文本。对于有别名关系且排序后释义完全一致的词头，并查集让整组词头共享同一区间，即使别名之间形成环也能定位到实际释义。

**查询与更新**　[存储层](internal/dict/store.go) 先查增量快照，未命中再读静态索引；若完整词头仍未命中，[切词器](internal/dict/segment.go) 会复用同一份内存词典执行 DAG + 动态规划最优切词并拼接大致译文（零外部依赖、零额外内存）。写入时只复制并替换 64 个分片中的目标分片。读请求无需等待写锁，写入成本与目标分片大小有关。此设计适合查询频繁、偶尔补词的场景。

## 部署

### 服务配置

命令行参数优先于对应环境变量。路径相对于服务工作目录解析。

| `serve` 参数 | 环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `-addr` | `ADDR` | `127.0.0.1:8080` | HTTP 监听地址 |
| `-dict` | `DICT_PATH` | 自动探测 | 静态文件，可重复指定或用逗号分隔 |
| `-dict-dir` | `DICT_DIR` | 未指定 | 追加加载指定目录中的静态文件 |
| `-custom-dict` | `CUSTOM_DICT_PATH` | `data/custom_entries.jsonl` | 增量日志，显式传入 `-custom-dict=""` 仅在内存中保存更新 |
| `-max-meanings` | `MAX_MEANINGS` | `20` | 构建静态索引时的单词头释义上限 |
| `-write-token` | `WRITE_TOKEN` | 空 | 为空时允许匿名 `POST`/`DELETE`，且禁用 HTTP 热重载 |
| `-access-log` | `ACCESS_LOG` | `false` | 记录带 `X-Request-ID` 的结构化访问日志 |
| `-log-format` | `LOG_FORMAT` | `text` | 日志格式：`text`（人类可读）或 `json`（适合日志采集） |

未指定来源时，服务先扫描 `data/dicts.d/`。如果没有可用文件，就按以下顺序选择第一个存在的文件。所有路径均不可用时，服务会退出并报告错误。

1. `data/dictionary.odict`
2. `data/dictionary.odict.gz`
3. `data/cedict_ts.u8`
4. `data/cedict_1_0_ts_utf-8_mdbg.zip`

### Linux 发布包

在仓库根目录选择一种方式，将示例词表编译为索引并打包。构建脚本需要 Go 和 tar。

```sh
bash scripts/package-linux.sh amd64 data/demo.csv
```

```powershell
.\scripts\package-linux.ps1 -Arch amd64 -DictFile .\data\demo.csv
```

产物位于 `dist/offline-dictionary-linux-amd64.tar.gz`。ARM64 设备可将 `amd64` 替换为 `arm64`。发布包默认包含编译后的静态索引，运行期间的增量日志应单独迁移和备份。

[systemd 模板](deploy/offline-dictionary.service) 使用 `/opt/offline-dictionary` 作为工作目录。安装前检查可执行权限、索引路径和日志目录的写权限，建议指定独立的低权限服务账号。

> [!WARNING]
> 默认仅监听本机，写接口未开启鉴权。开放给其他设备前，请通过受保护的环境配置设置 `WRITE_TOKEN`，并在反向代理层配置 TLS 和访问控制。令牌只保护写入，查询和健康检查仍可直接访问。只需查词时，可在代理层禁止 `POST`。

### 常见问题

- **启动时找不到词库**　检查工作目录和 `-dict` 路径。快速开始的 `data/demo.csv` 需要显式指定。
- **更新索引后仍显示旧译法**　检查增量日志中是否已有同名词头。可在另一个端口使用 `-custom-dict=""` 临时启动服务，单独核对静态索引。
- **旧索引中的别名缺少释义**　请从原始词表重新构建。重新打包旧索引无法恢复其中已经丢失的内容。

## 参与贡献

欢迎通过 [Issues](https://github.com/LC-crypto-max/offline-dictionary/issues) 报告问题，或提交聚焦单一改动的 Pull Request。复现查词问题时，请提供最小示例词表、启动参数、请求、预期和实际响应。请移除令牌及私有数据。

[命令行入口](cmd/offline-dictionary/main.go) 负责组装服务，[HTTP 层](internal/server) 处理请求，[编解码器](internal/codec/odict.go) 负责索引的读写与校验。提交前可在干净的工作区执行以下检查，并复跑上面的查询和写入示例。

```sh
go build ./...
go vet ./...
go test ./...
```

当前仓库忽略 `*_test.go`，全新克隆执行 `go test` 仅能检查各包能否编译。提交性能改进时，请注明 Go 版本、硬件、词表规模和测量范围，区分构建峰值、稳定运行时的内存占用和端到端 HTTP 延迟。

## 许可

源代码和文档采用 [MIT License](LICENSE)。

第三方词库采用各自的许可。分发原始词表、预编译索引或包含数据的发布包前，请核对对应数据版本的许可与署名要求，并随包保留所需说明。
