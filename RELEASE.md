# 发布和回滚

## 构建

从准备部署的干净 Git 提交运行以下命令。集成测试使用本机监听和模拟 Telegram，不会访问生产机器人。构建目标使用 `go1.27.4`，`go.mod` 也声明了该工具链。

```sh
go test -race -tags=integration ./...
go vet -tags=integration ./...
govulncheck ./...
make release
sha256sum -c ohmypushbot.sha256
go version -m ohmypushbot
```

保留二进制、`ohmypushbot.sha256` 和 `ohmypushbot.buildinfo`。构建信息中的 `vcs.revision` 用于核对部署版本，`go version -m` 的第一行用于核对 Go 版本。`make build` 同时把 `git describe` 的结果注入 `internal/version.Revision`，部署后可在 `/metrics` 的 `build.revision` 字段核对运行中进程。默认构建保留可直接读取的 Go 构建信息。需要 UPX 的独立产物可用 `make compress`，校验值应在压缩后重新生成。

## 生产切换

生产服务器使用 Webhook，部署时确认 `WEBHOOK_ENABLED=1` 和公开的 HTTPS `PUSH_BASE_URL`。长轮询仅用于本地调试。

保持现有 Caddy 转发、监听地址、公开域名和 SQLite 路径。旧回调曾在 URL 中携带 Bot Token。首次切换到固定 `/webhook` 时，为同一个机器人轮换 Bot Token，把新凭据配置为 systemd 的 `telegram-bot-token`，并从 unit 中移除旧的明文环境变量。参考 [systemd 示例](systemd/ohmypushbot.service)。

unit 使用 systemd 的 `DynamicUser=yes`：启动时自动分配临时 UID/GID，停止时释放，不需要 `useradd` 或手工创建用户。`StateDirectory=ohmypushbot` 会放在 `/var/lib/private/ohmypushbot` 并通过符号链接暴露为 `/var/lib/ohmypushbot`，避免动态 UID 复用带来的越权访问。

现有实例切换时，先备份 unit、二进制和数据，保持当前 `WEB_ADDR`、`PUSH_BASE_URL` 和 `WEBHOOK_ENABLED`。停止旧服务后确认 `/var/lib/private/ohmypushbot` 没有冲突，并将原状态目录留在 `/var/lib/ohmypushbot`。用新 unit 启动时，systemd 会迁移目录并创建符号链接，SQLite sidecar 和 webhook secret 随目录保留。保留旧状态目录权限记录，便于回滚。

保护 Bot Token 源文件的命令如下。

```sh
install -d -m 0700 -o root -g root /etc/ohmypushbot
touch /etc/ohmypushbot/telegram-bot-token
chown root:root /etc/ohmypushbot/telegram-bot-token
chmod 0600 /etc/ohmypushbot/telegram-bot-token
# 把新的 Bot Token 写入该文件；不要放进 Environment= 或 .env
```

unit 已设置 `UMask=0077` 和 `StateDirectoryMode=0700`，服务启动时还会把 SQLite 数据库及其 WAL/SHM 文件权限收紧为 0600。不要用 `WEB_ADDR=0.0.0.0:8000` 绕过 Caddy 直接暴露服务。

推送链接中的 token 是长期 bearer 凭据。启用 Caddy access log 后会记录完整 URI，应对 `/push/*` 跳过日志，或至少确保日志文件为 0600 且不发送到第三方日志平台。群聊中 `/start` 返回的链接对所有群成员可见，任何持有链接的人都能向该群推送；如果不可接受，只在私聊发放链接，或发现泄露后立即 `/revoke`（群聊中需管理员执行）。参考 [Caddy 示例](deploy/Caddyfile.example)：

```caddyfile
push.example.com {
	log {
		output file /var/log/caddy/ohmypushbot-access.log {
			mode 0600
		}
	}
	@push path /push /push/*
	log_skip @push
	respond /metrics 404
	reverse_proxy 127.0.0.1:8000
}
```

`/health` 保留 `server_time` 和 `timestamp` 两个字段。指标采集器可在本机请求 `http://127.0.0.1:8000/metrics`。部署前确认旧日志里没有推送 token；如果发现泄露，让对应用户在机器人里执行 `/revoke` 轮换链接（群聊链接需该群管理员执行）。

用 SQLite 的备份 API 做一致性副本，包含已经提交到 WAL 的数据。下面的命令默认以生产数据库路径为源。执行前替换目标备份路径，确认目标目录权限，并使用新的文件名。

```sh
python3 - /var/lib/ohmypushbot/ohmypushbot.db /var/backups/ohmypushbot/pre-release.db <<'PY'
import os
import pathlib
import sqlite3
import sys

os.umask(0o077)
source_path, backup_path = map(pathlib.Path, sys.argv[1:])
fd = os.open(backup_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
os.close(fd)
with sqlite3.connect(source_path.resolve().as_uri() + "?mode=ro", uri=True) as source:
    with sqlite3.connect(backup_path) as backup:
        source.backup(backup)
        if backup.execute("PRAGMA integrity_check").fetchone() != ("ok",):
            raise RuntimeError("SQLite backup integrity check failed")
PY
```

部署后确认服务注册了固定回调，通过 `/health` 检查监听，再用专门的测试链接发一条消息，核对空 `202` 和实际收信。检查周期日志里的 `accepted`、`delivered`、`failed`、`rejected`、`dropped` 和积压时间。日志统计自进程启动起累计，`delivered` 表示 Telegram API 确认接收这条消息。

## 回滚

优先回到备好且支持固定 `/webhook` 的二进制，沿用现有 SQLite 文件和新 Bot Token。启动时新增的迁移表与原有 `push_tokens` 表兼容，回滚前用数据库副本验证目标二进制能读写。

普通群迁移时，如果超级群尚无链接，服务把原 token 记录移到新 chat ID，旧版可直接读取。若两个 chat ID 各有链接，则用映射保留两条链接；这类数据库应回滚到同样支持群迁移映射的版本，否则旧群链接会失去路由。已写入的群迁移和新签发的链接应优先通过沿用当前数据库保留。恢复旧备份会丢失备份后提交的变更，只在明确需要恢复数据且服务已停止时执行。
