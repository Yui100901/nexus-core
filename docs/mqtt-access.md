# MQTT 原生订阅接入

> 启用[应用密钥与设备认证](author-security.md)后，注册、激活、续会话和心跳均须使用[加密消息](secure-wire.md)。以下直接发送 Key 或会话的接入方式仅适用于兼容产品。三协议可运行示例见 [secure-access](../examples/secure-access/README.md)。

设备只连接 MQTT Broker，就能完成注册、激活和心跳。Nexus Core 使用独立的长连接订阅请求，再将业务结果发回设备专属主题。默认关闭，无需开启远控。管理端仍通过 HTTP 发证、续费和强制下线。

## 1. 准备 Broker 和两个独立账号

本机演练使用 Mosquitto 2.x。选择空闲的回环端口，在当前普通用户的私有临时目录中运行以下 Bash 命令。按提示给服务端账号 `nexus` 和设备账号 `alpha` 设置不同的随机口令。不要使用现有生产 Broker 的配置目录。

```bash
umask 077
work=$(mktemp -d) && cd "$work" || exit 1
mosquitto_passwd -c users nexus
mosquitto_passwd users alpha
cat > acl <<'ACL'
user nexus
topic read nexus/access/v1/+/request
topic write nexus/access/v1/+/response

user alpha
topic write nexus/access/v1/alpha/request
topic read nexus/access/v1/alpha/response
ACL
cat > broker.conf <<'CONF'
listener 1883 127.0.0.1
allow_anonymous false
password_file users
acl_file acl
retain_available false
persistence false
message_size_limit 16384
CONF
mosquitto -c broker.conf
```

- 每台设备单独分配账号和通道。增加设备时复制 `alpha` 的三行规则，替换其中所有 `alpha`，添加对应账号。只允许本设备写请求、读响应。通道用于路由，授权仍要逐条校验 Key 或会话。不要让设备或远控发布账号写入响应主题。
- **在 Broker 端禁用保留发布。** 服务端丢弃带 retained 标志的历史投递。MQTT 3.1.1 在向已在线的订阅者转发时可能清掉这个标志，因此还要禁用保留消息，并在启用接入前清理同一前缀下遗留的保留消息。需要保留消息的其他业务请使用独立 Broker。
- Broker 能读取 Key、会话及可能签发的节点令牌。请使用可信 Broker，关闭消息正文日志、持久化和离线队列，限制连接数、消息大小及发送频率。跨机部署启用 TLS，使用能通过系统信任链与主机名校验的证书。服务端与示例都只允许回环 IP 走明文。

## 2. 启用 Nexus Core 订阅

在**测试实例工作目录**的 `config-dev.yml` 修改已有的 `mqtt_access` 段，保留原有 SQLite 配置。此段与[远控发布配置 mqtt](mqtt-integration.md)互相独立。

```yaml
mqtt_access:
  enabled: true
  broker_url: tcp://127.0.0.1:1883
  username: nexus
  client_id: nexus-core-access
  topic_prefix: nexus/access/v1
```

按[快速开始第一步](quickstart.md#1-建立独立工作目录)编译测试服务，使用该临时工作目录中的配置副本。第二个终端设置 `demo_dir` 为该目录的绝对路径，并设置测试实例的管理员令牌供管理台发证使用。设备端无需管理员权限。

```bash
read -rsp 'Server MQTT password ' NEXUS_MQTT_ACCESS_PASSWORD && echo
export NEXUS_MQTT_ACCESS_PASSWORD
(cd "$demo_dir" && exec ./nexus-core)
unset NEXUS_MQTT_ACCESS_PASSWORD
```

- 看到 `MQTT access subscribed` 后开始发请求。连接失败期间 HTTP 和 WebSocket 仍可用。服务端按 1 至 15 秒退避自动重连并重订阅。`GET /health` 仅表示进程存活。
- 生产地址示例为 `ssl://broker.example.com:8883`。必须包含端口，凭据不得放入 URL。环境变量优先于 YAML 中的 `password`，显式空值也会覆盖。开启后地址、账号、口令或主题不合规时启动报错。
- 同一 Broker 和前缀只启用一个接入订阅者，避免多个实例同时处理同一请求。多进程 SQLite 部署可仅在其中一个实例启用。服务端的 Client ID、各设备 Client ID 和远控发布 ID 互不相同。建议在 Broker 上绑定账号与可用 Client ID。

## 3. 激活并确认首跳

在管理台[发布版本并发证](admin-guide.md#开通首份订阅)，使用第三个终端运行 [Go 示例](../examples/access-mqtt/README.md)。为 `alpha` 账号设置设备口令和测试 Key 后，执行下例。产品 ID 和版本号按实际修改。

```bash
export NEXUS_MQTT_USERNAME=alpha
read -rsp 'Device MQTT password ' NEXUS_MQTT_PASSWORD && echo
read -rsp 'License Key ' NEXUS_LICENSE_KEY && echo
export NEXUS_MQTT_PASSWORD NEXUS_LICENSE_KEY
go run ./examples/access-mqtt -channel alpha -device mqtt-demo -product-id 1 -version 1.0.0 -op activate
unset NEXUS_MQTT_USERNAME NEXUS_MQTT_PASSWORD NEXUS_LICENSE_KEY
```

示例等待订阅确认，发送一次激活，再用新会话发送心跳。出现 `heartbeat online=true` 后退出。切换到另一份测试授权并将 `-op` 改为 `register` 可验证自动激活。停止演练后关闭测试进程和 Broker，清理临时账号、文件及环境变量。

## 4. 自行实现客户端

| 方向 | 默认主题 | 操作 |
| --- | --- | --- |
| 设备订阅 | `nexus/access/v1/alpha/response` | 等待 QoS 1 的 SUBACK 后再发送 |
| 设备发布 | `nexus/access/v1/alpha/request` | QoS 1，retain=false，单条 UTF-8 JSON 请求不超过 16 KiB |
| 服务端回复 | `nexus/access/v1/alpha/response` | QoS 1，retain=false，仅按收到的主题确定通道 |

前缀总长至多 256 字节，按 `/` 分段。前缀的每一段、通道、服务端 Client ID 和请求 ID 都限 1 至 64 个 ASCII 字母、数字、下划线或连字符。协议采用 MQTT 3.1.1，使用清洁会话。设备不应在离线时缓存或重发旧注册、激活及心跳。

发送[统一 JSON 消息](native-access.md#消息与鉴权)，无需额外封装。比如先向 `alpha/request` 对应的完整主题发送下列内容。

```json
{"request_id":"alpha-1","op":"register","data":{"device_code":"mqtt-demo","product_id":1,"version_code":"1.0.0","license_key":"REPLACE_WITH_KEY","request_session":true}}
```

同一通道收到 ID 和操作均匹配的成功响应后，取出 `data.session_token`，用新 ID 向相同请求主题发送心跳。

```json
{"request_id":"alpha-2","op":"heartbeat","token":"session_REPLACE_WITH_ISSUED_VALUE","data":{"device_code":"mqtt-demo","product_id":1,"version_code":"1.0.0"}}
```

- 每个绑定按顺序发请求。单凭 PUBACK 无法确认授权。只接受当前请求的第一条匹配响应，核对身份、权益、到期时间、`code=200` 和心跳的 `online=true`。重连先重新订阅，再发新的业务心跳。
- 同一进程对通道和请求 ID 的组合去重，窗口最长 60 秒，所有通道合计最多 32768 条，容量满时淘汰最早记录。Broker 重连仍保留该窗口，重启服务后清空。重复请求静默丢弃，不回放成功结果。每次发送均使用新随机 ID。若签发会话后响应丢失，请按[会话恢复流程](access-sessions.md)处理。
- 服务端忽略无效通道、QoS 0、保留投递及超限报文。共享队列或 MQTT 处理槽满返回 503。服务端最多同时处理 64 个请求，另有 128 条收件缓冲。收件缓冲或错误应答通道耗尽、断线或 ACL 拒绝时可能没有响应。超时先暂停使用，退避后再确认，明确拒绝时遵守[心跳恢复策略](heartbeat-client.md)。禁止以重连为由自动注册来抵消强制下线。
- 验收时可将同一会话切换到 WebSocket 或 HTTP，确认在线数不增加，再进行强制下线验证。真实 Broker 的自动化测试入口见[持续回归](regression.md#mqtt)。
