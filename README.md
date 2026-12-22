# Nexus Core

面向订阅制软件和设备的自托管授权服务。Go 服务端用本地 SQLite 保存产品、版本、License、设备绑定和操作记录。Vue 管理台负责发证、续期、换机、在线管理及可选的远程控制。

适合按使用时长、绑定设备数和同时在线数售卖的软件。支付系统完成收款后，由你的业务后端调用续期接口。支持[分级管理员和写操作动态验证码](docs/admin-roles.md)，兼容单管理员令牌，未提供支付网关、终端用户账户、租户隔离或长期离线授权。

正式部署请先阅读[生产启动检查](docs/production-config.md)和[定时备份与隔离恢复](docs/backup.md)。开发示例仅供本机试用。

## 最小设备接入

发布软件时带上产品的**公开配置**、服务地址和版本。每台设备首次激活只要求用户输入 License。Go 程序调用 [secureclient.Run](secureclient/client.go) 或运行[持续心跳示例](examples/secure-access/README.md)。它自动保管设备签名身份与短期会话，负责签名、加密、响应校验和断线退避。正常重启无需再次输入 License。使用最新回调的 `Status.Active()` 控制功能开关，不能永久记住第一次成功。

应用签名和解密私钥留在服务器。设备密钥由设备自己生成。请勿把管理令牌、通用私钥或可直接使用的 License 打包分发。远程设备需使用受信任的 HTTPS、WSS 或 MQTT TLS。断网默认暂停，可选择[短时宽限](docs/grace.md)。

## 从这里开始

| 我想做什么 | 文档 |
| --- | --- |
| 正式安装、升级和回退 | [Linux 单机部署](docs/deploy.md) · [生产预检](docs/production-config.md) · [备份恢复](docs/backup.md) · [历史保留](docs/retention.md) |
| 在空库启动服务，运行示例客户端，打开管理台 | [快速开始](docs/quickstart.md) |
| 发证、续费、换机、调整套餐、封禁或强制下线 | [管理台操作手册](docs/admin-guide.md) |
| 为每个应用配置密钥、启用设备证书和加密心跳 | [作者后台](docs/author-security.md) · [消息格式](docs/secure-wire.md) · [紧凑编码](docs/secure-wire-v2.md) · [三协议 Go 示例](examples/secure-access/README.md) |
| 设备使用硬件私钥、设置专用证书签发机构 | [TPM 与设备证明](docs/hardware-identity.md) |
| 监控上线状态、模拟大规模掉线重连 | [探针和告警](docs/observability.md) · [长稳测试](scripts/security-benchmark/soak.md) |
| 评估加密开销 | [三协议混合压测](scripts/security-benchmark/README.md) · [在线容量阶梯](scripts/security-benchmark/capacity.md) · [分段计时](docs/access-timing.md) |
| 给自己的程序接入订阅 | [协议与接入选择](docs/protocols.md) · [HTTP](docs/api-examples.md) · [原生 WebSocket](docs/native-access.md) · [原生 MQTT](docs/mqtt-access.md) |
| 部署服务、升级旧库、验证备份或排查故障 | [部署与维护](docs/operations.md) · [SQLite 配置](docs/sqlite.md) |
| 维护后端、添加协议或业务模块 | [后端结构与开发指南](docs/backend.md) |
| 验证改动，了解本次覆盖范围 | [回归命令](docs/regression.md) · [测试报告](docs/test-report.md) |

本地快速体验需要 Go 1.24.1 或更高版本。在隔离的测试环境中，从仓库根目录运行下列 Bash 命令。两处提示输入同一个临时管理员令牌，输入过程不回显。服务默认只监听 127.0.0.1。生产部署请设置 [TLS 入口](docs/operations.md#传输安全)。

**终端一** 启动服务。已有数据时请先按[快速开始](docs/quickstart.md)在独立目录建库。

```bash
read -rsp 'Admin token: ' NEXUS_ADMIN_TOKEN && echo
export NEXUS_ADMIN_TOKEN
go run .
```

**终端二** 创建一组测试数据并确认三次心跳。

```bash
read -rsp 'Admin token: ' NEXUS_ADMIN_TOKEN && echo
export NEXUS_ADMIN_TOKEN
go run ./cmd/demo-product -server http://127.0.0.1:8080 -heartbeats 3 -heartbeat-interval 1s
```

看到三次 `online=true` 和 `demo completed` 后，可在管理台核对在线席位。示例为便于演示主动缩短间隔。实际客户端遵循注册返回的 `heartbeat_interval`，无需管理员令牌。

## 一次订阅如何生效

1. 管理员创建产品、发布版本、发放 License。完整 Key 仅在发证时返回，请安全交付。
2. 设备用 Key、产品 ID、设备码和版本号注册。首次成功激活开始计时，绑定占用 `max_nodes` 名额。
3. 首次心跳成功后占用 `max_concurrent` 名额。设备按服务端确认的授权范围开放功能。两个上限分别设置，0 表示对应项目不限。
4. 有效期内续费从原到期时间顺延。授权过期立即释放席位，过期续费从续费时刻重新计时。旧席位不会自动恢复。
5. 管理员调低并发上限时优先保留最早上线的设备。调整绑定上限不会自动解绑。封禁设备、吊销授权和强制下线的效果见[操作对照](docs/admin-guide.md)。

## 开发与运维索引

| 主题 | 参考 |
| --- | --- |
| 认证和客户端 | [凭据分工](docs/auth.md) · [设备会话](docs/access-sessions.md) · [心跳、错峰与重试](docs/heartbeat-client.md) |
| 产品与版本 | [产品状态](docs/product-status.md) · [发布排期和最低版本](docs/product-releases.md) |
| 授权管理 | [Key 交付与查询](docs/license-key-handling.md) · [更新及权限](docs/license-management.md) · [续期幂等](docs/license-renewal.md) · [归档与历史](docs/license-archive.md) |
| 节点与在线数 | [节点状态](docs/node-status.md) · [席位、超时和多进程](docs/seats.md) |
| 可选远控 | [控制服务与指令](docs/control-examples.md) · [MQTT 配置和验收](docs/mqtt-integration.md) · [执行记录与回执](docs/control-audit.md) |
| 维护 | [事务与审计](docs/audit-transactions.md) · [需求跟踪](docs/requirements-checklist.md) · [持续集成](.github/workflows/regression.yml) |

服务端从进程工作目录读取 [config-dev.yml](config-dev.yml)。默认数据库为 `./data/nexus-core.db`，管理台需要独立启动。升级旧部署前先备份，核对实际文件路径、连接数和历史排期。
