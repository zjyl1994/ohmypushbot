# 发布和回滚

## 构建

从准备部署的干净 Git 提交运行以下命令。集成测试使用本机监听和模拟 Telegram，不会访问生产机器人。

```sh
go test -race -tags=integration ./...
go vet -tags=integration ./...
make release
sha256sum -c ohmypushbot.sha256
go version -m ohmypushbot
```

保留二进制、`ohmypushbot.sha256` 和 `ohmypushbot.buildinfo`。构建信息中的 `vcs.revision` 用于核对部署版本。默认构建保留可直接读取的 Go 构建信息。需要 UPX 的独立产物可用 `make compress`，校验值应在压缩后重新生成。

## 生产切换

保持现有 Caddy 转发、监听地址、公开域名和 SQLite 路径。旧回调曾在 URL 中携带 Bot Token。首次切换到固定 `/webhook` 时，为同一个机器人轮换 Bot Token，把新凭据配置为 systemd 的 `telegram-bot-token`，并从 unit 中移除旧的明文环境变量。参考 [systemd 示例](systemd/ohmypushbot.service)。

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
