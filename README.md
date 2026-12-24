# offline-dictionary

[![Go Version](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Dependencies](https://img.shields.io/badge/Dependencies-0%20(stdlib%20only)-2EA44F)](#)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

一个**零第三方依赖**、面向离线与内网部署的高性能**中译英查词 HTTP API 服务**。

使用纯 Go 标准库实现，支持将多个异构开源与自定义词库（CC-CEDICT、Kaikki.org En-Wiktionary 中文词库、TSV/CSV/JSONL）离线编译为紧凑二进制索引 `.odict(.gz)`，并在运行期提供无锁微秒级查词与增量词条持久化能力。

---

## 核心亮点

- **零外部依赖，单二进制交付**：`CGO_ENABLED=0` 静态交叉编译，单个可执行文件同时提供 `serve`（HTTP 服务）、`build`（多源词库离线编译器）与 `compact`（增量日志压缩）三个子命令。
- **多词库优先级叠加**：支持通过 `-dict` 或 `-dict-dir`（如 `10-custom.tsv`、`50-cedict.zip`、`80-kaikki-zh.jsonl.gz`）按优先级合并多个本地词库，自动去重并限制单条最大释义数。
- **离线预编译**（`.odict` / `.odict.gz`）按固定词序打包并校验 CRC32。只加载一个预编译文件时可跳过临时构建表。多个静态来源需要重新合并、排序和打包。
- **离线相关性打分与去噪排序**：在 `build`/加载阶段自动过滤 `CL:` 量词（含内联 `(CL:...)`）、`variant of`、`see also` 等词典噪音，结合**多词库共识投票 + 来源权威权重 + 简洁度/专名降权 + 内置高频英文词加权**综合打分排序；查词默认只返回最可能的 1 条（`limit=1`）并直出 `best` 字段，运行期零额外打分开销。
- **低内存、低 GC 扫描与无锁读路径**：
  - **基线层**将词头和释义放进连续的 `arena`，用无指针的 `[]TextSpan` 记录区间。别名链或环中只有排序后释义逐项一致的词头才共享区间。GET 通过 `VisitMeaningsLimit` 直接遍历所需释义，避免创建完整结果切片。
  - **增量层**使用 64 个分片和 `atomic.Pointer` 快照。写入串行处理，配置持久化时先同步日志，再复制并替换目标分片。复制量取决于分片内的实际词头数。
- **生产运维就绪**：提供 `/healthz` 健康检查、可选 `WRITE_TOKEN` 写鉴权、请求体上限与超时保护、`SIGINT`/`SIGTERM` 优雅停机及 `systemd` 服务模板。

---

## 架构概览

```mermaid
flowchart LR
    subgraph Offline["离线构建阶段 (offline-dictionary build)"]
        S1["自定义 TSV / CSV / JSONL"]
        S2["CC-CEDICT (.u8 / .zip)"]
        S3["Kaikki.org Wiktionary (.jsonl.gz)"]
        S1 & S2 & S3 --> L["internal/loader<br/>多格式解析 + 优先级合并"]
        L --> B["internal/dict.Builder<br/>去噪 + 综合打分排序 + 共享区间压缩"]
        B --> C["internal/codec<br/>序列化 + CRC32"]
        C --> O[("dictionary.odict.gz")]
    end

    subgraph Runtime["运行期服务 (offline-dictionary serve)"]
        O -->|"单文件直载 BaseIndex"| BASE["只读基线层<br/>arena + noscan TextSpan 池"]
        WAL[("custom_entries.jsonl")] -->|"O(N) 分片重放"| SHARDS["64 分片 COW 增量层<br/>atomic.Pointer 无锁读"]
        HTTP["internal/server<br/>GET / POST /api/v1/lookup"] -->|"增量未命中时查询基线"| BASE
        HTTP -->|"优先命中增量"| SHARDS
        HTTP -->|"Write-Ahead fsync"| WAL
    end
```

---

多源投票按来源编号去重。前 64 个来源用位图计数，后续来源按需分配独立集合。来源顺序影响权重，比较构建结果时应固定输入顺序、编译选项和工具链。旧索引若已丢失别名释义，需要从原始输入重新构建才能恢复。

## 性能基准

以下为历史测量数据（CC-CEDICT，125,621 条词条 / 198,997 简繁词头 / 202,530 释义）。内存遍历、HTTP 请求和启动加载的测量范围不同。评估新版本时应分别比较累计分配量、加载峰值和 GC 后存活堆，并保持输入与环境相同。

| 指标 | 实测结果 |
| --- | --- |
| 预编译 `.odict` 直载耗时（10.96 MB） | **~13 ms**（分配 ~14.8 MB / 532 allocs） |
| 预编译 `.odict.gz` 直载耗时（5.70 MB） | **~72 ms** |
| 常驻堆内存增量（`HeapAlloc`） | **~14.5 MB**（新增 `HeapObjects` ~500 个） |
| 内存查词热路径（`VisitMeanings`） | **~13.8 ns/op，0 B/op，0 allocs/op** |
| 完整 HTTP 查词（`GET /api/v1/lookup`，默认 `limit=1`） | **~2.3 μs/op** |
| 10,000 条自定义增量启动重放 | **~8–10 ms**（$O(N)$ 分片批量发布） |

---

## 快速开始

### 环境要求

- Go **1.22** 或更高版本（仅用于源码构建；运行静态二进制无任何外部依赖）。

### 1. 构建与运行

```sh
# 编译本地可执行文件
go build -o bin/offline-dictionary ./cmd/offline-dictionary

# 查看版本
./bin/offline-dictionary version

# 默认启动（自动探测 data/dicts.d/ -> data/dictionary.odict(.gz) -> data/cedict_*）
./bin/offline-dictionary

# 指定预编译词库或叠加多个词库（按传入顺序决定优先级）
./bin/offline-dictionary -addr 127.0.0.1:8080 -dict data/dictionary.odict.gz
./bin/offline-dictionary -dict data/10-custom.tsv -dict data/50-cedict.zip -dict data/80-kaikki-zh.jsonl.gz

# 使用目录模式（按文件名字典序自动叠加）
./bin/offline-dictionary -dict-dir data/dicts.d
```

> Linux / macOS 亦可使用 `Makefile`：`make build`、`make test`、`make vet`、`make bench`。

### 2. 离线编译多源词库（`build`）

推荐在开发机或 CI 阶段将多源词库编译合并为单一 `.odict.gz`（或 `.odict`），再随发布包分发：

```sh
# 按优先级依次合并多个源文件
./bin/offline-dictionary build \
  -in data/sources/10-my-terms.tsv \
  -in data/sources/50-cedict_1_0_ts_utf-8_mdbg.zip \
  -in data/sources/80-kaikki.org-dictionary-Chinese.jsonl.gz \
  -max-meanings 20 \
  -out data/dictionary.odict.gz

# 或直接编译整个目录（按文件名排序）
./bin/offline-dictionary build -in-dir data/sources -out data/dictionary.odict.gz
```

### 3. 压缩运行期增量文件（`compact`）

长期通过 `POST /api/v1/lookup` 追加释义后，可离线对 `custom_entries.jsonl` 去重压缩（原子替换）：

```sh
./bin/offline-dictionary compact -custom-dict data/custom_entries.jsonl
```

---

## 词库扩充与格式说明

所有静态词库格式均支持 `.gz` 透明解压，`.zip` 压缩包支持自动扫描内部受支持文件：

| 格式 | 扩展名 | 说明与推荐来源 |
| --- | --- | --- |
| 预编译二进制 | `.odict` / `.odict.gz` | 由 `build` 命令生成，单文件直载省去重新构建索引的开销 |
| CC-CEDICT | `.u8` / `.cedict` / `.zip` | [MDBG CC-CEDICT](https://www.mdbg.net/chinese/dictionary?page=cedict)（通用精校基线，自动双索引简繁） |
| Kaikki.org Wiktionary | `.jsonl` / `.jsonl.gz` | [Kaikki.org Chinese](https://kaikki.org/dictionary/Chinese/)（数十万现代词/短语/专名，自动过滤非中文与重定向噪音并抽取简繁变体，建议经 `build` 裁剪编译） |
| 自定义 JSONL | `.jsonl` / `.jsonl.gz` | `{"word":"微服务","translations":["microservice"]}`，可选 `simplified`/`traditional` 字段 |
| 自定义 TSV / CSV | `.tsv(.gz)` / `.csv(.gz)` | 支持 UTF-8 BOM、`#` 注释与可选表头（`word`/`simplified`/`traditional` + `translations`）；无表头时第 1 列为词头、第 2..N 列为释义，单列内可用 `\|` 分隔多释义 |

TSV 示例：

```tsv
# 无表头自定义词库
大模型	large language model|LLM
向量库	vector database	embedding store
```

CSV 示例（带简繁表头）：

```csv
traditional,simplified,translations
邊緣計算,边缘计算,edge computing
雲原生,云原生,"cloud-native|cloud native"
```

---

## 配置项参考

命令行参数优先于同名环境变量：

| 命令行参数 | 环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `-addr` | `ADDR` | `127.0.0.1:8080` | HTTP 监听地址（内网开放可设为 `:8080`） |
| `-dict` | `DICT_PATH` | 自动探测 | 静态词库路径，支持重复传参或逗号分隔 |
| `-dict-dir` | `DICT_DIR` | 自动探测 `data/dicts.d` | 静态词库目录，按文件名字典序叠加加载 |
| `-custom-dict` | `CUSTOM_DICT_PATH` | `data/custom_entries.jsonl` | 运行期新增释义的本地增量 JSONL 路径 |
| `-max-meanings` | `MAX_MEANINGS` | `20` | 多词库合并时单条词头最大释义数（`0` 为不限制） |
| `-write-token` | `WRITE_TOKEN` | 空（免鉴权） | 可选写接口令牌；配置后 `POST` 需带 `X-API-Token` 或 `Authorization: Bearer <token>` |
| `-access-log` | `ACCESS_LOG` | `false` | 是否记录每条 HTTP 访问日志（错误与写入日志始终输出） |

---

## HTTP API 参考

### `GET /api/v1/lookup` — 查词

支持参数：
- `word`（必填）：待查中文词头（自动去首尾空白）。
- `limit`（可选，默认 `1`）：返回释义条数上限；默认 `1` 只返回综合打分最高的 1 条，传 `limit=0` 返回全部已排序释义，传正整数（如 `limit=3`）返回前 N 条。

```sh
# 默认（limit=1）：仅返回最可能的 1 条释义与 best 字段
curl -i -G --data-urlencode "word=苹果" http://127.0.0.1:8080/api/v1/lookup

# 获取全部候选释义（已去噪并按相关性降序排列）
curl -i -G --data-urlencode "word=苹果" --data-urlencode "limit=0" http://127.0.0.1:8080/api/v1/lookup
```

| 状态码 | 场景 | 响应示例 |
| --- | --- | --- |
| `200` | 命中（默认 `limit=1`） | `{"word":"苹果","best":"apple","translations":["apple"]}` |
| `200` | 命中（`limit=0` 全量） | `{"word":"苹果","best":"apple","translations":["apple","Apple (American tech company)"]}` |
| `400` | 缺少 `word` 或 `limit` 非法（负数/非整数） | `{"error":"word is empty"}` / `{"error":"invalid limit, expected non-negative integer"}` |
| `404` | 未收录（附新增提交引导） | `{"error":"word not found","hint":"可通过 POST /api/v1/lookup 提交 {\"word\":\"...\",\"translations\":[\"...\"]} 新增释义"}` |

### `POST /api/v1/lookup` — 新增 / 置顶自定义释义

支持单条（`translation`）或多条（`translations`），自动去空白、去重并 `fsync` 落盘；新提交的释义会自动**置顶成为最新 `best`**：

```sh
curl -i -X POST http://127.0.0.1:8080/api/v1/lookup \
  -H "Content-Type: application/json" \
  -d '{"word":"苹果","translations":["Apple tech giant"]}'
```

- `201 Created`：新增全新词条，返回 `{"word":"...","best":"...","translations":[...]}`。
- `200 OK`：给已有词置顶新增释义或幂等重复提交，返回合并去重后的最新列表。
- `400` / `401` / `413`：参数或 JSON 非法 / 写令牌缺失或错误 / 请求体超过 `16 KB`。

### `GET /healthz` — 健康检查

```json
{"status":"ok","entries":125621,"headwords":198997,"custom_words":0,"sources":1}
```

---

## Linux 离线打包与生产部署

### 1. 生成离线发布包

打包脚本会自动交叉编译 Linux 静态二进制，并默认将输入词库离线编译为 `data/dictionary.odict.gz`（传 `-NoCompile` 或 `COMPILE_ODICT=0` 可保留原始词库文件）：

```powershell
# Windows 开发机：单基线打包
.\scripts\package-linux.ps1 -Arch amd64 -DictFile ..\offline-dictionary\data\cedict_1_0_ts_utf-8_mdbg.zip

# Windows 开发机：多源合并编译打包
.\scripts\package-linux.ps1 -Arch amd64 -DictFiles .\10-custom.tsv,..\offline-dictionary\data\cedict_1_0_ts_utf-8_mdbg.zip,.\80-kaikki-zh.jsonl.gz
```

```sh
# Linux / macOS 开发机
./scripts/package-linux.sh amd64 /path/to/10-custom.tsv /path/to/cedict_1_0_ts_utf-8_mdbg.zip
```

产物位于 `dist/offline-dictionary-linux-<arch>.tar.gz`。

### 2. 部署为 `systemd` 服务

```sh
sudo mkdir -p /opt/offline-dictionary
sudo tar -xzf offline-dictionary-linux-amd64.tar.gz --strip-components=1 -C /opt/offline-dictionary
sudo chmod +x /opt/offline-dictionary/offline-dictionary

sudo cp /opt/offline-dictionary/deploy/offline-dictionary.service /etc/systemd/system/
# 按需编辑 /etc/systemd/system/offline-dictionary.service 调整环境变量
sudo systemctl daemon-reload
sudo systemctl enable --now offline-dictionary

sudo systemctl status offline-dictionary
curl http://127.0.0.1:8080/healthz
```

---

## 项目结构

```text
.
├── cmd/
│   └── offline-dictionary/
│       └── main.go                   # CLI 入口（serve / build / compact / version）与服务装配
├── internal/
│   ├── dict/
│   │   ├── index.go                  # 只读紧凑索引（arena + noscan TextSpan 池）与 Builder
│   │   ├── rank.go                   # 离线去噪过滤、多源共识投票与内置高频英文词打分排序
│   │   └── store.go                  # 双层存储、64 分片 COW 增量层、JSONL 持久化与压缩
│   ├── codec/
│   │   └── odict.go                  # 确定性 .odict / .odict.gz 二进制编解码与 CRC32 校验
│   ├── loader/
│   │   ├── cedict.go                 # CC-CEDICT 解析与流式加载
│   │   ├── jsonl.go                  # 通用 JSONL 与 Kaikki.org En-Wiktionary 中文解析
│   │   ├── delimited.go              # 自定义 TSV / CSV 解析
│   │   └── loader.go                 # 多源探测、目录优先级扫描与合并调度
│   └── server/
│       ├── server.go                 # 路由注册与访问日志中间件
│       └── handler.go                # HTTP 接口处理、写鉴权与零反射 JSON 编码
├── deploy/
│   └── offline-dictionary.service    # Linux systemd 托管服务配置模板
├── scripts/
│   ├── package-linux.ps1             # Windows 交叉编译与离线打包脚本
│   └── package-linux.sh              # Linux / macOS 交叉编译与离线打包脚本
├── Makefile                          # 常用构建、测试与基准命令
├── go.mod
├── LICENSE
└── README.md
```

---

## 许可与数据声明

- 本项目源代码与文档采用 [MIT License](LICENSE)。
- **CC-CEDICT** 由社区维护、MDBG 发布，单独采用 [CC BY-SA 4.0](https://creativecommons.org/licenses/by-sa/4.0/) 许可。
- **Kaikki.org** 抽取自 English Wiktionary 的中文词库采用 [CC BY-SA 4.0](https://creativecommons.org/licenses/by-sa/4.0/) 与 GFDL 双重许可。
- 随发布包分发上述第三方词库或其编译产物时，请保留相应的署名与 ShareAlike 许可声明。
