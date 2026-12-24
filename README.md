# offline-dictionary · 离线中译英词典服务（Production）

基于 Go 标准库构建的高性能离线中译英查词 HTTP API。启动时一次性加载本地 CC-CEDICT 只读基线词库（支持 `.u8` 或 `.zip`）并压缩为紧凑内存索引，同时支持通过单一接口路径在线新增/追加自定义释义并持久化到本地增量文件。

## 核心特性

- **零第三方依赖**：纯 Go 标准库实现，支持 `CGO_ENABLED=0` 静态交叉编译。
- **双格式基线 + 增量持久化**：
  - CC-CEDICT（`.u8` / `.zip`）保持只读基线，升级词库不丢失自定义词条。
  - 用户通过 `POST /api/v1/lookup` 新增的释义以 JSONL 格式追加写盘（`fsync`）至本地增量文件，重启自动重放恢复。
- **高并发无锁查词与内存优化**：
  - 基线索引采用单块字节 Arena + 扁平释义池 + 无指针偏移表（简繁释义一致时共享存储），大幅削减堆对象与 GC 压力。
  - 增量层采用 `atomic.Pointer` 不可变快照，读路径 0 锁、0 合并、0 切片分配；写路径串行落盘后原子切换。
  - 查词响应使用 `sync.Pool` + 零反射 RFC 8259 JSON 拼装与无 Map 参数提取，压低返回耗时。
- **生产运维就绪**：`/healthz` 健康检查、可选写接口令牌鉴权（`WRITE_TOKEN`）、请求体大小限制、请求超时与 `SIGINT`/`SIGTERM` 优雅停机。

## 快速运行

需要 Go 1.22 或更高版本。准备词库（从 [MDBG CC-CEDICT](https://www.mdbg.net/chinese/dictionary?page=cedict) 下载）并放入 `data/` 目录，或通过 `-dict` / `DICT_PATH` 指定路径：

```sh
# 使用默认路径（自动探测 data/cedict_ts.u8 或 data/cedict_1_0_ts_utf-8_mdbg.zip）
go run .

# 显式指定基线词库、增量文件与写接口令牌
go run . -addr 127.0.0.1:8080 -dict data/cedict_1_0_ts_utf-8_mdbg.zip -custom-dict data/custom_entries.jsonl -write-token my-secret
```

### 配置项（命令行参数优先于环境变量）

| 命令行参数 | 环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `-addr` | `ADDR` | `127.0.0.1:8080` | HTTP 监听地址（内网开放可设为 `:8080`） |
| `-dict` | `DICT_PATH` | 自动探测 `data/cedict_ts.u8` 或 `data/cedict_1_0_ts_utf-8_mdbg.zip` | 本地只读 CC-CEDICT 文件路径（支持 `.u8` / `.zip`） |
| `-custom-dict` | `CUSTOM_DICT_PATH` | `data/custom_entries.jsonl` | 用户新增释义的本地增量持久化 JSONL 文件路径 |
| `-write-token` | `WRITE_TOKEN` | 空（免鉴权） | 可选写接口令牌；配置后 `POST /api/v1/lookup` 需携带 `X-API-Token` 或 `Authorization: Bearer <token>` |
| `-access-log` | `ACCESS_LOG` | `false` | 是否记录每条请求访问日志（错误与写入日志始终输出） |

## 接口说明

### 1. 查词 `GET /api/v1/lookup`

```sh
curl -i -G --data-urlencode "word=苹果" http://127.0.0.1:8080/api/v1/lookup
```

| 场景 | HTTP 状态码 | JSON 响应示例 |
| --- | --- | --- |
| 命中（简体/繁体/用户新增词，自动去首尾空白） | `200` | `{"word":"苹果","translations":["Apple (American tech company)","apple","CL:個|个[ge4],顆|颗[ke1]"]}` |
| 缺少 `word` 或全为空白 | `400` | `{"error":"word is empty"}` |
| 词库未收录（附带新增提交引导） | `404` | `{"error":"word not found","hint":"可通过 POST /api/v1/lookup 提交 {\"word\":\"...\",\"translations\":[\"...\"]} 新增释义"}` |

### 2. 新增 / 追加释义 `POST /api/v1/lookup`

支持单条（`translation`）或多条（`translations`），自动去空白、去重并持久化到本地增量文件：

```sh
# 新增或追加释义（如配置了 WRITE_TOKEN，请附加 -H "X-API-Token: <token>"）
curl -i -X POST http://127.0.0.1:8080/api/v1/lookup \
  -H "Content-Type: application/json" \
  -d '{"word":"苹果","translations":["Apple tech giant"]}'
```

| 场景 | HTTP 状态码 | 说明 |
| --- | --- | --- |
| 新增全新词条 | `201` | 返回 `{"word":"...","translations":[...]}` |
| 给已有词追加释义（或重复提交幂等返回） | `200` | 返回合并去重后的最新 `{word, translations}` |
| JSON 非法 / 缺少 `word` / 缺少有效释义 | `400` | 返回 `{"error":"..."}` |
| 已配置 `WRITE_TOKEN` 但令牌缺失或错误 | `401` | 返回 `{"error":"unauthorized"}` |
| 请求体超过 16 KB | `413` | 返回 `{"error":"request body too large"}` |

### 3. 健康检查 `GET /healthz`

```sh
curl -i http://127.0.0.1:8080/healthz
```

返回 `200`：

```json
{"status":"ok","entries":125621,"headwords":198997,"custom_words":0}
```

## Linux 离线打包与 systemd 部署

### 1. 生成发布包

**在 Windows 开发机上交叉编译并打包：**

```powershell
.\scripts\package-linux.ps1 -Arch amd64 -DictFile ..\offline-dictionary\data\cedict_1_0_ts_utf-8_mdbg.zip
```

**在 Linux / macOS 上打包：**

```sh
./scripts/package-linux.sh amd64 /path/to/cedict_1_0_ts_utf-8_mdbg.zip
```

产物位于 `dist/offline-dictionary-linux-amd64.tar.gz`。

### 2. 在目标离线 Linux 服务器上部署

```sh
sudo mkdir -p /opt/offline-dictionary
sudo tar -xzf offline-dictionary-linux-amd64.tar.gz --strip-components=1 -C /opt/offline-dictionary
sudo chmod +x /opt/offline-dictionary/offline-dictionary

sudo cp /opt/offline-dictionary/deploy/offline-dictionary.service /etc/systemd/system/
# 按需修改服务文件中的 ADDR、DICT_PATH、CUSTOM_DICT_PATH、WRITE_TOKEN
sudo systemctl daemon-reload
sudo systemctl enable --now offline-dictionary

sudo systemctl status offline-dictionary
curl http://127.0.0.1:8080/healthz
```

## 项目结构

| 路径 | 用途 |
| --- | --- |
| `main.go` | 配置解析、基线与增量词库加载、路由装配与优雅停机 |
| `cedict.go` | CC-CEDICT 单行解析与 `.u8`/`.zip` 流式加载 |
| `dictionary.go` | 紧凑只读基线索引、无锁增量快照与 JSONL 持久化 |
| `lookup.go` | `GET`/`POST /api/v1/lookup`、`/healthz`、可选令牌鉴权与零反射 JSON 响应 |
| `deploy/offline-dictionary.service` | Linux `systemd` 托管服务模板 |
| `scripts/package-linux.ps1` / `.sh` | Linux 静态交叉编译与离线发布打包脚本 |

## 许可说明

- 本项目代码与文档采用 [MIT 许可证](LICENSE)。
- CC-CEDICT 词库由社区维护、MDBG 发布，单独采用 [CC BY-SA 4.0](https://creativecommons.org/licenses/by-sa/4.0/) 许可；随发布包分发词库时请保留文件头中的署名与许可声明。
