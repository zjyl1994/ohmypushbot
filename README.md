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
   PUSH_URL='http://127.0.0.1:8000/push?token=your-push-token'
   curl -i --data-binary '构建完成' "$PUSH_URL"
   ```

`/start` 会返回当前链接，首次使用时创建，也能恢复被停用的链接。`/revoke` 会立即作废旧链接并签发新链接。私聊中可以自行执行这两个命令；群聊中创建、轮换和恢复仅限群管理员，普通成员的 `/start` 只能查看已有链接。如果轮换后没收到回复，可以在同一聊天发送 `/start` 找回当前链接。`/ping` 会回复 `Pong!`，可用来检查机器人是否能收发消息。`/help` 会列出全部命令和推送用法。持有链接的人都可以向对应聊天发消息，群聊里的机器人回复对群成员可见。

## 推送接口

向 `POST /push` 发送原始请求体。`silent` 和 `mark` 只检查参数是否存在，`?silent=false` 也会静默发送。token 有三种携带方式，机器人签发的链接使用 `?token=` 形式：

```sh
# 机器人签发的链接形式；$PUSH_URL 已含 ?token=，追加参数用 &
curl -i --data-binary '**发布完成**' "$PUSH_URL&mark&silent"

# 等价的请求头形式，避免凭据出现在 URL 中
curl -i -H 'Authorization: Bearer your-push-token' \
  --data-binary '**发布完成**' http://127.0.0.1:8000/push

# 旧版本签发的路径形式继续有效
curl -i --data-binary '构建完成' http://127.0.0.1:8000/push/your-push-token

# 将 JSON 缩进后以代码块发送
curl -i -H 'Content-Type: application/json' \
  --data-binary '{"event":"deploy","status":"ok"}' "$PUSH_URL"
```

多种携带方式同时出现时，按路径、`?token=`、`Authorization` 请求头的顺序取第一个。

普通推送优先发送，入队后有 1 分钟的排队和发送总时限。带 `silent` 的推送使用较低优先级，可以等待更久。已开始发送的消息和 Telegram 限流仍可能影响后续消息的送达时间。

- 普通请求按纯文本发送。带 `mark` 时会转换为 Telegram MarkdownV2，遇到格式解析错误时回退到纯文本。
- `application/json` 和 `application/*+json` 请求体会自动格式化，无需 `mark`。过长的 JSON 预览会标明截断。无效 JSON 或超过 64 KiB 的请求体按普通文本规则处理，仍可使用 `mark`。

| 状态码 | 含义 |
| --- | --- |
| `202` | 已进入内存发送队列，响应体为空。Telegram 送达结果可查服务日志。 |
| `400` | 缺少 token、链接格式错误、请求体读取失败或内容为空。 |
| `401` | 链接不存在或已被撤销。 |
| `410` | 链接已停用：机器人被移出对应聊天或被用户屏蔽。接收方向机器人发送 `/start` 可恢复链接（群聊中需管理员执行）。 |
| `429` | 同一个 token 请求过于频繁。普通和静默推送分别限流。 |
| `502` | 暂时无法验证 token。 |
| `503` | 服务尚未就绪、token 查找繁忙、全局队列已满或当前聊天的待发消息达到上限。 |

机器人被踢出群聊或被用户屏蔽后，对应链接会在 Telegram 明确拒绝发送时自动停用，之后的推送立即返回 `410`，不再进入发送队列。接收方在聊天中重新向机器人发送 `/start` 即可恢复链接（群聊中需管理员执行），`/revoke` 签发的新链接也不会处于停用状态。

`GET /` 返回 `302` 跳转到机器人。`GET /health` 返回 `server_time`（RFC 3339）和 `timestamp`（Unix 秒）。它用于检查 HTTP 服务是否响应。开启 Webhook 模式后，`POST /webhook` 由 Telegram 调用。

服务在推送成功入队时记录链接的最近使用时间，约每 30 秒批量写入 SQLite 的 `push_tokens.last_used_at`（Unix 秒）。新链接的值为空。进程异常退出、统计缓冲满或写入失败时，部分最近使用记录可能丢失。

## 指标采集

`GET /metrics` 在 `WEB_ADDR` 上提供 Go `expvar` JSON，可以从服务所在机器查询。

```sh
curl -fsS http://127.0.0.1:8000/metrics
```

`ready` 为 `1` 时可以接收推送。`build.revision` 是构建时通过 `make build` 注入的 Git 版本描述，可用来核对运行中的进程。`push` 包含队列深度、最老消息等待时间、送达、失败、过期和拒绝次数。`token_lookup` 与 `token_usage` 包含查库、缓存及刷盘统计。`http` 以路由模板分组，包含请求数、各状态码次数和累计处理秒数。`*_total` 是进程启动以来的累计值，服务重启后归零。

Telegraf 可以通过 HTTP 输入采集 JSON。生产 Caddy 示例从公网屏蔽 `/metrics`，采集器应访问本机监听地址。已有反向代理可以同步这条规则。[Telegraf JSON 采集说明](https://docs.influxdata.com/telegraf/v1/data_formats/input/json/) · [Caddy 示例](deploy/Caddyfile.example)

```toml
[[inputs.http]]
  urls = ["http://127.0.0.1:8000/metrics"]
  name_override = "ohmypushbot"
  data_format = "json"
```

## 配置

| 配置 | 默认值或用途 |
| --- | --- |
| `TELEGRAM_BOT_TOKEN` | 本地开发使用的 Bot Token。生产 unit 优先读取名为 `telegram-bot-token` 的 systemd 凭据。 |
| `WEB_ADDR` | HTTP 监听地址，默认 `127.0.0.1:8000`。 |
| `PUSH_BASE_URL` | 机器人发出的链接所用的外部地址，默认从 `WEB_ADDR` 生成。启用 Webhook 时填公开的 HTTPS 地址。 |
| `WEBHOOK_ENABLED` | 本地调试默认关闭，使用长轮询。生产设为 `1`，自动注册 `${PUSH_BASE_URL}/webhook`。 |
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

凭据文件仅写入 Bot Token。生产服务器统一使用 Webhook，在 unit 中设置 `WEBHOOK_ENABLED=1`，并将 `PUSH_BASE_URL` 设为公开的 HTTPS 地址。用反向代理转发到 `WEB_ADDR`。启用访问日志时排除 `/push/*`，避免记录完整推送链接。配置可参考 [systemd unit](systemd/ohmypushbot.service) 和 [Caddy 示例](deploy/Caddyfile.example)。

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
