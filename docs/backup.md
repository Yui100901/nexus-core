# 单机 SQLite 加密备份与隔离恢复

[backup.py](../scripts/backup.py) 适用于同机 Linux 文件库，依赖 Python 3.10+ 和 `cryptography`。在专用虚拟环境安装并锁定已验证的依赖版本。以下命令以非特权备份账户运行。该账户需要读取数据库、WAL、共享内存及配套密钥。确保服务与备份账户使用同一组实际路径。

## 准备

- 只在首次建立新的备份密钥时执行生成命令。先建立可信、私有的目录。备份密钥是独立的 32 字节随机文件，不能使用 License HMAC 密钥。将它另存到独立密钥保管系统，记录适用的快照范围。丢失后无法解密。
- 将 `TMPDIR` 放在独立、受保护且加密的本地卷。快照与验证阶段会在临时私有目录生成明文，正常退出会清除。异常退出后检查并清理残留。输出和临时目录各预留至少一份数据库空间，另为线上 WAL 增长和密钥留余量。禁止将密钥、临时目录或归档放在站点或代码树中。
- 复制到异地时仅同步成功发布的完整快照目录，并独立保管各卷及备份密钥。受信任的备份系统另行保存最新快照编号、时间和对应版本，防止误用较旧的完整快照。

```bash
umask 077
install -d -m 700 /srv/backup-keys /srv/backup-work /srv/archives
python3 -c 'import os; open("/srv/backup-keys/master", "xb").write(os.urandom(32))'
```

## 创建和调度

```bash
export TMPDIR=/srv/backup-work
python3 /opt/nexus/scripts/backup.py create \
  --db /srv/nexus/data/nexus-core.db \
  --hmac-file /srv/nexus/data/license-hmac.key \
  --access-dir /srv/nexus/data/access-keys \
  --key-file /srv/backup-keys/master --dest /srv/archives
```

按部署情况替换实际路径和解释器。将上面的命令保存为备份账户拥有的可执行脚本 `/opt/nexus/run-backup`，以 `#!/bin/sh` 和 `set -eu` 开头。用户 crontab 示例每天 02:20 运行，使用本机时区。

```cron
20 2 * * * /usr/bin/flock -n /srv/backup-work/job.lock /opt/nexus/run-backup
```

脚本使用 SQLite 在线备份接口，包含快照时已提交的 WAL 数据。默认复制超时 300 秒，可设 `--timeout`。每次只包含当前快照所引用的应用私钥，轮换前的快照需另行保留。数据库、HMAC、每个应用的密钥各自以 AES-256-GCM 加密，独立随机 nonce，认证版本、组编号和卷名。单卷限制为 64 GiB 减 32 字节。

创建时会实际解密验证，检查 SQLite 完整性和外键、HMAC 校验标识、每个应用的两把 P-256 私钥是否匹配公开配置。成功后才在目标目录发布，标准输出 JSON 中的 `snapshot` 是新目录名。监控非零退出码、连续错过计划和异地同步失败，不采集凭据。忽略未发布的 `.partial-*`。脚本不会删除旧快照。定期从异地取回完整快照做隔离恢复。

## 验证和恢复

将 `SNAPSHOT` 设置成要验证的已发布目录的绝对路径。私有文件权限使用 0600，目录使用 0700。先在隔离主机执行，恢复目录必须不存在。

```bash
export TMPDIR=/srv/backup-work
python3 /opt/nexus/scripts/backup.py verify --snapshot "$SNAPSHOT" --key-file /srv/backup-keys/master
python3 /opt/nexus/scripts/backup.py restore --snapshot "$SNAPSHOT" --key-file /srv/backup-keys/master --out /srv/restore-drill
```

恢复成功后检查 `/srv/restore-drill/data/` 中的 `nexus-core.db`、`license-hmac.key` 和 `access-keys/`。不修改原备份。配置、管理员令牌、TLS、设备 CA 及 Broker 凭据应单独保管和恢复。隔离所有真实设备及外部消息，使用匹配版本和恢复后的绝对路径启动，核对关键记录、测试授权的心跳和重复订单，再演练重启。

恢复会回滚快照后发生的续期、封禁、强退、撤销和防重放状态。切回前必须停写、保存当前库、核对并补齐变更，必要时轮换受影响应用密钥。参阅[运维手册](operations.md)。

## 自动回归

```bash
go build -mod=readonly -o ./bin/nexus-core .
python3 -B scripts/backup_test.py --service ./bin/nexus-core
go test -mod=readonly -race -count=1 -run '^TestRenewalCrashRecovery$' ./api
```

前者仅在临时目录运行本机服务，在线备份后轮换密钥并继续续期，分别核验隔离恢复与原库。后者在真实续期事务已写入审计、尚未提交时终止隔离子进程，重开同一文件，核查两种席位模式、幂等、绑定和心跳。此测试覆盖进程崩溃，未模拟主机掉电或磁盘损坏。
