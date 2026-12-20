# 原生设备接入

> 启用[应用密钥与设备认证](author-security.md)后，注册、激活、续会话和心跳均须使用[加密消息](secure-wire.md)。以下直接发送 Key 或会话的接入方式仅适用于兼容产品。三协议可运行示例见 [secure-access](../examples/secure-access/README.md)。

设备通过 WebSocket 或 [MQTT](mqtt-access.md) 就能完成注册、首次激活和心跳。两种入口共用下方的消息格式，独立于远控，使用同一份 SQLite 数据、授权事务、接入队列和在线席位。已有 HTTP 客户端可继续使用原接口。切换协议时沿用现有会话即可。

## 用 WebSocket 接入

在测试库中[创建产品、发布版本并签发授权](admin-guide.md#开通首份订阅)。用[可运行的 Go 客户端](../examples/access-ws/README.md)连到 `ws://127.0.0.1:8080/access/ws`，远程部署使用 `wss://你的域名/access/ws`。在一条连接中依次发一条注册或激活消息和一次心跳。收到示例的 `heartbeat online=true` 才表示成功占席。

- 握手用 `GET /access/ws`，不带查询串。凭据只放在业务消息中。浏览器的 Origin 主机及端口须与 Host 一致。代理需要[转发 Upgrade 并保留 Host](operations.md#代理与访问范围)。
- 每条 UTF-8 文本消息承载一个 JSON 对象，请求最长 16 KiB。同一连接按收取顺序逐条应答。二进制消息关闭码 1003，超长消息关闭码 1009。等待下一条消息最多 150 秒，写入超时 5 秒。连接断开时按退避策略重连。
- 握手成功、Ping/Pong、断开和重连均不改变授权或刷新席位。服务端在下次业务请求重新校验状态。不要向该地址发送管理操作或远控指令，远控仍使用独立的 `/node-control/ws`。

## 用 MQTT 接入

先启用服务器的 `mqtt_access`，按[Broker 和 ACL 配置](mqtt-access.md)订阅响应主题，再发送下面的请求。两条主题都使用 QoS 1，禁止保留和离线重发。[MQTT 示例](../examples/access-mqtt/README.md)无需先发 HTTP 请求。

## 消息与鉴权

每次发送都使用新的 `request_id`，由 1 到 64 个 ASCII 字母、数字、下划线或连字符组成。下列值均为占位示例。禁止在 ID、URL、日志或遥测中放入 Key 和令牌。不要附带未定义的字段。

| op | data | 可选的顶层 token |
| --- | --- | --- |
| `register` | 设备码、产品 ID、已发布版本、Key，可选 `request_session` | 轮换时提供原凭据 |
| `activate` | 同上。显式激活使用同一注册和绑定事务 | 同上 |
| `heartbeat` | 同一设备码、产品 ID、版本。仅旧式 Key 心跳添加 `license_key` | 会话心跳提供 `session_token` 原值，省略 `license_key` |

### 注册或激活

首次成功时开始计时。选择 `register` 或 `activate` 之一即可。重复操作不会叠加时长，同一有效绑定不会重复占用设备名额。只有心跳才申请在线席位。

```json
{"request_id":"req-1","op":"activate","data":{"device_code":"desktop-a","product_id":1,"version_code":"1.0.0","license_key":"REPLACE_WITH_KEY","request_session":true}}
```

检查响应的 `request_id`、`op` 和 `code=200`，保存 `data.node_id`、`license_id`、`product_id`、`heartbeat_interval` 以及申请到的 `session_token`、`session_expires_at`。远控开启时还可能首次签发 `node_token`，需独立保管。

已有会话时优先直接心跳。主动轮换时在同一个注册帧中提供 Key、`request_session: true` 和顶层 `token`，填写原会话值，不加 `Bearer `。成功后替换旧会话。申请新会话但未证明持有现有有效会话会返回 409 `session_active`。轮换远控令牌另发一次注册，携带原节点令牌并省略 `request_session`。

### 首跳与续报

```json
{"request_id":"req-2","op":"heartbeat","token":"session_REPLACE_WITH_ISSUED_VALUE","data":{"device_code":"desktop-a","product_id":1,"version_code":"1.0.0"}}
```

下例省略了部分响应字段。校验请求、设备及授权身份，检查到期时间和权益版本，再在 `code=200` 且 `data.online=true` 时启用授权。按注册返回的秒数持续发送心跳。只应用当前绑定的最新权益，空掩码也需要生效。

```json
{"request_id":"req-2","op":"heartbeat","code":200,"message":"ok","data":{"node_id":1,"license_id":1,"product_id":1,"online":true,"feature_mask":"","entitlement_version":2,"expired_at":"2030-01-01T00:00:00Z"}}
```

兼容旧客户端的 Key 心跳示例，生产环境优先使用短期会话。

```json
{"request_id":"req-3","op":"heartbeat","data":{"device_code":"desktop-a","product_id":1,"version_code":"1.0.0","license_key":"REPLACE_WITH_KEY"}}
```

### 失败、超时和强制下线

```json
{"request_id":"req-4","op":"heartbeat","code":503,"message":"access queue busy","reason":"service_overloaded","retryable":true,"retry_after":1}
```

- 业务码与 HTTP 一致。按 [reason 和 retryable](heartbeat-client.md) 处理。过载时 `retry_after` 单位为秒。无效 JSON、未知操作和字段错误返回 400。无法安全确定 ID 或操作时省略对应字段。
- 同一绑定只保留一条在途请求。丢弃未匹配、迟到和重复的响应。超时、断线或被拒时暂停授权，允许重试时加随机退避。在返回成功前不要凭传输层确认恢复使用。
- 换协议或重连后先用原会话重新确认。收到 `session_invalid`、`license_forced_offline` 等明确拒绝时停止心跳，禁止静默用 Key 重注册。用户确认重新登录后才允许重新绑定。详见[会话与强制下线](access-sessions.md)。
