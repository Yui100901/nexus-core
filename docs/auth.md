# 管理与节点认证

> 启用[应用密钥与设备认证](author-security.md)后，注册、激活、续会话和心跳均须使用[加密消息](secure-wire.md)。以下直接发送 Key 或会话的接入方式仅适用于兼容产品。三协议可运行示例见 [secure-access](../examples/secure-access/README.md)。

## 选择凭据

| 凭据 | 如何取得 | 发送位置 |
| --- | --- | --- |
| 管理员令牌 | 共享令牌或[具名管理员的个人令牌](admin-roles.md) | 管理 API 的 Bearer 请求头 |
| License Key | 管理端[发证时一次性交付](license-key-handling.md) | 注册请求体中的 `license_key`，或旧客户端的心跳请求体 |
| 短期接入会话 | 注册时请求 `request_session: true`，读取 `data.session_token` | 心跳或轮换接入会话时的 Bearer 请求头 |
| 远控节点令牌 | 服务开启远控后，从符合签发条件的注册响应读取 `data.node_token` | 能力上报、远控 WebSocket 握手、指令回执或轮换节点令牌时的 Bearer 请求头 |

[原生 WebSocket](native-access.md) 和 [MQTT](mqtt-access.md) 在每条消息中使用顶层 `token` 传原始令牌。HTTP 每次请求最多发送一个 `Authorization: Bearer <令牌>`。首次注册只带请求体，允许同次领取会话和远控凭据。两种令牌都要轮换时分两次注册，分别携带对应的旧令牌和原始 Key。心跳使用会话时省略 Key，同时提交 Key 和会话会收到 HTTP 400。可直接运行[发证与会话首跳示例](api-examples.md)。

MQTT 的 Broker 账号只控制连接和主题读写，无法代替授权凭据。每台设备使用独立的请求与响应主题。请把 Broker 纳入可信环境，并按[设备 ACL 示例](mqtt-access.md)限制明文凭据的可见范围。

## 启用管理接口

单令牌模式在服务进程的环境中设置 `NEXUS_ADMIN_TOKEN`，建议由密钥管理系统提供至少 32 字节的随机值，编码为不含空格的字符串。配置更改后重启服务。没有配置时，服务拒绝所有管理请求。请用 HTTPS 和 WSS 传输凭据，避免在 URL、浏览器构建产物、仓库及代理日志中保留凭据。

管理台和管理脚本使用管理员令牌认证。使用 `GET /admin/session` 验证凭据，响应中的 `data.control_enabled` 表明当前是否开启远控。单令牌模式采用共享管理员身份，审计记录用 `admin` 表示，不区分共享令牌的个人。轮换令牌时请同步更新获准使用管理接口的调用方。

启用[具名管理员与二次验证](admin-roles.md)时，用 `NEXUS_ADMIN_USERS_FILE` 取代共享令牌。管理接口还检查账号权限，写操作需提交 `X-Nexus-OTP`，业务审计按账号区分。

| 接口 | 要求 |
| --- | --- |
| `GET /health` | 公开健康检查 |
| `POST /access/register` | 设备码、License Key、产品和版本，可申请[短期接入会话](access-sessions.md) |
| `POST /access/heartbeat` | 设备码、产品和版本，携带接入会话或原 License Key |
| `GET /access/ws` | 无查询参数，逐帧提供 Key 或会话，不要求管理员或远控权限 |
| `POST /node-capabilities`、`GET /node-control/ws?node_id=…`、`POST /control-commands/:id/complete` | 已开启远控且持有对应绑定的节点令牌 |
| 其他业务接口，包括兼容路由、控制服务管理、指令下发、审计和启用的 Swagger 路由 | 管理员令牌，控制相关入口还要求开启远控 |

- 受保护路由缺少认证头、重复发送认证头或格式错误时返回 HTTP 401。普通管理请求令牌错误时检查环境变量、服务重启和代理转发。即使已在管理台登录，直接在地址栏打开 Swagger 页面也不会自动带上管理请求头。
- 已携带 Bearer 但远控未开启、用管理员身份代替节点回执或使用无效节点令牌时，远控接口返回 HTTP 403。开启远控后仍需通过服务范围和绑定校验。
- 注册和心跳由接入逻辑独立校验，凭据缺失可能返回 400。被拒绝时按[心跳错误原因](heartbeat-client.md)处理。跨域预检返回 204，不执行业务操作。

## 启用远控和升级节点

远控默认关闭。仅在需要时给服务进程设置 `NEXUS_CONTROL_ENABLED=true`。关闭时不会签发节点令牌，常规注册和心跳继续工作。升级时先完成数据库迁移，再让设备注册并重新上报能力。已有的能力和指令没有绑定归属时不能用于下发或回执。

1. 节点调用 `POST /access/register`。成功后，首次注册或存量无令牌绑定会在 `data.node_token` 收到随机凭据。请安全保存并按设备和 License 隔离。数据库仅保存摘要。首次领取者由设备码和有效 License 确定，共用 License 时请在可信环境完成首次注册，使用独立且不可预测的设备码。
2. 在上报能力、远控 WebSocket 握手和 HTTP 回执的请求头中携带 `Authorization: Bearer <节点令牌>`。节点编号用于定位资源。客户端应使用支持设置握手请求头的 WebSocket 实现，避免将令牌放在查询参数中。
3. 服务按节点、具体绑定、License 与服务权限核验。通用服务也要求有效绑定。能力关联的绑定必须仍然有效，其他授权无法代为执行。WebSocket 每次下发和回执都会复核权限。被封禁、解绑、吊销或过期的连接不能继续执行受限操作。
4. HTTP 控制可以直接返回结果。MQTT 节点可调用 HTTP 回执接口，WebSocket 节点可用原连接返回含 `command_id`、`status` 和 `result` 的消息。终态相同且结果、错误信息一致的回执可以按 ID 重试，冲突回执返回 409。详见[派发审计与回执恢复](control-audit.md)。

已签发节点令牌的绑定再次注册时，不携带正确的原节点令牌也可能注册成功，但响应中不会重复提供 `node_token`。只轮换远控令牌时，注册请求体包含设备码、产品 ID、当前版本和原 Key，省略 `request_session`，请求头携带原节点 Bearer。确认返回了新 `node_token` 再更新本地凭据并重建 WebSocket 连接。轮换后原节点令牌失效，原接入会话保持不变。

遗失令牌时，管理员核实设备归属后可用 `DELETE /node-bindings` 提交 `node_id` 和 `license_id` 解绑。设备在可信环境重新注册并上报能力，原绑定的未完成指令和旧能力不会被新登记沿用。
