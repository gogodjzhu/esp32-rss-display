# AGENTS.md

## 项目概览

双组件项目：ESP32-S3 固件 + Go 后端服务器。

- **固件** (`src/`, `lib/`)：PlatformIO + ESP-IDF，从后端获取内容与 JPEG，并提供 WiFi/后端配置门户。
- **后端** (`backend/`)：Go HTTP 服务器，聚合 RSS 订阅源，渲染 320×240 JPEG 图片并推送给设备。

---

## 固件（PlatformIO + ESP-IDF）

**工具链：** PlatformIO Core 6.2.0，`espressif32 @ 6.13.0`，`framework = espidf`（ESP-IDF 5.5.3），板型 `esp32-s3-devkitc-1`，LVGL 9.6.0。唯一环境为 `esp32s3`，4MB flash，不依赖 PSRAM。

```sh
pio run                          # 编译
pio run --target upload          # 编译并烧录（自动烧录 SPIFFS）
pio device monitor               # 串口监视器（115200 波特率）
pio run --target clean           # 清理
```

**资源镜像：** `build_spiffs.py` 从 `data/www/` 生成 SPIFFS；`build_font.py` 注册 `assets/fonts/cjk_subset.ttf`。两者经 `tools/firmware_assets.py` 使用 IDF 官方分区解析器获取大小和地址，并校验资源尺寸。普通 upload 会同时烧录资源。

**分区表：** 唯一基准为 `partitions_s3.csv`（4MB）。`factory` 大小 `0x1C0000`；`storage` 偏移 `0x1D0000`、大小 `0x40000`；`font` 偏移 `0x210000`、大小 `0x1F0000`。保留 NVS 位置（`0x9000`），修改固件版本不会清除用户凭证。

**中文显示：** 运行期由 `lib/cjk_font` 用 `esp_partition_mmap` 零拷贝映射 `font` 分区里的子集 TTF，交给 LVGL 内置的 Tiny TTF（`src/lv_conf.h` 中 `LV_USE_TINY_TTF=1`，stb_truetype）按需光栅化。字体覆盖 GB2312 全部汉字 + 拉丁 + 常用标点，由 `tools/gen_cjk_font.py`（fonttools）从文泉驿微米黑（Apache-2.0）裁剪，约 1.4MB。重新生成见 `assets/fonts/README.md`。

**入口：** `src/main.cpp` — `extern "C" void app_main()`。`lib/` 下所有库模块均为纯 C，带 `extern "C"` 守卫。

**显示预算：** `lib/ui_limits/ui_limits.h` 是唯一来源，按内容展示时长和行情滚动节奏推导行情条数，并同步 JSON 解析上限、banner 字型表和 next 的 `size` 参数；当前为 20 条。需要省 RAM 时只改 `UI_STOCK_LIMIT`。

**`sdkconfig.esp32s3`** 为自动生成文件，禁止手动编辑。`sdkconfig.defaults` 是已提交的配置基准。

**构建边界：** `src/CMakeLists.txt` 显式注册入口、应用控制器和管理 API，`lib/*/CMakeLists.txt` 注册底层组件。关闭 PlatformIO LDF，避免重复编译；历史 `image_fetcher`、`rss_reader` 已删除，`lib/` 下只剩注册组件，`tools/check_firmware.py` 校验每个组件都真正进入构建。LVGL 位于唯一环境的 `.pio/libdeps/esp32s3/lvgl`，并校验版本。正式支持 PlatformIO 工作流；原生 `idf.py` 的资源生成和烧录尚未验收。

**运行所有权：** `app_controller` 是应用/UI 任务，独占 LVGL、字体、banner、解码及屏幕写入。`network_worker` 只返回数据，JPEG 缓冲通过结果队列移交，UI 渲染或丢弃后释放。所有请求携带 request ID；评分使用当前展示条目的显式 item ID。WiFi 操作由默认事件循环串行执行，对外只读快照。详见 `docs/firmware.md`。

**注意：** `platformio.ini` 中的 `build_unflags = -fuse-cxa-atexit` 是 ESP-IDF 所需的 C++ ABI 兼容性配置，禁止删除。

**TFT（ST7789）接线：** MOSI=GP2、SCLK=GPI1、CS=GPI5、DC=GPI4、RST=GPI3；交互使用板载 BOOT 键（GPIO0，内部上拉，下降沿中断）。

**板级配置：** TFT 接线、BOOT 键和板上 LED 等通用引脚定义集中于 `lib/board_config/`（纯头文件组件，按 `ui_limits` 方式注册）。板上 LED 接 GPIO48，由 `board_led` 组件固定拉低。

**配置：** Kconfig (`src/Kconfig`) 提供默认后端根地址；`CONFIG_DEVICE_ID` 留空时由芯片 MAC 生成唯一设备标识（`esp32s3-<12位hex>`），填写后作为显式覆盖。`app_config` 集中校验、迁移和保存用户配置，以 `config_v1` 单个 NVS 值承载 schema 1。管理页面保存后重启生效，active/saved 快照分开。固件版本 `CONFIG_FIRMWARE_VERSION=6` 仅作发布标识。已有完整 next URL 可识别则迁移，其他合法旧地址保留并在设置页提示修正；新结构配置损坏、旧配置非法或底层读取失败时一律保留原值、以默认无凭证配置开放配网入口，只有显式保存才覆盖，状态通过 `app_config_get_status()` 与 `/api/status` 的 `config_state` 暴露。

---

## 后端（Go）

```sh
cd backend
make build                                         # 自动注入 Git 版本并使用 CGO_ENABLED=0 编译
./bin/server --version                              # 查看版本和提交号
./bin/server --config config.yaml                   # 运行
go test ./...                                       # 测试（评分路由与轮播隔离）
go mod tidy                                         # 同步依赖
```

**后端版本：** `backend/Makefile` 使用 `git describe` 和 `git rev-parse` 自动生成版本与提交号，通过 `-ldflags` 注入 `internal/buildinfo`；管理页、`/admin/status.build` 和 `--version` 共用该信息。沿用仓库 `v*` 标签，CI 调用 `make version` 并传入 Docker 的 `VERSION`、`REVISION` 参数。详见 `backend/docs/versioning.md`。

**运行模式：** 同一程序通过 `mode: server`（默认）或 `mode: proxy` 运行。server 完全不抓取 RSS、文章和条目原图，负责持久化调度、入库与独立清理；proxy 主动通过带 Bearer 认证的 WebSocket 接收任务，上传处理后的 JPEG 并幂等上报结果，不需要公网入口。配置样例为 `backend/config.yaml`、`backend/config.proxy.yaml`，代理身份及明文 `token` 配置在 `openapi.proxies`；详细部署与消息协议见 `backend/docs/proxy.md`，HTTP 定义见 `backend/openapi.yaml`。单数据库只运行一个 server，可连接多个 proxy。`internal/fetcher` 仅由 proxy 调用，禁止在 server 增加上游抓取回退。任务链路按类型解耦：协议信封（`protocol.Task/Result`）承载公共字段，类型专属请求/结果放入 `payload`；proxy 在 hello 中声明可执行的 `capabilities`，server 按能力分配任务。新增任务类型只需在 `protocol` 定义 payload、在 proxy 侧 `fetcher.Register` 一个执行器、在 server 侧 `collector.kindHandlers` 注册一个处理器。

**API 接口：**
- `GET /v1/device/{device_id}/next?size=N` — 获取设备的下一条 RSS 内容（返回稳定 `item_id`，并按 `size` 附带轮换的实时行情 `stocks`，缺省 3 条）
- `POST /v1/item/{item_id}/rating` — 评分落库，同设备同条目覆盖为最新值，不推进 `current_item_id`
- `GET /v1/feeds` / `POST /v1/feeds` / `PATCH /v1/feeds/{id}` / `DELETE /v1/feeds/{id}` — 订阅源增删改查
- `POST /v1/feeds/{id}/cover` — multipart（`image` 字段）上传订阅源自定义封面；`DELETE` 同路径恢复按名称生成的默认封面
- `GET /nfc/{device_id}` — 重定向到当前条目的原始 URL
- `GET /metrics` — Prometheus 监控指标
- `GET /image/{id}.jpg` — 渲染条目图片；条目无图或下载失败时回退到订阅源封面
- `GET /image/feed/{id}.jpg` — 订阅源当前封面（自定义优先，否则按名称生成）
- `GET /admin/status` — 管理页概览数据：每个源的健康度、条目/NFC/评分/展示统计、近 14 天每日新增
- `GET /admin/feeds/{id}/items?limit=&offset=` — 单个订阅源的条目列表（管理页抽屉）
- `POST /admin/feeds/preview` — 新增订阅源前的真实抓取校验，返回源标题与样例条目
- `GET /admin/config` / `PUT /admin/config` — 管理页运行期配置，支持 `translation_enabled`、`interest_preferences` 和 `interest_threshold`；PUT 仅更新提交字段。
- `GET /admin/translation/status` / `POST /admin/translation/retry` — 标题翻译队列状态与手动解除失败冷却。
- `GET /admin/interest/status` / `POST /admin/interest/retry` / `POST /admin/interest/rescore` — 兴趣评分状态、恢复重试和显式重评。

**标题翻译：** `app_settings.translation_enabled` 默认关闭，管理页保存立即生效。翻译在**代理侧**执行：server 只维护待译队列（保留期内、需要翻译的标题），按批打包成 `translate` 任务交给在线代理，由能出网的代理调用翻译接口（Google 公开接口优先、MyMemory 兜底，无需 Key）；结果回写 `items.translated_title`；单条失败的错误和两分钟冷却时间分别持久化到 `translation_error`、`translation_retry_at`，冷却条目让出队列位置，整批失败则触发服务级冷却。管理页展示队列、最近成功、错误及重试时间，并支持手动重试。proxy 新条目提交后由 collector 通知翻译服务，翻译不阻塞采集确认。`next` 在开启且存在译文时返回译文，否则返回原标题；关闭后不再发起新翻译。任务类型与扩展示例见 `backend/docs/proxy.md`。

**兴趣过滤：** server 使用 OpenRouter 原生 Decisions API 调用 Jev（默认 `~typesafe/jev-latest`），密钥直接从 `interest.api_key` 配置读取，不进入管理页响应。订阅源 `interest_filter_enabled` 默认关闭；开启后基于原标题和全局偏好异步保存 0～5 小数分数、实际模型及任务状态。`next` 的新条目、轮播与历史兜底均只放行当前策略有效且达到阈值的条目，待评分、失败和旧策略结果不放行。改阈值不重评，改偏好或显式重评立即失效旧结果。无可推送内容返回 HTTP 204，固件保留画面、30 秒重试，不累计故障。详见 `backend/docs/interest.md`；启用前须先升级支持 204 的固件。

**管理页前端：** 源码在 `backend/admin-web/`（Vite + React + Ant Design + Recharts），构建产物提交到 `server/admin/static/` 并由 `go:embed` 打进二进制——Go 构建与 Docker 不需要 Node。改完前端需重新构建：

```sh
cd backend/admin-web && npm install && npm run build   # 输出到 ../server/admin/static
```

`POST /v1/feeds` 在 `enabled=true` 时会先通过在线 proxy 同步校验，解析失败返回 422，代理不可用返回 503、校验超时返回 504，失败不会入库；`enabled=false` 跳过校验。订阅源变更立即通知调度器，URL/启停变化递增采集版本使旧任务失效。`POST /admin/feeds/{id}/refresh` 手动刷新，`GET /admin/proxies` 查询节点。

**行情：** `config.yaml` 的 `stocks.symbols` 使用腾讯行情编号（`sh`/`sz`/`bj`/`hk`/`us` 前缀），后台按 `refresh_seconds`（默认 30 秒，最小 5 秒）拉取并缓存全部行情；next 按 `size`（缺省 3，最大 32）返回该设备的轮换窗口，拉取失败保留上一份，未配置或无数据时省略 `stocks` 字段。

**数据库：** 默认使用 SQLite，路径为 `/tmp/data/rss.db`（重启后不保留）。也支持通过 `config.yaml` 配置 `database.driver: mysql` 使用 MySQL。每次启动时执行 GORM AutoMigrate。

**订阅源去重：** `config.yaml` 中的订阅源仅在 URL 不存在时才插入，重复运行不会更新已有记录。如需强制重新插入，删除对应数据库行即可。

**数据库去重：** 新条目入库前统一去掉 URL 的锚点（`#` 及其后内容），按 `(feed_id, SHA256(清洗后URL))` 去重并保存清洗后的 URL；唯一索引支持幂等上报及 MySQL 长 URL。历史 URL 和已有哈希不自动改写，旧锚点重复记录需手动清理。迁移补齐缺失的历史哈希，遇到重复数据导致建索引失败时停止启动并保留原值，不自行删除或重编号条目。

**日志：** server 与 proxy 均保留正常日志输出，不再因 stderr 为 TTY 而静默。

---

## 代码规范

- 源文件中的注释统一使用**中文**，固件和后端均遵循此规范。
- `lib/` 下的库代码为**纯 C**；`main.cpp` 是唯一的 C++ 文件。

---

## 测试与 CI

- `CC=gcc python3 tools/run_host_tests.py --sanitize`：状态机、配置模型/迁移/保存失败、内容协议与传输故障测试；需要先安装固件依赖以提供同版 cJSON。
- `python3 tools/check_firmware.py`：单目标约束、分区与构建资源检查。
- `.github/workflows/firmware.yml`：仅构建 S3，运行主机测试与资源检查。
- 板级和长时间测试步骤见 `docs/firmware.md`；主机测试不能替代硬件验收。

---