# OhMyPushBot 代码导航

项目是单进程 Go 服务，使用 Gin、`go-telegram/bot` 和 GORM + SQLite。HTTP 推送和 Telegram 更新是两个入口，共用 token 存储与 Telegram 发送限流。

## 按任务定位

| 要修改的行为 | 首先看 | 对应测试 |
| --- | --- | --- |
| 启动、关闭、路由、轮询与 Webhook 切换 | [main.go](../main.go)、[app.go](../internal/app/app.go) 的 `run` / `newRouter` | [app_integration_test.go](../internal/app/app_integration_test.go)（`integration` 标签） |
| 推送 HTTP 状态、token 携带方式、请求体、健康检查 | [handlers.go](../internal/httpapi/handlers.go) 的 `PushHandler` / `HealthHandler` | [handlers_test.go](../internal/httpapi/handlers_test.go) |
| 链接停用与恢复 | [store.go](../internal/store/store.go) 的 `DisableChatTokens`、[delivery.go](../internal/telegram/delivery.go) 的 `ForbiddenChatError`，调用方在 [app.go](../internal/app/app.go) | [store_test.go](../internal/store/store_test.go)、[delivery_test.go](../internal/telegram/delivery_test.go)、[handlers_test.go](../internal/httpapi/handlers_test.go) |
| `/metrics` 采集与 HTTP 请求统计 | [metrics.go](../internal/app/metrics.go)、[ginlogger.go](../internal/app/ginlogger.go)、[Caddy 示例](../deploy/Caddyfile.example) | [metrics_test.go](../internal/app/metrics_test.go) |
| 按推送 token 的入口限流 | [limiter.go](../internal/limiter/limiter.go) 的 `LRULimiter.Allow` | [limiter_test.go](../internal/limiter/limiter_test.go) |
| Markdown、表格、引用、JSON 预览 | [markup.go](../internal/telegram/markup.go)、[markup_blocks.go](../internal/telegram/markup_blocks.go)、[json.go](../internal/telegram/json.go) | [markup_test.go](../internal/telegram/markup_test.go)、[json_test.go](../internal/telegram/json_test.go) |
| 队列容量、同一聊天的发送顺序、停机排空 | [sender.go](../internal/telegram/sender.go) 的 `Sender` | [sender_test.go](../internal/telegram/sender_test.go) |
| Telegram 发送限速、重试、格式降级 | [delivery.go](../internal/telegram/delivery.go) 的 `Delivery` | [delivery_test.go](../internal/telegram/delivery_test.go) |
| Telegram 命令与 Webhook 鉴权 | [handler.go](../internal/telegram/handler.go) 的 `CommandHandler`、[webhook.go](../internal/telegram/webhook.go) | [handler_test.go](../internal/telegram/handler_test.go)、[webhook_test.go](../internal/telegram/webhook_test.go) |
| 群聊命令的管理员限制、成员只读查询 | [admin.go](../internal/telegram/admin.go) 的 `adminGate`、[store.go](../internal/store/store.go) 的 `FindChatLink` | [admin_test.go](../internal/telegram/admin_test.go)、[handler_test.go](../internal/telegram/handler_test.go)、[store_test.go](../internal/store/store_test.go) |
| token 编码、签发、撤销、查找与缓存 | [store.go](../internal/store/store.go) 的 `PushToken` / `Store` | [store_test.go](../internal/store/store_test.go) |
| 链接最近使用时间、批量写入与停机刷盘 | [token_usage.go](../internal/store/token_usage.go)、[app.go](../internal/app/app.go) 的 `flushTokenUsage` | [token_usage_test.go](../internal/store/token_usage_test.go)、[app_integration_test.go](../internal/app/app_integration_test.go) |
| 群升级导致 chat ID 变化 | [chat_migration.go](../internal/store/chat_migration.go) 的 `RecordChatMigration`，调用方在 `handler.go` 和 `delivery.go` | [chat_migration_test.go](../internal/store/chat_migration_test.go)、`handler_test.go`、`delivery_test.go` |
| 配置、部署、凭据与日志 | [config.go](../internal/config/config.go)、[ginlogger.go](../internal/app/ginlogger.go)、[secure/](../internal/secure/)、[systemd unit](../systemd/ohmypushbot.service)、[Caddy 示例](../deploy/Caddyfile.example) | [config_test.go](../internal/config/config_test.go)、[ginlogger_test.go](../internal/app/ginlogger_test.go)、[app_test.go](../internal/app/app_test.go) |

## 启动和 Telegram 更新

- 生产服务器统一配置 `WEBHOOK_ENABLED=1`。长轮询仅用于本地调试，其更新确认语义只影响调试流程。
- `main` 在 Unix 上先设置进程 umask，`APP_ENV=production` 时跳过 `.env`。`config.Load` 优先用 systemd 的 `telegram-bot-token` 凭据文件，文件不存在时使用 `TELEGRAM_BOT_TOKEN`。数据库路径优先读 `SQLITE_PATH`，否则取 `STATE_DIRECTORY` 的第一项，缺省时使用当前目录。
- `app.run` 打开 SQLite，调用 `GetMe` 取得 bot 用户名，再启动 HTTP 服务。Webhook 模式要求 `PUSH_BASE_URL` 为 HTTPS，注册 `${PUSH_BASE_URL}/webhook`。轮询模式会先清除 Telegram 端已有的 Webhook。两种模式都只订阅 `message` 更新并调用同一个 `CommandHandler`。
- `newRouter` 在 Telegram 初始化完成前给推送返回 `503`。`GET /` 跳转到 Telegram bot，`GET /health` 返回服务端时间，可在推送就绪前响应。正常退出时先关闭 HTTP，再刷写最近使用时间并排空发送队列，最后关闭 SQLite。
- `GET /metrics` 提供每个路由器独立的 `expvar` JSON，读取内存统计和构建 revision。HTTP 计数使用固定路由模板（含 `/push` 与 `/push/:token`），不累计采集请求本身。Caddy 示例只让采集器从本机直连读取该端点。`build.revision` 来自 `internal/version`，由 `make build` 经 `-ldflags -X` 注入 `git describe` 的结果。
- Webhook 路由只在启用时挂载。独立凭据持久化在数据库旁的 `.webhook-secret` 文件中。`WebhookHandler` 校验 Telegram secret header，限制请求体为 1 MiB，并同步处理 update。持久化失败返回 `503`，可由 Telegram 重投。命令回复发送失败只记录分类日志，已提交的状态仍有效。

## HTTP 推送与发送

1. `PushHandler` 从路径参数、`?token=` 查询参数或 `Authorization: Bearer` 请求头取得 `PushToken`，按此顺序取第一个，`/push` 与 `/push/:token` 两个路由共享同一 handler 与限流器。`Store.ResolveChatID` 返回目标与状态：格式正确但未知的 token 返回 `401`；停用 token 返回 `410`，并和有效 token 一样按普通或静默分别限流。缓存未命中时，同一个 token 的并发请求用 `singleflight` 共享查询，单个请求可独立取消等待。最多允许 8 个查询同时查库或等待 SQLite 连接，超额返回 `503`。读取请求体前，按 token 和 Unix 秒限流，每桶允许一次，限流器容量统一取 `httpapi.PushLimiterCapacity`；格式正确但未知的 token 也有独立限流器。
2. 请求体最多保留 64 KiB。JSON 媒体类型（`application/json` 或 `application/*+json`）在内容有效且未超限时优先走 `FormatJSON`，生成缩进预览和 MarkdownV2 代码块。无效或超限的 JSON 按文本处理。文本在 `truncatePushText` 限为 3000 rune，`mark` 存在时交给 `SmartConvert`，`silent` 存在时关闭通知声音。参数只检查是否存在。
3. `Sender.Enqueue` 成功后返回空响应 `202`，表示任务已进入内存队列。全局最多等待 1024 条，每个入队 chat ID 最多等待 32 条，其中全局最后 128 个位置和每个 chat ID 的最后 8 个位置专供普通推送。达到相应上限或队列已关闭时返回 `503`。两个 worker 优先选择已就绪的普通推送，其中一个专门处理普通推送。同一优先级按入队 chat ID 保持顺序，每个 ID 同时最多一个在途任务。群迁移重试可能改投新 ID，旧 ID 和新 ID 的任务各自排队。停机排空受超时限制，待发任务可能被丢弃。
4. 推送和命令回复共享 `Delivery` 的 bot 全局发送间隔、按 chat ID 的间隔及 Telegram `429` 冷却。普通推送从入队起最多有 1 分钟，排队超时计入 `expired`。静默推送从出队起计算 30 秒发送时限。收到明确的 Telegram 限流响应时在时限内重试一次。格式相关的 `400` 可触发 Markdown 转换或回退到 `SendJob.PlainText`，纯文本发送前按 4096 个 UTF-16 单元限制。单次 Telegram API 调用也有独立超时。

`SendJob` 在入队时已保存目标 chat ID 和消息内容。撤销 token 会影响后续查找，已入队任务仍可发送。队列、限流、缓存和计数均在当前进程内。运行时每分钟及退出时记录 token 查找和发送计数，包括 `token_lookup_rejected`、`rejected_queue_full` 和 `rejected_chat_limit`。

成功入队后，`RecordTokenUse` 在内存中按 token 保留最新 Unix 秒，最多暂存 4096 个不同的 token。`app.run` 每 30 秒刷新一次，并在停机时再尝试一次。每次刷新最多等待 3 秒，每批最多 128 条，由一条 SQL 原子提交。定时刷新遇到 SQLite 繁忙或超时时，未提交的记录在缓冲有空间的情况下合并回去，每条记录最多重试一次。字段 `push_tokens.last_used_at` 可空，只更新仍存在的 token，时间只增不减。轮换时清空该字段，同一 token 的群迁移保留使用时间。日志记录刷盘行数、耗时及 `token_usage_dropped`、`token_usage_failed` 和 `token_usage_retried`，HTTP 请求日志也包含耗时。

## Token 生命周期与群迁移

- `PushToken` 是随机的 8 字节值，数据库中为 BLOB，链接中为无填充的 URL-safe Base64。`Store.Open` 用现有的 `push_tokens` 表并自动迁移本项目的模型。测试覆盖从旧表结构打开数据库。
- `/start` 用 `GetOrCreateToken` 返回当前链接，首次使用才签发，返回的链接为 `/push?token=` 形式并附 Bearer 请求头用法，同时清除该聊天的停用状态。`/revoke` 用 `RotateToken` 生成新链接，轮换与按 Telegram update ID 写入的去重记录在同一事务内提交，记录保留 48 小时，轮换同时把 `disabled_at` 置空。`/ping` 回复 `Pong!`。`/help` 列出全部命令和推送用法。命令可带 `@bot_username`，发给其他 bot 的命令会被忽略。
- 私聊中发送者可自行执行 `/start` 和 `/revoke`；非私聊聊天两者仅限管理员。`adminGate` 先用 `sender_chat` 等于聊天本身识别匿名管理员，其余情况查该聊天的管理员列表：命中 `adminGate` 的按聊天缓存（LRU 4096，TTL 60 秒）时直接比对用户 ID，未命中则带 `apiTimeout` 调用 `getChatAdministrators`，仅 `creator` 和 `administrator` 计入，`singleflight` 合并同聊天的并发拉取，失败结果不缓存。管理员判定最多滞后一个 TTL（新晋管理员可能被拒、刚降级的管理员在窗口内仍可操作），重试即可。查询失败按普通成员处理并记录分类日志。普通成员的 `/start` 走 `Store.FindChatLink` 只读返回已有链接（含停用状态与对应提示，遵循群迁移映射），无链接时提示需要管理员创建；普通成员的 `/revoke` 只回复拒绝消息，不轮换链接。
- 回滚到尚未支持 `last_used_at` 的版本时，该版本轮换链接会保留行里的旧时间。以后再次升级时，这些链接的最近使用时间可能仍显示轮换前的值，直到新链接收到推送。
- `ResolveChatID` 只缓存命中结果，LRU 容量为 4096，固定 TTL 为 5 秒。查询与撤销、迁移共用 `tokenMu`。写操作提交后清空缓存并切换 `singleflight` 组，保证后来的查找不会复用写入前的结果。
- 迁移可从 Telegram 服务消息触发，也可由推送收到明确的迁移响应触发。后者写入映射后向新 chat ID 重发一次。旧 ID 的别名集中指向最终 chat ID。若新群已有链接，两份链接都有效。若新群没有链接，尽可能把原 token 行移到新 ID。群聊执行 `/revoke` 时会同时撤销迁移别名的链接。相关测试覆盖旧版本读写迁移后数据库的兼容行为。
- 推送收到明确的 forbidden 拒绝（bot 被移出聊天或被用户屏蔽）时，`Delivery.SendPush` 返回携带实际失败 chat ID 的 `ForbiddenChatError`，`app.run` 调用 `Store.DisableChatTokens` 把解析到该聊天的所有 token 行写入 `disabled_at` 并清空查找缓存，群迁移别名指向的行同样处理。停用后的推送直接返回 `410`。`/start` 清除停用状态（群聊中仅管理员可执行，普通成员只能查看），`/revoke` 签发的新链接也不停用。命令回复失败不触发停用。回滚到不支持 `disabled_at` 的版本时，该版本轮换不会重置停用状态，再次升级后这些链接保持停用，直到用户执行 `/start`。

## 验证与部署入口

- 日常测试用 `go test ./...`，也可按表中对应包缩小范围。端到端验证用 `go test -race -tags=integration ./...`，应用集成测试注入模拟 Telegram HTTP transport，无需真实凭据。静态检查用 `go vet -tags=integration ./...`。
- Go 版本以 [go.mod](../go.mod) 为准。[Makefile](../Makefile) 的 `make build` 生成 `ohmypushbot`，并把 `git describe --tags --always --dirty` 注入 `internal/version.Revision`；`make release` 另生成构建信息和 SHA-256 校验文件。部署、备份和回滚见 [RELEASE.md](../RELEASE.md)。
- 推送 URL 自身是凭据。应用日志记录 Gin 路由模板和经过分类的 Telegram 错误，Caddy 示例跳过 `/push/*` 访问日志。改动日志时保持这个边界。SQLite 文件及 WAL/SHM 文件使用 `0600` 权限。
