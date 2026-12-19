# 订阅客户端心跳与恢复

注册只建立绑定。首次心跳成功且 `data.online` 为 `true` 后才能启用需要订阅的功能。建议使用 HTTPS，按产品、设备和授权分别维护一条串行心跳流。

## 判断结果

`POST /access/register` 与 `POST /access/heartbeat` 保留原 HTTP 状态、`code` 与 `message`。失败时增加顶层 `reason` 和布尔值 `retryable`。例如下方响应要求停止使用并提示续费。

```json
{"code":409,"message":"license expired","reason":"license_expired","retryable":false}
```

| reason | HTTP | 客户端处理 |
| --- | --- | --- |
| `license_expired` | 409 | 立即停止。续费后重新在线确认。 |
| `session_active` | 409 | 已有有效会话。请使用原会话轮换，遗失时等待到期或由管理员撤销。 |
| `session_invalid` | 403 | 结束本次会话。用户确认授权或重新绑定后再用原始 Key 注册。 |
| `license_forced_offline` | 403 | 本授权已强制下线。停止使用，用户确认后重新注册当前设备，不自动重试。 |
| `license_revoked` | 心跳 403、注册 409 | 停止，联系管理员。 |
| `binding_unbound`、`binding_missing`、`node_not_found` | 409 或 404 | 确认设备归属，需要时由用户重新绑定。 |
| `node_banned`、`node_forced_offline`、`node_inactive` | 403 或 409 | 停止，不自动重新注册。 |
| `product_disabled`、`product_deprecated`、`product_unavailable` | 403 | 停止并提示产品不可用。 |
| `version_unsupported` | 400 | 提示更新到受支持版本。 |
| `license_invalid`、`product_invalid`、`product_mismatch`、`bad_request` | 400 或 403 | 核对接入参数和凭据。 |
| `license_inactive`、`activation_failed`、`binding_limit_reached` | 409 | 检查激活状态、绑定数量和设备上限。 |
| `seat_limit_reached` | 409 | 暂停使用，允许退避后重试同一设备的心跳。 |
| `registration_changed` | 409 | 绑定或授权并发变化，可重新确认注册。 |
| `service_overloaded` | 503 | 等待 `Retry-After` 指示的秒数，再随机退避。此请求未执行业务。 |
| `service_unavailable` | 500 | 暂停使用，稍后重试心跳。 |

`retryable` 只表示允许重试。收到明确拒绝后，即使允许重试也立即停用本次授权。遇到未知原因、旧服务端不带原因的 4xx、无有效载荷的成功响应，默认停止并核对，不根据英文提示文本判断。不得把注册重试用于绕过管理员强制下线。

[短期会话](access-sessions.md)被撤销后，服务端不再保留相应凭据的摘要。此时返回通用的 `session_invalid`，避免向无效凭据披露设备或授权的当前状态。通过有效身份检查后，按上表报告具体原因。

## 错峰和入口保护

示例客户端立即发首次心跳。使用默认周期时，首跳成功后在建议间隔的 50% 到 100% 之间随机选择下一次发送时间。例如建议周期为 60 秒时，第二次心跳在 30 至 60 秒之间发送，后续成功后恢复到每 60 秒一次。显式指定 `-heartbeat-interval` 的演练沿用指定间隔。

服务进程内的注册和心跳共享一个队列，在解析请求后、执行授权逻辑前申请名额。等待时不占数据库连接，客户端取消会退出等待。续费、管理和健康检查不经过该队列。下列环境变量在初始化路由时读取，非整数或超出范围会阻止启动。

| 环境变量 | 默认值 | 允许范围 | 用途 |
| --- | ---: | ---: | --- |
| `NEXUS_ACCESS_CONCURRENCY` | 4 | 1–65536 | 同时执行的注册与心跳总数 |
| `NEXUS_ACCESS_QUEUE_SIZE` | 1024 | 0–65536 | 最大排队数，0 表示无空位立即拒绝 |
| `NEXUS_ACCESS_QUEUE_TIMEOUT_MS` | 8000 | 1–60000 | 等待空位的毫秒数，不含实际业务时间 |

队列满或等待超时返回 HTTP 503、`reason=service_overloaded`、`retryable=true` 和 `Retry-After: 1`。业务席位不足仍返回 409。应为实际执行和网络保留足够时间，避免队列等待超过客户端超时。部署入口仍需单独限制连接数、慢请求及请求体大小。

## 时限与断网

- 不提供离线宽限。最后可信确认来自服务端最近一次成功心跳。客户端可在内存记下请求发出时的单调时钟以安排下一次确认。客户端重启后先重新确认，不从缓存恢复使用权限。
- 在已知授权到期时间、下一次心跳失败、明确拒绝或确认超时时停止使用，以最早一项为准。示例每个请求超时 10 秒。按服务端当前建议间隔，除首次错峰外，正常收到响应后 60 秒再次上报，最迟在这次请求超时后暂停。客户端恢复运行时如果已错过确认窗口，先暂停并重新请求。
- 断网、连接超时、无响应及暂时的 HTTP 408、429、500、502、503、504 可退避重试。服务端明确标记不可重试时停止。重试最多 5 次，等待上限依次为 1、2、4、8、16 秒，每次从该上限的一半到上限间随机取值。遇到过载时在服务端建议的最短等待时间上再加随机延迟，单次不超过 16 秒，无法遵守建议值时停止。耗尽后停止循环，等待显式重新连接。
- 一次只发送一个请求。丢失响应时复用原设备和当前授权发起心跳，不重建绑定。恢复后清零退避次数，重新使用注册返回的 `heartbeat_interval` 秒数。服务端[席位超时](seats.md)仅用于回收并发名额，不给客户端额外使用时间。

## 会话与权益

- 示例在注册时请求短期设备会话，设置 `request_session` 为 `true`。授权 Key 仅随注册发给服务端。心跳携带 `Authorization: Bearer <session_token>` 和设备码、产品 ID、当前版本。注册未返回会话时直接停止，不回退到长期 Key 心跳。
- 当前授权由 `product_id`、`license_id`、`node_id` 共同标识。注册记录初始 `entitlement_version`。成功心跳只应用当前绑定更高版本的整份权益，空字符串 `feature_mask` 会清空已有功能。相同版本只延长会话，旧版本、身份不一致或缺少必要字段都会暂停，不能覆盖已确认的较新权益。
- 会话和在线许可只保存在进程内存中。心跳之间等待和网络请求均受 `expired_at` 与 `session_expires_at` 较早者的约束。订阅到期或会话失效后，即使随后续费，旧会话也不能自行恢复。用户重新确认并完成注册、首次心跳后才恢复使用。

## 演示

`go run ./cmd/demo-product` 按服务端建议间隔发送 3 次成功心跳，首个心跳立即发送。快速演练可指定 `-heartbeat-interval 1s`。该命令含创建产品和发证步骤，仅用于本地演练，实际分发的客户端无需管理令牌。使用以下命令验证错误响应、并发限制、断网、恢复、续费和重新绑定。

```bash
go test -count=1 ./api ./cmd/demo-product -run 'TestAccessFailure|TestHeartbeat|TestSession|TestDemoSession'
```
