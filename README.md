# OhMyPushBot

OhMyPushBot 是一个自托管的 Telegram 推送服务。机器人为每个聊天签发一个推送链接，脚本或监控系统向链接发送 HTTP POST，机器人就会把消息转发到对应的私聊或群聊。支持纯文本、Markdown 和 JSON，推送链接保存在 SQLite 中。

## 本地启动

1. 在 Telegram 的 `@BotFather` 创建一个测试机器人并取得 Bot Token。请为本地开发使用独立机器人，轮询模式启动时会清除该机器人已注册的 Webhook。
2. 在仓库根目录创建 `.env`，将 `your-bot-token` 替换为实际值。

   ```dotenv
   TELEGRAM_BOT_TOKEN=your-bot-token
   ```

3. 使用 Go 1.27.4 构建并启动。

   ```sh
   make build
   ./ohmypushbot
   ```

4. 在 Telegram 中向机器人发送 `/start`，复制返回的完整链接，在运行服务的机器上试发一条消息。

   ```sh
   PUSH_URL='http://127.0.0.1:8000/push/your-push-token'
   curl -i --data-binary '构建完成' "$PUSH_URL"
   ```

`/start` 会返回当前链接，首次使用时创建。`/revoke` 会立即作废旧链接并签发新链接。`/ping` 会回复 `Pong!`，可用来检查机器人是否能收发消息。持有链接的人都可以向对应聊天发消息，群聊里的机器人回复对群成员可见。

## 推送接口

向 `POST /push/{token}` 发送原始请求体。`silent` 和 `mark` 只检查参数是否存在，`?silent=false` 也会静默发送。

```sh
# 格式化 Markdown，并关闭通知声音
curl -i --data-binary '**发布完成**' "$PUSH_URL?mark&silent"

# 将 JSON 缩进后以代码块发送
curl -i -H 'Content-Type: application/json' \
  --data-binary '{"event":"deploy","status":"ok"}' "$PUSH_URL"
```

- 普通请求按纯文本发送。带 `mark` 时会转换为 Telegram MarkdownV2，遇到格式解析错误时回退到纯文本。
- `application/json` 和 `application/*+json` 请求体会自动格式化，无需 `mark`。过长的 JSON 预览会标明截断。无效 JSON 或超过 64 KiB 的请求体按普通文本规则处理，仍可使用 `mark`。

| 状态码 | 含义 |
| --- | --- |
| `202` | 已进入内存发送队列，响应体为空。Telegram 送达结果可查服务日志。 |
| `400` | 链接格式错误、请求体读取失败或内容为空。 |
| `401` | 链接不存在或已被撤销。 |
| `429` | 同一个 token 请求过于频繁。 |
| `502` | 暂时无法验证 token。 |
| `503` | 服务尚未就绪或发送队列已满。 |

`GET /` 返回 `302` 跳转到机器人。`GET /health` 返回 `server_time`（RFC 3339）和 `timestamp`（Unix 秒）。它用于检查 HTTP 服务是否响应。开启 Webhook 模式后，`POST /webhook` 由 Telegram 调用。

## 配置

| 配置 | 默认值或用途 |
| --- | --- |
| `TELEGRAM_BOT_TOKEN` | 本地开发使用的 Bot Token。生产 unit 优先读取名为 `telegram-bot-token` 的 systemd 凭据。 |
| `WEB_ADDR` | HTTP 监听地址，默认 `127.0.0.1:8000`。 |
| `PUSH_BASE_URL` | 机器人发出的链接所用的外部地址，默认从 `WEB_ADDR` 生成。启用 Webhook 时填公开的 HTTPS 地址。 |
| `WEBHOOK_ENABLED` | 默认关闭，使用长轮询。设为 `1` 自动注册 `${PUSH_BASE_URL}/webhook`。 |
| `SQLITE_PATH` | SQLite 文件路径。systemd 下默认在 `STATE_DIRECTORY` 中，直接运行时默认为当前目录下的 `ohmypushbot.db`。 |
| `APP_ENV` | 设为 `production` 时跳过加载 `.env`。示例 unit 已设置。 |

Webhook 使用独立的随机凭据，首次启动时自动保存到数据库旁的 `<数据库文件名>.webhook-secret`，后续启动会复用。升级和迁移时保留这个文件与 SQLite 数据库。

## 生产部署

示例 unit 使用 `DynamicUser=yes`。systemd 分配运行身份并管理 `/var/lib/ohmypushbot` 状态目录。新安装可用以下命令准备文件。

```sh
make release
sha256sum -c ohmypushbot.sha256
sudo install -m 0755 ohmypushbot /usr/local/bin/ohmypushbot
sudo install -d -m 0700 /etc/ohmypushbot
sudo touch /etc/ohmypushbot/telegram-bot-token
sudo chmod 0600 /etc/ohmypushbot/telegram-bot-token
sudoedit /etc/ohmypushbot/telegram-bot-token
sudo install -m 0644 systemd/ohmypushbot.service /etc/systemd/system/ohmypushbot.service
```

凭据文件仅写入 Bot Token。将 unit 里的 `PUSH_BASE_URL` 改为实际公开地址，并在需要时设置 `WEBHOOK_ENABLED=1`。用反向代理转发到 `WEB_ADDR`。启用访问日志时排除 `/push/*`，避免记录完整推送链接。配置可参考 [systemd unit](systemd/ohmypushbot.service) 和 [Caddy 示例](deploy/Caddyfile.example)。

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now ohmypushbot
sudo systemctl status ohmypushbot
curl -fsS http://127.0.0.1:8000/health
```

升级已有实例时，保留公开地址、Caddy 转发端口和 SQLite 数据，已有链接可继续使用。首次启用 DynamicUser 时，由 systemd 迁移状态目录并创建符号链接。备份、验证和回滚步骤见 [RELEASE.md](RELEASE.md)。

## 开发与测试

```sh
go test ./...
go test -race -tags=integration ./...
go vet -tags=integration ./...
```

集成测试使用模拟 Telegram API，无需真实 Bot Token。

## 许可证

[MIT](LICENSE)
