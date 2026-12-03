# RSS 代理采集部署与协议

后端使用同一个程序和镜像，通过 `mode: server` 或 `mode: proxy` 选择职责。server 不抓取 RSS、文章或条目原图；至少需要一个在线 proxy 才能刷新内容。行情服务仍在 server 上运行。

## 部署

编译：

```sh
cd backend
make build
```

在 server 的 `config.yaml` 中登记代理：

```yaml
mode: server
openapi:
  proxies:
    - id: proxy-01
      token: "replace-with-your-shared-token"
database:
  driver: sqlite
  dsn: data/rss.db
server:
  host: 0.0.0.0
  port: 8080
rss:
  fetch_interval_minutes: 15
  image_width: 320
  image_height: 240
  max_age_hours: 72
```

在 server 的 `openapi.proxies[].token` 与 proxy 的 `proxy.token` 中直接填写相同密钥；在可访问 RSS 的机器上使用 `config.proxy.yaml` 并修改 `server_url`。启动不需要设置环境变量，不同代理使用不同密钥和身份。proxy 配置示例：

```yaml
mode: proxy
proxy:
  server_url: https://rss.example.com
  id: proxy-01
  token: "replace-with-your-shared-token"
  concurrency: 4
  state_dir: data/proxy
  max_cache_mb: 128
```

```sh
# server 机器
./bin/server --config config.yaml --image-dir data/images

# proxy 机器，使用相同二进制
./bin/server --config config.proxy.yaml
```

proxy 不需要开放监听端口，只需能向 server 建立出站 HTTPS/WSS 连接，并能访问目标 RSS、文章和图片站点。`state_dir` 中的 JSON 与图片受 `max_cache_mb` 约束：单份图片集合超预算时保留新闻文字并使用封面；总容量压力下按最旧结果回收并记录日志，由 server 租约重试。该值是磁盘缓存预算，进程内存还包括原图解码和在途结果，应按机器容量选择并发数。`server_url` 可以包含部署前缀，后面自动追加 `/openapi/v1/...`；生产环境使用 HTTPS。显式 HTTP 地址适用于本机测试或可信内网。

容器使用现有镜像，把不同配置文件挂载到 `/app/config.yaml`。server 持久化数据库与图片目录；proxy 持久化 `state_dir`。容器配置建议使用绝对路径，例如 `database.dsn: /app/data/rss.db`、`proxy.state_dir: /app/data/proxy`，避免把相对目录误认为配置文件所在目录；升级时沿用原数据库实际路径。没有配置代理时 server 正常启动并提供已有内容，刷新任务显示等待代理。

反向代理须允许 `/openapi/v1/proxy/ws` 的 WebSocket Upgrade，空闲超时至少 90 秒；心跳周期 25 秒。代理 API 使用自身 Bearer 认证，不要再叠加管理页面的交互式 Basic Auth。保持 `/admin/*`、`/v1/feeds*` 原有的访问保护。图片上传限制 2 MiB，代理结果限制 2 MiB，前置代理的请求体上限不能更小。

单数据库只运行一个 server 调度实例，可连接多个 proxy。代理的并发范围为 1~32，server 按空闲容量分配，一个源同时最多一个有效任务。

## 管理与迁移

- `config.yaml` 的订阅源仍然只作为首次种子，不覆盖已有记录。
- 新增启用源、预览均由在线 proxy 真实请求。解析失败为 422，无在线代理为 503，等待超时为 504；禁用创建跳过抓取校验，管理页支持暂存为停用。
- URL 或启用状态变化会递增采集版本，旧任务随即失效。新增、启用与换 URL 后立即安排采集。
- `POST /admin/feeds/{id}/refresh` 合并正在执行的任务，否则立即排期；停用源返回 409。
- `GET /admin/proxies` 与 `/admin/status` 展示代理心跳、容量和任务状态；没有代理时不会回退本地抓取。
- 历史 `image_path` 中的远程图片 URL 由代理补全。封面生成、自定义封面上传、设备图片 URL 保持原行为。
- server 独立执行过期数据和孤儿图片清理。代理上传暂存区不参与普通图片回收；完成任务暂存至少保留一天，任务与确认结果保留七天。
- 新条目入库前统一去掉 URL 的锚点（`#` 及其后内容），再计算 SHA-256、去重并保存清洗后的 URL；路径与查询参数保持不变。历史 URL 和已有哈希不自动改写，旧锚点重复记录需手动清理。
- 迁移为条目补充完整 URL 的 SHA-256 去重列，并建立 `(feed_id, url_hash)` 唯一索引，兼容 MySQL 的长 URL。若历史数据有重复且导致约束失败，启动会明确报错，保留原数据，需人工核对关联的评分/曝光/NFC 后再处理，程序不会自行删重。
- 默认模式仍为 server，但旧部署升级后必须额外部署 proxy；RSS 本地 worker 已移除。保留现有 SQLite/MySQL 数据库和图片目录，避免迁移时丢失数据。

## HTTP OpenAPI

完整 HTTP 定义见 `../openapi.yaml`。代理使用 `Authorization: Bearer <token>`，Token 在 server 上绑定一个身份。第一版所有注册代理拥有订阅源只读权限，写入只能关联分配给该身份的有效任务，没有订阅源管理权限。

| 接口 | 说明 |
| --- | --- |
| `GET /openapi/v1/feeds?limit=100&offset=0&enabled=true` | 查询已注册订阅源；enabled 可省略；limit 最大 500，返回 feeds/total/has_more |
| `GET /openapi/v1/proxy/ws` | WebSocket 连接；不接受浏览器 Origin |
| `POST /openapi/v1/assets` | 原始 JPEG body；头部为 X-Task-ID、X-Task-Lease；返回 asset SHA-256 标识 |
| `POST /openapi/v1/results` | 与 WebSocket 相同的 Result JSON；已确认重传返回相同确认语义 |

图片必须与任务的目标尺寸一致，且必须通过当前任务、当前执行凭证上传后才能被结果引用。server 决定存储路径，拒绝任意路径。返回的 JPEG 继续由 `/image/{item_id}.jpg` 提供，图片抓取失败不会阻止新闻入库，而是使用订阅源封面。

结果 HTTP 响应：200 为已持久化；409 表示任务失效或结果非法，可终止重传；503 表示暂未持久化，应保留结果并重试。认证错误为 401。上传也会在任务失效时返回 409。

## WebSocket 协议 v2

消息结构的权威定义为 `internal/protocol/protocol.go`。每条消息包含 `version: 2` 和 `type`。代理与服务器的协议版本必须一致，不一致会在握手阶段被拒绝，因此升级 server 时必须同步升级所有 proxy。

客户端首先发送 `hello`，除身份与并发外还声明自己可执行的 `capabilities`（任务类型列表）；server 只会把某类型任务分配给声明支持该类型的代理。当前正式 proxy 自动注册并声明全部四种类型，不提供按节点裁剪能力的配置；server 与所有 proxy 应使用相同版本，同类任务共享各节点的并发容量：

```json
{"version":2,"type":"hello","proxy_id":"proxy-01","capacity":4,"capabilities":["backfill","fetch","preview","translate"]}
```

server 验证身份与配置一致后返回 `welcome`，同一身份只允许一个连接。此后：

| type | 方向 | 内容 |
| --- | --- | --- |
| task | server → proxy | task 对象，kind 为 fetch、preview、backfill 或 translate |
| cancel | server → proxy | task_id、lease；终止失效轮次 |
| progress | proxy → server | task_id、lease；执行与重传期间约每 20 秒发送 |
| result | proxy → server | result 对象 |
| ack | server → proxy | ack 对象；accepted 或 terminal 为 true 时清理本地缓存 |
| error | server → proxy | 协议错误说明 |

任务携带服务器生成的 id、kind、lease、deadline。fetch 家族（fetch/preview/backfill）把 URL、采集版本、图片规格、条件请求头、已知条目 URL 或历史图片补全列表放在扁平字段；其余任务类型把类型专属请求放在 `payload`。

fetch/backfill 硬截止为 5 分钟，preview 为 25 秒，translate 为 30 秒；超过 90 秒没有任务进度可被回收。WebSocket ping/pong 只代表连接存活，不替代任务进度。

结果示例：

```json
{
  "version": 1,
  "type": "result",
  "result": {
    "id": "稳定的结果ID",
    "task_id": "任务ID",
    "lease": "本次执行凭证",
    "items": [{
      "title": "新闻标题",
      "url": "https://example.com/article",
      "published_at": "2026-12-01T00:00:00Z",
      "asset": "上传返回的64位SHA256"
    }]
  }
}
```

每任务最多 100 个新条目，单任务单结果、原子入库；超出部分可在下一轮通过已知 URL 跳过后继续获取，截断时不提交条件缓存头，避免 304 导致遗漏。server 再次检查发布时间和保留窗口，未来时间夹到 server 当前时间；同源同 URL 已存在时保留原条目及稳定 ID。

错误结果通过 `error` 表示，不能同时携带成功条目。无变化的条件请求用 `not_modified: true`，仍刷新成功状态。仅在完整结果持久化后保存 ETag/Last-Modified。

结果采用至少一次投递，server 使用任务执行凭证、结果 ID 与内容摘要实现幂等确认；ACK 丢失后可以原样重传。proxy 在收到确认前保留结果和图片，使用有容量上限的持久缓存并在重启后恢复。连接保持期间每 5 秒重试未完成的上传和上报，断开连接不会取消在途采集。采集阶段提前预留剩余时间的 20%（最多 30 秒）用于上传和上报；租约失效时 server 返回 terminal，proxy 清除对应缓存，server 重新安排刷新。

WebSocket 使任务和结果即时传递，源站更新仍按 RSS 轮询周期发现。

## 扩展任务类型

任务链路按「公共信封 + 类型负载」解耦，新增一种任务不需要改动调度、租约、确认、持久缓存与重传逻辑：

1. 在 `internal/protocol` 定义请求/结果负载与 kind 常量。类型专属数据一律放 `Task.Payload` / `Result.Payload`，不要往 `Task`/`Result` 顶层加字段。
2. proxy 侧在 `internal/fetcher` 注册执行器：`fetcher.Register(kind, executor)`。执行器用 `task.PayloadInto(...)` 读取请求、`result.SetPayload(...)` 写入结果；注册后该 kind 会随 `capabilities` 自动上报给 server。
3. server 侧在 `collector.kindHandlers` 注册处理器，提供 `validate`（校验成功结果）与 `apply`（事务内落库），并可按需提供创建任务的入口（参考 `Preview`/`Translate` 的同步等待模式）。
4. 非订阅源任务创建 `FetchJob` 时把 `FeedID` 置 0，其余调度、租约与清理逻辑自动复用。

以 translate 为例：server 的 `translate` 服务把一批标题打包为 `TranslateRequest`（最多 `protocol.MaxTranslateItems` 条），交给 `collector.Translate` 创建 `translate` 任务并同步等待；proxy 的 `fetcher.translateExecutor` 逐条调用翻译接口并返回 `TranslateResponse`（单条失败只标记该条，不影响同批）；server 的 `collector.kindHandlers["translate"]` 校验结果，成功译文由翻译服务回写 `items.translated_title`。

## 翻译队列与状态

翻译开关在配置页即时保存。关闭时 server 取消在途翻译任务，并在每批派发前重新检查开关；已有译文保留，设备和管理页按开关选择原标题或译文。

单条失败、空译文或批次中缺失的条目均在 `items.translation_error` 与 `translation_retry_at` 中记录错误和两分钟冷却时间，重启后仍然生效。成功条目立即保存，冷却中的条目让出扫描位置，后续标题可以继续翻译。无在线代理、整批调用失败或数据库失败则触发服务级两分钟冷却；后台每分钟扫描一次，因此实际自动重试可能稍晚于冷却结束时间。

- `GET /admin/translation/status` 返回 `enabled`、`running`、`cooling_down`、`pending`、`processing`、`succeeded`、`skipped`、`failed`、`last_success_at`、`last_error`、`next_retry_at`。计数仅覆盖保留期内的非空标题；待翻译、处理中与失败计数互斥，`succeeded` 仅统计实际译文，`skipped` 是无需翻译且已缓存原文的条目。
- `POST /admin/translation/retry` 无请求体，清除条目和服务级冷却并唤醒队列，返回相同状态结构。错误保留到条目成功；翻译关闭时返回 409。
- 配置页每 15 秒刷新状态，并提供手动刷新与重试失败操作。

## 验证

```sh
CGO_ENABLED=0 go test ./...
CC=gcc CGO_ENABLED=1 go test -race ./...
make build
```

测试覆盖远程预览、无代理/超时分类、真实 proxy 的 RSS 与图片上报、任务过期与源变更拒绝、持久化重复确认、图片暂存隔离和管理页状态。部署时还需验证真实反向代理的 WSS Upgrade 与网络可达性。
