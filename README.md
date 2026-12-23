# offline-dictionary · 离线中译英词典

用 Go 标准库搭建的中译英查词 API。目标是在无法访问外网的服务器上，用本地 CC-CEDICT 词库查询中文词语的英文释义。

**当前已完成参数校验和 JSON 回显。** `GET /api/v1/lookup` 会去掉 `word` 首尾的空白字符。返回 200 表示参数有效，尚未查询词库。下一步计划先用少量样例验证内存查询，再接入本地词库。

## 本地运行

需要 Go 1.22 或更高版本。当前运行无需下载词库。

```sh
git clone https://github.com/LC-crypto-max/offline-dictionary.git
cd offline-dictionary
go run .
```

在另一个终端检查路由。Windows PowerShell 用户可将 `curl` 换成 `curl.exe`。在运行服务的终端按 Ctrl+C 停止服务。

```sh
curl -i -G --data-urlencode "word=苹果" http://127.0.0.1:8080/api/v1/lookup
```

### 当前接口行为

| 查询参数 | HTTP 状态码 | JSON 响应 |
| --- | --- | --- |
| `word=苹果` 或 `word=%20苹果%20` | 200 | `{"word":"苹果"}` |
| 缺少 `word`、值为空或只有空白字符 | 400 | `{"error":"word is empty"}` |

重复传入 `word` 时，当前取第一个值。

## 项目结构

| 文件 | 用途 |
| --- | --- |
| `main.go` | 启动服务和注册路由 |
| `lookup.go` | 校验参数、回显词语，统一写入 JSON 响应并记录写入错误 |
| `dictionary.go` | 创建内存词典、追加释义和按词查询 |

## 准备词库

仓库不包含词库。开发查词功能时，可从 [MDBG 的 CC-CEDICT 下载页](https://www.mdbg.net/chinese/dictionary?page=cedict) 获取 `cedict_1_0_ts_utf-8_mdbg.zip`。在项目根目录创建 `data/`，将解压后的文件放在 `data/cedict_ts.u8`。

CC-CEDICT 由社区维护、MDBG 发布，数据单独采用 [CC BY-SA 4.0](https://creativecommons.org/licenses/by-sa/4.0/) 许可。请保留文件头中的署名及许可信息。

## 服务器运行

在 Linux 服务器上可用 `go build -o bin/offline-dictionary .` 编译，然后在项目目录执行 `./bin/offline-dictionary`。也可以先在开发机交叉编译，将二进制文件带到离线服务器。

默认仅监听本机。需要通过内网访问时，可用 `./bin/offline-dictionary -addr :8080` 监听所有网卡，并在服务器限制允许访问的来源。

## 代码许可

本项目的代码和文档采用 [MIT 许可证](LICENSE)。
