# 单机部署与维护

本文以 Linux 单机、本地文件型 SQLite、独立静态站点为例。首次试用见[快速开始](quickstart.md)，管理员操作见[管理台手册](admin-guide.md)。

## 正式安装与日常值守

Linux 上可使用[版本化安装和升级脚本](deploy.md)将服务与管理台配套切换。按组织批准的期限安排[历史归档](retention.md)，先预览，独立保管加密密钥。不要直接删除数据库行或清空审计表。

首次安装请采用[生产模式](production-config.md)，显式选择数据库、传输和密钥目录，使用一次性初始化命令。下文提到的内置开发默认值和相对路径仅适用于未启用生产检查的部署。升级现有服务先做[加密快照和隔离恢复](backup.md)，核对恢复时间、最后一次发证、续费、吊销和设备变更，确保没有丢失已生效的操作。

## 应用密钥的保存与恢复

[作者后台](author-security.md)为每个启用设备认证的产品创建签名和解密私钥。可用 `NEXUS_ACCESS_KEY_DIR` 指定非公开的持久化目录，默认为工作目录下的 `data/access-keys`。建议目录权限为 0700，文件为 0600。在 Windows 上仅授予服务账号及备份管理员访问权。多进程访问同一 SQLite 时还要使用同一套密钥，保持系统时钟同步。

- 将私钥目录与 License HMAC 密钥分别加密备份，连同匹配的 SQLite 快照演练恢复。禁止复制到静态目录、容器镜像或代码仓库。数据库只保留应用的公开配置。
- 轮换时会创建新文件。旧文件保留供匹配的备份恢复，审计写入等失败也可能留下未引用的文件。清理前核对在线配置和保留的备份。密钥已泄露时，禁止把旧配置再次用于线上服务。恢复旧快照可能回滚撤销和防重放状态，隔离恢复后先核对撤销记录并轮换受影响应用。
- 密钥加载后会在进程内缓存。停止服务后检查文件名、权限和备份，恢复后重启所有实例并实测一次激活和心跳。缺失或不匹配时无法解密，服务不会自动切回兼容协议。
- 严格接入保护设备注册、激活、续会话和心跳。管理接口和单独的远控消息仍需受信任的 TLS 终端、Broker 和最小权限。代理、追踪和日志均禁记授权头及请求和应答正文。

## 可选的硬件接入策略

在所有实例配置相同的 `NEXUS_DEVICE_CA_FILE` 后，所有已启用设备认证的产品每次请求都需要[专用 CA 签发的设备证明](hardware-identity.md)。兼容产品仍然使用原接入方式，部署前须逐产品确认已启用。先完成设备登记、公钥核验和证明交付，再重启并检查未带证明的心跳被拒绝。根证书文件丢失或不可读会拒绝受保护的请求。不要把 CA 私钥复制到服务进程。

## 构建与目录

在仓库根目录构建服务与管理台。保留部署时使用的提交号，以便复现和回退。

```bash
git rev-parse HEAD
go mod verify
go build -mod=readonly -o ./bin/nexus-core .
(cd web && npm ci --no-audit --no-fund && npm run build)
```

- 将 `bin/nexus-core` 交给非特权服务账户运行。固定工作目录，例如 `/srv/nexus`。令牌由进程环境注入，配置和数据库放在静态站点以外，限制文件访问权限。
- 开发环境把 [config-dev.yml](../config-dev.yml) 复制到工作目录，保持文件名不变。先核对路径和权限。找不到配置时服务会使用内置默认值，YAML 解析错误也可能使部分设置未生效。启动成功后要核对实际端口、数据库和记录数。
- 单独发布 `web/dist/` 的**内容**。管理台采用浏览器 History 路由，刷新 `/licenses` 等地址时需回退到 `index.html`。API 也有 `/licenses` 等同名路径，推荐给管理台和 API 使用两个不同的主机名，或在代理中划分前缀。
- 启动服务后会自动迁移表结构、处理遗留指令并扫描定时发布。停止时发送 SIGTERM 或 Ctrl+C，等待进程退出。HTTP 优雅停机等待上限为 10 秒。WebSocket 客户端需要自行重连。

## 启动配置

| 位置 | 当前行为 |
| --- | --- |
| `port` | 默认 8080。仅内建 TLS 模式监听所有网卡，其余模式绑定 127.0.0.1 |
| `db_list` | `default_db_name` 应与连接的 `name` 一致。示例的 `test` 是逻辑名称。相对 `db_path` 基于进程工作目录 |
| SQLite | 默认 `./data/nexus-core.db`，WAL、FULL、单连接。旧配置中的 20 / 10 建议调整为 1 / 1，参阅[迁移细节](sqlite.md) |
| `swagger_enabled` | 默认开启。生产环境可关闭。仓库配置的 `auto_open_browser` 为 false，无配置文件时内置值为 true |
| `swagger_url`、`swagger_doc_url` | 前者影响提示和自动打开地址，后者为 UI 加载的规范地址。启用时实际路由仍为 `/swagger/*` |
| `control` | 派发等待 `dispatch_timeout_seconds` 默认 5，额外重试 `dispatch_max_retries` 默认 0。执行可能已发生，启用重试前让节点按指令 ID 去重 |
| `control.node_online_ttl_seconds` | 默认 120 秒，供远控判断最近在线时间。修改它不会改变授权席位超时 |
| `mqtt_access` | 原生注册、激活和心跳。默认关闭，启用时配置独立的接入账号和主题，见 [Broker 和 ACL](mqtt-access.md) |
| `mqtt` | 远控发布。缺省不连接 Broker。使用前配置发布账号、连接地址和超时，参阅 [MQTT 配置](mqtt-integration.md) |

以下环境变量对服务进程生效，变更后重启。仅在管理端使用管理员令牌。

| 环境变量 | 默认值 | 用途 |
| --- | --- | --- |
| `NEXUS_PRODUCTION` | 关闭 | 设为 `true` 后启用严格配置和数据文件预检。常规启动禁止创建空库 |
| `NEXUS_ADMIN_TOKEN` | 空 | 单管理员兼容模式。轮换后管理台需重新登录 |
| `NEXUS_ADMIN_USERS_FILE` | 无 | [独立管理员、只读和运营](admin-roles.md)，与单管理员令牌互斥。管理 API 写操作须提交一次性验证码 |
| `NEXUS_MQTT_ACCESS_PASSWORD` | 未设置 | 覆盖 `mqtt_access.password`，启用接入时口令不得为空。修改后重启服务 |
| `NEXUS_CONTROL_ENABLED` | 关闭 | 设为 `true` 后启用节点凭据、服务范围、下发与回执 |
| `NEXUS_SEAT_MODE` | `memory` | 同机多个进程共用同一本地 SQLite 文件时，全部使用 `database`，按[切换说明](seats.md)操作 |
| `NEXUS_ACCESS_CONCURRENCY` | 4 | 同时执行的注册与心跳总数 |
| `NEXUS_ACCESS_QUEUE_SIZE` | 1024 | 等待中的请求数，0 表示不排队 |
| `NEXUS_OFFLINE_GRACE_SECONDS` | 0 | [短时宽限](grace.md)，范围 0 至 120。客户端也必须显式启用。按最后一次有效心跳起算 |
| `NEXUS_ACCESS_TIMING` | 关闭 | 设为 `1` 时每千次加密请求汇总[排队与处理耗时](access-timing.md)。不记录请求正文、设备标识和凭据 |
| `NEXUS_ACCESS_QUEUE_TIMEOUT_MS` | 8000 | 排队超时毫秒数，另留业务和网络时间。取值范围见[入口保护](heartbeat-client.md) |

## 传输安全

升级前先确认监听方式。不要再将 HTTP 端口暴露给远端设备。服务进程读取下列环境变量，模式拼写错误或证书配置不完整时拒绝启动。

| NEXUS_TRANSPORT | 用途 | 行为 |
| --- | --- | --- |
| `local` 或未设置 | 本机开发 | 只允许回环 HTTP/WS，明文 MQTT 仅限回环 IP |
| `tls` | 服务直接对外 | 启用 HTTPS/WSS，证书和私钥路径分别用 `NEXUS_TLS_CERT_FILE` 和 `NEXUS_TLS_KEY_FILE` 提供。最低 TLS 1.2，优先使用 TLS 1.3 |
| `proxy` | 本机反向代理终止 TLS | 仅监听 IPv4 回环，要求单一 `X-Forwarded-Proto: https`。代理必须用实际协议覆盖头部，本机进程属于信任边界。共享主机优先使用 tls 模式 |

```bash
export NEXUS_TRANSPORT=tls
export NEXUS_TLS_CERT_FILE=/etc/nexus/fullchain.pem
export NEXUS_TLS_KEY_FILE=/etc/nexus/privkey.pem
export NEXUS_LICENSE_HMAC_FILE=/etc/nexus/license-hmac.key
./nexus-core
```

预先创建只有服务用户可访问的密钥目录。首次迁移前备份旧库，随后把自动生成的 HMAC 密钥另行安全备份。参阅[摘要迁移和恢复](license-key-handling.md)。不要在日志中记录请求体或完整 URL。证书到期前更换并重启服务。客户端必须校验服务端主机名与证书链。远端用户只分发 HTTPS、WSS 地址。不要依赖 HTTP 跳转保护首个请求。

生产模式下，启用的 `mqtt_access` 和已配置的远控 `mqtt` 都要求 `ssl://主机名:端口`，校验系统信任的证书。不要在地址里拼接账号或密码。开发模式允许的明文 Broker 地址仅供回环测试。

## 代理与访问范围

示例使用 `NEXUS_TRANSPORT=proxy`，假设入口已启用 HTTPS，静态站点发布到 `/srv/nexus-web`，服务与代理位于同一主机。下列 Nginx 片段放在已有站点的 `server` 块内。管理台 API 地址填 `https://实际域名/api`。代理去掉 `/api/` 前缀，保留原请求头和查询参数。

```nginx
root /srv/nexus-web;
location / {
    try_files $uri $uri/ /index.html;
}
location /api/ {
    proxy_pass http://127.0.0.1:8080/;
    proxy_http_version 1.1;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header Host $host;
    proxy_set_header Authorization $http_authorization;
}
location = /access/ws {
    proxy_pass http://127.0.0.1:8080/access/ws;
    proxy_http_version 1.1;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header Host $http_host;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_read_timeout 160s;
}
location = /api/node-control/ws {
    proxy_pass http://127.0.0.1:8080/node-control/ws;
    proxy_http_version 1.1;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_set_header Authorization $http_authorization;
}
```

此示例转发整套管理接口，适用于受限管理入口。设备入口应单独限制为必要的[接入与节点接口](auth.md)。配置请求大小和超时限制，关闭凭据、请求体和敏感响应的日志采集。跨域预检允许多种方法，不提供身份隔离。示例中的设备授权入口为 `wss://实际域名/access/ws`，独立于管理前缀。限制每个来源的并发长连接数，保留原始 Host 与 Upgrade。远控握手还需转发 Authorization。

## 验证部署

以下示例只读。分级模式请在测试终端中将只读身份的 Bearer 值作为示例变量 `NEXUS_ADMIN_TOKEN`，不要将它注入已配置用户文件的服务进程。对代理和请求采集系统同时禁记 `Authorization` 和 `X-Nexus-OTP`。使用多账号部署前，确认原来以单令牌自动调用续期、发证的系统已调整到对应认证流程。

使用可访问实际 API 的终端，设置管理员令牌后执行。使用代理时把 `base` 改为带前缀的服务地址。

```bash
base=http://127.0.0.1:8080
nexus_get() {
  printf 'Authorization: Bearer %s\n' "${NEXUS_ADMIN_TOKEN:?}" |
    curl -qfsS --max-time 15 -H @- "$base/$1"
}
curl -qfsS "$base/health" | jq -e '.data.status == "ok"'
nexus_get admin/session | jq .data
nexus_get 'products?page_size=1' | jq -e '.data | type == "array"'
nexus_get monitor/online | jq '.data | {total_online,by_product,by_license}'
```

`/health` 不会探测数据库。使用同一管理入口执行 `nexus_get readyz` 检查 SQLite 授权表及写入可用性。另有受保护的 `/metrics` 文本指标，详见[探针和告警](observability.md)。用产品查询验证读路径，再用独立测试授权核对注册、心跳和审计。由浏览器刷新管理台的「License」页面，确认页面和 API 都能正确加载。

Swagger UI 和 JSON 都受管理认证保护。直接点开页面可能返回 401，页面、静态资源和规范文件均需携带管理员凭据。若启用了 Swagger，可用 `nexus_get swagger/doc.json | jq '.paths | keys'` 查看规范。规范默认主机为 `localhost:8080`，反向代理场景要核对地址和前缀。不要把令牌写进链接。规范中 `AdminBearer` 对应管理员，`NodeBearer` 对应节点。使用支持 Swagger 2.0 的工具时输入完整的 `Bearer <令牌>`，设备注册和心跳按[接入会话](access-sessions.md)单独传参。

## 升级、备份与恢复演练

1. 核对当前服务使用的数据库。旧版可能为 `./data/test.db` 或 `./test.db`。新版不会自动复制旧库。记录原程序、配置、路径和关键表计数，在更新代码前把备份保存到仓库之外。数据库和备份可能含历史 Key。
2. 先核对[未发布版本的排期](product-releases.md)、[历史封禁](node-status.md)、[旧 Key 查询](license-key-handling.md)和[续费重试](license-renewal.md)。旧草稿若带日期，启动后可能自动发布。曾提交过真实凭据的部署还需核对历史暴露范围并轮换。
3. 安排维护窗口，暂停业务写入并停止所有旧实例。使用下方 SQLite 备份示例生成一致快照。也可按 [SQLite 升级说明](sqlite.md)离线复制数据库和辅助文件。不要在 WAL 库运行中仅复制主文件。
4. 在隔离目录中复制快照作为演练库，让新版 `db_path` 指向这个副本。先启动一个实例，核对计数、到期日和绑定，验证一次注册、心跳、续费重放及重启。正式升级时再对实际库操作，保持原始快照不变。同步更新管理台。切换席位模式需至少等待 120 秒。
5. 回退前停止新版本，另存当前库，确认备份后产生的续期、发证和绑定变更已核对。用原版本、原配置和与其兼容的快照恢复至独立目录，验证后再切回流量。不要让两个版本同时写同一文件。

在服务工作目录用 Python 3 执行以下示例。按需调整源路径和备份目录。目标必须是新文件，来源以只读模式打开。

```bash
umask 077
python3 - ./data/nexus-core.db ../backups <<'PY'
import pathlib, sqlite3, sys, tempfile
from contextlib import closing
source = pathlib.Path(sys.argv[1]).resolve(strict=True)
folder = pathlib.Path(sys.argv[2]).resolve()
folder.mkdir(mode=0o700, parents=True, exist_ok=True)
with tempfile.NamedTemporaryFile(dir=folder, prefix="nexus-", suffix=".db", delete=False) as f:
    target = pathlib.Path(f.name)
with closing(sqlite3.connect(source.as_uri() + "?mode=ro", uri=True)) as src, \
     closing(sqlite3.connect(target)) as dst:
    src.backup(dst)
    if dst.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
        raise SystemExit("backup integrity check failed")
    for table in ("product", "license", "node", "node_license_binding", "license_renewal", "audit_log"):
        print(table, dst.execute(f"SELECT count(*) FROM {table}").fetchone()[0])
print("Verified backup", target)
PY
```

## 常见故障

| 现象 | 首先核对 |
| --- | --- |
| 升级后数据为空 | 进程工作目录、配置文件名、连接名及真实 `db_path`。先停写，找到旧库后在副本上恢复 |
| 登录返回 401 | API 主机、代理前缀、Authorization 转发和服务启动时的环境变量。登录输入框只填令牌原文 |
| 注册成功但仪表盘为 0 | 先发送心跳。检查是否已到期、超过 120 秒无成功心跳，或内存模式服务刚重启 |
| 换机时遇到 409 | `binding_limit_reached` 需核对旧绑定，`seat_limit_reached` 需核对当前在线席位。见[换机操作](admin-guide.md) |
| 心跳返回 503 | 区分队列拥堵和授权拒绝。按 `Retry-After` 错峰，检查磁盘、锁等待、慢查询和管理批处理 |
| MQTT 心跳无响应 | 检查是否出现 `MQTT access subscribed`，再查前缀、Client ID 冲突、通道 ACL、QoS、保留标志和请求 ID，见[接入排错](mqtt-access.md) |
| 指令无结果 | 核对远控开关、授权范围、绑定、节点凭据、连接所在进程及回执记录，见[控制诊断](control-audit.md) |
| 续费提交后断网 | 按原订单号和原小时数重试，核对到期时间及 `renew` 审计，详见[续期规则](license-renewal.md) |


## 上线前的真实链路演练

1. 在隔离主机运行[真实时间演练](../scripts/security-benchmark/soak.md)，保留脱敏结果，核对每轮在线席位、续期加时、协议成功数和两次确认之间的间隔。中断测试只允许启动和停止临时测试进程。不要对线上实例注入故障。
2. 在预发布环境使用专用测试产品，运行[持续客户端](../examples/secure-access/README.md)。首跳后再开放订阅功能。断开网络，确认默认立即暂停或按批准的短时宽限策略执行。恢复后核对最新权益。强制下线后不能自动注册。
3. 停止发放流量，使用隔离的备份副本恢复并核对故障窗口内的续费与撤销。重新开放前检查实际接入和告警恢复。记录可接受的停机时间、数据丢失窗口和未完成的环境验证。
