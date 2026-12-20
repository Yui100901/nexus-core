# 短期接入会话

> 启用[应用密钥与设备认证](author-security.md)后，注册、激活、续会话和心跳均须使用[加密消息](secure-wire.md)。以下直接发送 Key 或会话的接入方式仅适用于兼容产品。三协议可运行示例见 [secure-access](../examples/secure-access/README.md)。

设备可在注册时换取短期凭据，之后通过 HTTPS、[原生 WebSocket](native-access.md) 或 [MQTT](mqtt-access.md) 发送心跳。该功能无需开启远控。每个设备与 License 的有效绑定最多保留一个会话。设备码用于定位，授权由服务端在每次心跳时重新核验。

## 首次注册

向 `POST /access/register` 提交下列 JSON，用真实注册参数替换示例值。

```json
{
  "device_code": "workstation-7",
  "product_id": 1,
  "version_code": "1.0.0",
  "license_key": "<仅用于注册的 License Key>",
  "request_session": true
}
```

首次成功注册激活授权并建立绑定，尚未取得在线席位。下方为关闭远控时的一次示例响应，凭据已替换为占位符。

```json
{
  "code": 200,
  "message": "ok",
  "data": {
    "node_id": 7, "license_id": 12, "product_id": 1,
    "license_key_hint": "****1234", "license_status": 1,
    "max_nodes": 2, "current_node_count": 1, "max_concurrent": 1,
    "binding_established": true, "heartbeat_interval": 60,
    "feature_mask": "tier.pro", "entitlement_version": 2,
    "expired_at": "2030-05-31T10:00:00Z",
    "session_token": "<签发的会话令牌>",
    "session_expires_at": "2030-05-01T10:15:00Z"
  }
}
```

`binding_established` 表示本次是否新建或恢复绑定。重复注册已有绑定时返回 `false`，不会重复计入 `current_node_count`。现有会话仍有效时申请新会话还要遵守[轮换规则](#轮换遗失和撤销)。

`data.session_token` 只在本次签发时返回。如需跨进程复用，请将它保存到操作系统凭据库，按服务端、产品、设备和授权分别存放。数据库只保存 32 字节随机凭据的 SHA-256 摘要和空闲截止时间。不要把令牌放入 URL、调试输出或审计备注，代理和链路追踪也应排除认证头和注册报文。

## 心跳与刷新

向 `POST /access/heartbeat` 发送请求头 `Authorization: Bearer <session_token>` 和下列 JSON，省略 `license_key`。

```json
{
  "device_code": "workstation-7",
  "product_id": 1,
  "version_code": "1.0.0"
}
```

成功心跳的示例响应如下。客户端应核对三项 ID、`online`、[权益版本和截止时间](heartbeat-client.md#会话与权益)后再启用功能。

```json
{
  "code": 200,
  "message": "ok",
  "data": {
    "node_id": 7, "license_id": 12, "product_id": 1,
    "online": true, "feature_mask": "tier.pro", "entitlement_version": 2,
    "expired_at": "2030-05-31T10:00:00Z",
    "session_expires_at": "2030-05-01T10:15:01Z",
    "pending_control": {"count": 0, "command_ids": []}
  }
}
```

- 注册后立即发送第一次心跳，后续按注册返回的 `heartbeat_interval` 秒数发送。成功心跳继续使用原令牌，并把空闲截止时间延至本次心跳后的 15 分钟。注册和成功心跳都会返回 UTC 时间 `data.session_expires_at`。丢失响应可用同一凭据重试。并发响应乱序时保留该会话已确认的最晚截止时间。
- `pending_control` 是当前绑定有权处理的待办摘要。`count` 为总数，`command_ids` 按 ID 倒序最多列出 10 条。摘要查询失败时可省略整个字段，已确认的心跳仍有效。
- 会话到期后不能再次刷新。服务重启保留数据库中的会话，客户端重新心跳时仍须满足并发上限、版本和绑定条件。心跳被拒绝或写入失败均不会延长会话。
- 授权有效期和[在线席位超时](seats.md)独立生效。提前续费保留会话。授权到期后立即释放席位。到期后续费会清除旧会话，设备须重新注册以获取新会话。解绑、修改设备码、节点删除或封禁、强制下线、授权吊销、产品停用或废弃都会使旧会话失效，恢复状态后也需重新注册。
- 服务拒绝失效令牌时返回 HTTP 403。停止使用该会话，不自动退回长期 Key。管理令牌、远控的 `node_token` 和接入会话互不替代。

### 心跳记录与持久化

- 成功的会话心跳每次都在事务内校验令牌并持久化截止时间。SQLite 数据库席位模式将租约和会话截止时间合并为一次条件更新。绑定或会话失效时不能占席。若仅席位超时，仍有效的会话可在下次心跳重新竞争名额。节点时间更新失败时整个事务回滚。
- 使用进程内席位且关闭远控时，同一在线席位在设备上次写入后不足 1 秒内再次通过会话心跳，允许复用设备表的 `last_seen_at`。窗口从上次实际写入起算。每次成功仍刷新内存席位与会话，监控列表的最近心跳显示最多相差不到 1 秒。首次入席、启用远控、数据库席位以及使用 Key 的心跳都保留设备时间写入。
- 查看设备活跃时间请使用 `last_seen_at`。心跳不再更新设备管理字段 `updated_at` 与 `updated_by`。每次仍检查产品、当前版本及最低支持版本，版本变更无需等待缓存过期。

## 轮换、遗失和撤销

持有当前会话时，可在注册请求中同时提交原 Key、`request_session: true` 和当前会话 Bearer，成功后立即用新值替换旧值。已有有效会话时，仅凭 Key 和设备码申请新会话会返回 HTTP 409 `session_active`。只有注册时设置 `request_session: true` 才会申请或轮换会话。远控节点令牌按[独立流程](auth.md)轮换。

若凭据遗失或签发响应丢失，可等会话空闲到期，或由管理员核实设备归属，使用管理 Bearer 向 `DELETE /node-bindings/session` 提交下列 JSON。

```json
{"node_id": 7, "license_id": 12}
```

若该绑定记录了会话，撤销会清除会话并释放该绑定的席位，保留绑定和其他授权。不存在有效绑定时返回 404。有效绑定没有会话记录时返回成功，不额外写审计，也不回收纯 Key 心跳占用的席位。

撤销会话不限制持有原 Key 的设备直接发送兼容心跳或再次注册。需要让同一张授权下所有设备重新注册时使用下方的强制下线。若怀疑 Key 泄露，应吊销授权并重新发证。

## 按 License 强制下线

管理员向 `POST /licenses/{id}/force-offline` 发送请求，无须请求体。成功返回 HTTP 200。服务端立即释放这张授权的所有席位，包括仅使用 Key 的设备，并撤销所有已绑定设备的接入会话，即使设备尚未发送首次心跳。只要没有设备重新注册，重复调用就不会重复写审计。审计动作是 `license / force_offline`，其中 `affected_bindings` 统计本次新要求重新注册的绑定数量。

- 绑定关系、授权状态、权益和到期时间保持不变。同一设备使用的其他授权不受影响。仍可按原有规则续期，续期和服务重启都不会解除重新注册要求。
- 客户端在下次心跳感知下线。旧接入令牌返回 HTTP 403 `session_invalid`。原 Key 在授权和节点均有效时直接心跳返回 HTTP 403 `license_forced_offline`。两种情况均应停止使用，提示重新注册，不要自动循环重试。
- 每台设备须分别通过 `POST /access/register` 完成注册。只解除该设备在这张授权下的限制，首次成功心跳才重新占席。旧接入令牌始终失效。封禁、吊销、产品停用及过期等限制继续生效。
- 远控凭据独立保留。重新注册前，该绑定不能上报能力、接收新的指令或提交回执。已经投递的指令无法撤回。需要长期阻止接入时应封禁设备或吊销授权。

## 升级与兼容

先更新所有服务端实例，再升级客户端。启动迁移会为已有绑定增加空的会话摘要与截止时间字段，保留原有绑定。旧版 Key 心跳继续兼容，当前没有设定停用日期。省略 `request_session` 或传入 `false` 不签发会话，也不替换有效会话。选择会话模式的客户端如果没有拿到 `session_token`，应提示检查服务端版本和注册状态。
