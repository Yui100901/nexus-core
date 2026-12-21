# 历史事件保留与分批归档

[retention.py](../scripts/retention.py) 与 [backup.py](../scripts/backup.py) 部署在同一目录，使用[备份手册](backup.md)中的 Python 环境和私有临时卷。默认只预览。建议先做整库备份，进入维护窗口并暂停其他写入，尤其是会自动清理过期预览的批量授权管理操作。先确认组织的保留期限和审计要求，再启用调度。

## 哪些记录可以归档

| 表 | 筛选规则 |
| --- | --- |
| `audit_log` | 仅限设备注册 `node.register`、会话恢复 `node.resume_device_session`、能力上报 `node_capability.report`。创建和更新时间都必须严格早于截止点，排除软删除行 |
| `license_cleanup_preview` | 截止点之前已过期的历史预览。只清理预览本身，不执行预览计划 |

不处理授权、绑定、续期幂等记录、撤销状态、会话、防重放、历史授权和其他审计。时间必须含时区。截止点本身、缺少时区或无法解析的记录均保留。截止点须为过去的 UTC 整秒。每次最多处理一批，先取审计再取预览，两表合计默认 200 条，允许 1 至 500 条。

## 预览与执行

下例仅用来展示命令。将实际库路径、截止时间和任务身份替换为经审定的配置。归档根目录应位于受信任的持久卷，权限 0700。另行保管独立随机的 32 字节归档密钥文件，权限 0600。严禁复用授权 HMAC 文件。

```bash
export TMPDIR=/srv/backup-work
db=/srv/nexus/data/nexus-core.db
before=2025-01-01T00:00:00Z
tool=/opt/nexus/scripts/retention.py
python3 "$tool" run --db "$db" --before "$before" --limit 200
```

核对 JSON 的 `counts` 和 `more`，前者仅表示本批两表各自的条数。每次执行都会根据截止点重新选择一批，预览不冻结行。需要执行时再单独运行以下命令。

```bash
python3 "$tool" run --db "$db" --before "$before" --limit 200 \
  --apply --operator history-scheduler \
  --key-file /srv/backup-keys/history --dest /srv/history
```

- 脚本先把选中行和批次信息写入小型 SQLite，使用与备份相同的 AES-256-GCM 分卷流程加密。解密读回、整库完整性检查、逐列核对、文件和目录同步全部完成后才开启源库写事务。
- 事务内逐行复核原始数据，删除后写入一条 `maintenance.history_archive` 审计，包含任务身份、截止时间、批次目录编号和记录数。用 `GET /audit-logs?resource_type=maintenance&action=history_archive` 核对。脚本退出码非零时需检查原因，禁止将归档文件存在视为删除成功。
- 多个任务竞争、候选内容变化或审计写入失败会中止整个数据库事务。已落盘的加密档案不会被回滚，作为未确认档案保留。若发生断电或任务被终止，先查数据库审计再决定是否重跑。重复执行仅选择仍存在的合格行。没有候选时返回 `applied=false`，不会再产生空档案或审计。
- 将已确认目录完整复制到异地，并单独保管密钥和批次记录。脚本不自动删除归档，也不压缩或清空当前库。SQLite 通常会复用释放的页面，文件大小未必立刻缩小。

## 调度

将执行命令及路径配置放入受限的 `/opt/nexus/run-retention`，使用 `#!/bin/sh` 和 `set -eu`。例如已批准保留 365 天时，可在该脚本中用 GNU date 计算 `before=$(date -u -d '365 days ago' '+%Y-%m-%dT%H:%M:%SZ')`。指定虚拟环境中解释器的绝对路径。在本机用户 crontab 内与整库备份共用锁，避免两个任务重叠。

```cron
40 3 * * * /usr/bin/flock -n /srv/backup-work/job.lock /opt/nexus/run-retention
```

监控非零退出和 `more=true` 积压。每次仍只处理一批，根据实际增长量调整维护频率和批量大小。调度账号应专用，参数中的 `operator` 为运维填写的任务标识，并非身份认证。

## 提取归档

将 `ARCHIVE` 设为含 `history.nxb` 的完整目录，保留原批次目录名。恢复到新的隔离目录，避免与在线服务共用路径。

```bash
python3 "$tool" verify --archive "$ARCHIVE" --key-file /srv/backup-keys/history
python3 "$tool" restore --archive "$ARCHIVE" --key-file /srv/backup-keys/history --out /srv/history-review
```

`/srv/history-review/history.db` 是只用于历史查询的明文文件，包含 `history_v1` 批次信息和两张历史表。请以只读方式打开，核实情况后按敏感资料管理。不会改写在线库、重放预览或覆盖已有目录。需要完整业务恢复时使用[整库隔离恢复流程](backup.md)。

通过 `python3 -B scripts/test_retention.py --service ./bin/nexus-core` 在临时库上复测临界时间、审计、重复执行、混合批次、归档损坏、事务回滚和受保护记录。
