# OhMyPushBot

这是一个 Go 服务，将 `POST /push/:token` 的请求体异步转发到对应的 Telegram 聊天。Telegram 命令负责签发、撤销和检查推送链接，SQLite 保存链接与聊天的映射。

生产服务器统一使用 Webhook（`WEBHOOK_ENABLED=1`）。长轮询仅用于本地调试，应使用独立的测试机器人。评估生产行为时，以 Webhook 路径为准。

按任务查阅[代码导航](docs/agent-guide.md#按任务定位)，再读取相关实现和测试。指南记录了请求链路、消息格式回退、token 生命周期和群迁移的兼容行为。修改这些行为时，同步更新指南中受影响的段落。

- [README.md](README.md) 提供公开接口、配置和本地使用说明。
- [RELEASE.md](RELEASE.md) 提供部署、备份与回滚步骤。
- 日常验证用 `go test ./...`。涉及启动、路由或 Telegram 端到端流程时，可用 `go test -race -tags=integration ./...`，测试使用模拟 Telegram API。
