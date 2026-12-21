# Linux 单机版本部署与回退

[deploy.py](../scripts/deploy.py) 管理一个用户级 systemd 服务和静态管理台。面向单个本机 SQLite 实例，需要 Python 3.10+、PyYAML、[备份工具](backup.md)的 cryptography 依赖以及可访问当前用户进程的 `/proc`。部署账号需具备管理该实例和备份的权限。脚本不需要 root。请在受保护的虚拟环境中使用已验证的依赖版本。

## 构建同版制品

从同一干净提交构建并在可信环境核验来源。服务二进制和管理台目录应在安装根目录外，禁止将源码目录或包含密钥的目录当作静态制品。版本号需要唯一，可使用完整 Git 提交号。

```bash
set -eu
VERSION=$(git rev-parse HEAD)
test -z "$(git status --porcelain)"
mkdir -p bin
go build -mod=readonly -o bin/nexus-core .
(cd web && npm ci --no-audit --no-fund && npm run build)
```

安装时，脚本按文件记录服务、静态资源的 SHA-256 和存储路径，校验后将两者同时发布到 `releases/<版本>/`，用原子链接 `current` 选择生效版本。相同版本不能复用其他制品。摘要用于复核本机版本内容，制品来源和构建提交仍须由发布流程核实。

## 首次准备

以下假定部署账号已拥有 `/srv/nexus`，只有该账号可写。先按[生产检查](production-config.md)准备私有的 `data/` 和 `data/access-keys/`，将生产配置保存到 `/srv/nexus/config-dev.yml`，权限 0600。每个版本共用同一份配置、数据库与密钥。使用规范化的本地绝对路径，数据库和凭据均放在版本目录外。不要提前执行初始化。

用密钥管理工具生成权限为 0600 的 `/srv/nexus/runtime.env`。只支持不含空白、引号及反斜线的字面量 `名称=值`，不使用 export、变量替换或行尾注释。下方采用独立管理账号。若使用单管理员，移除 `NEXUS_ADMIN_USERS_FILE`，改由密钥管理工具写入 `NEXUS_ADMIN_TOKEN`。

```ini
GIN_MODE=release
NEXUS_PRODUCTION=true
NEXUS_TRANSPORT=proxy
NEXUS_LICENSE_HMAC_FILE=/srv/nexus/data/license-hmac.key
NEXUS_ACCESS_KEY_DIR=/srv/nexus/data/access-keys
NEXUS_ADMIN_USERS_FILE=/srv/nexus/admin-users.yml
```

配置独立账号时，在部署环境额外注入只读 viewer 的 `NEXUS_MONITOR_TOKEN`。仅供部署探针使用，无需写入 runtime.env。单管理员未提供探针令牌时使用 runtime.env 的管理令牌。不要在命令行传递凭据。用户服务管理器中不要另行导入冲突的 `NEXUS_*` 变量。

在该账号的 `~/.config/systemd/user/nexus-core.service` 写入以下内容。保持服务执行文件路径、工作目录和环境文件一致，由服务直接运行 Go 二进制，以便探针验证主进程实际执行文件。

```ini
[Unit]
Description=Nexus Core

[Service]
Type=exec
WorkingDirectory=/srv/nexus
EnvironmentFile=/srv/nexus/runtime.env
ExecStart=/srv/nexus/current/nexus-core
UMask=0077
NoNewPrivileges=true
Restart=on-failure
RestartSec=5
TimeoutStopSec=30

[Install]
WantedBy=default.target
```

静态站点只读根目录指向 `/srv/nexus/current/web/dist/`，使用 [History 路由回退和受限管理入口](operations.md)。版本目录和静态文件分别为 0750、0640。可设置站点只读组并允许遍历安装根目录和版本目录，检查实际组归属或授权专用 ACL。不要暴露 `current` 整体、数据目录或部署根目录。

## 安装与探测

```bash
systemctl --user daemon-reload
ROOT=/srv/nexus
python3 -B scripts/deploy.py install --root "$ROOT" --version "$VERSION" \
  --service bin/nexus-core --web-dist web/dist
python3 -B scripts/deploy.py status --root "$ROOT"
systemctl --user enable nexus-core.service
```

首次安装使用目标二进制的 `--init-production` 创建新库，已有文件会拒绝覆盖。重复安装同一版本只检查摘要和服务健康。确认系统启动后账号的用户管理器能自动运行，必要时由主机管理员为服务账号配置 linger。

- 探针检查 systemd 工作目录、主进程实际二进制、`/health`、带管理认证的 `/readyz` 和服务状态。默认等待 30 秒，可用 `--timeout` 调整。代理模式只从受信任本机回环探测。直接 TLS 模式给每条命令增加 `--tls-host api.example.org`，始终连接本机，使用指定域名和系统信任根验证证书。私有 CA 可用 `SSL_CERT_FILE` 指定。
- 仅在升级包含尚无 `/readyz` 的前一版本时使用 `--legacy-probe`。仅 HTTP 404 改用带认证的产品读取。认证错误、写入探测失败等不会降级。探针成功后仍须核验对外入口、管理台、MQTT 和隔离授权的实际心跳。
- 接管已初始化的生产库时，保持所有旧服务停止，使用 `install --adopt`，补充下方的停写确认、备份密钥及归档目录。可先接管当前可信版本，再执行升级。

## 升级和程序回退

先按[备份与恢复](backup.md)准备独立备份密钥、私有归档及明文临时目录，确认快照恢复流程可用。在隔离副本上验证新版本、旧版本对新库结构的兼容性和切换后的授权记录。安排维护窗口，暂停发证、支付回调、设备接入、MQTT 消息及所有其他写入方。`--writes-stopped` 表示已完成外部停写，脚本只会停止指定的 systemd 用户服务。

```bash
export TMPDIR=/srv/backup-work
python3 -B scripts/deploy.py upgrade --root "$ROOT" --version "$VERSION" \
  --service bin/nexus-core --web-dist web/dist --writes-stopped \
  --backup-key-file /srv/backup-keys/master --backup-dir /srv/archives --compatible
```

每次真正切换前会停止服务，调用同目录下的 `backup.py create`，加密备份 SQLite、HMAC 和应用密钥并解密验证，通过后输出快照编号。另行保存配置、环境文件、账号、证书和关联版本号。若备份失败，脚本保留原链接，尝试重新启动原版本并返回非零。

- **仅在确认旧程序可安全读写升级后的实时库时加 `--compatible`。** 新服务启动或就绪失败会停止目标版本，自动切回并复测旧程序。即使回切成功，部署仍返回非零，需查阅服务日志、核对当前版本及实际数据。
- 若未确认兼容，省略该参数。部署失败时服务会停止，保留待诊断的版本。保持流量隔离，暂停自动启动或重启任务。若控制器超时、脚本被中断或主机掉电，先核实进程、`current`、快照和库状态，不要直接再次初始化。
- 需要主动回退时，核对变更后新产生的订单、绑定、封禁、设备证书和防重放记录。确认兼容后选择之前就绪通过的版本，重复停写和备份。下例中的 `PREVIOUS` 是要恢复的程序版本号。

```bash
python3 -B scripts/deploy.py rollback --root "$ROOT" --version "$PREVIOUS" \
  --writes-stopped --compatible --backup-key-file /srv/backup-keys/master \
  --backup-dir /srv/archives
```

所有程序回切均保留实时数据库，脚本不会把旧快照写回生产库。确实需要恢复旧库时，保持停写，先保存现状，按[隔离恢复](backup.md)恢复到新目录，用匹配程序与密钥复核并对账。补齐发证、续期、撤销、强退及密钥轮换等变更，核验安全状态后再切入流量。不要让两个版本同时写入同一库。

## 无特权回归

```bash
python3 -B scripts/test_deploy.py --service bin/nexus-core --strict-probe
```

测试在私有临时目录用本机进程模拟 systemd 用户服务管理器，运行真实服务、SQLite、备份工具和探针。测试页面是小型静态样本。该测试不替代目标机器上的真实 systemd、开机自启、静态站点、文件权限和证书验收。
