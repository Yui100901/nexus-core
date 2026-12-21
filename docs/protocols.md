# 设备接入与协议选择

希望以最少代码维护设备在线时，先看[一条命令与一个 Go 调用](../examples/secure-access/README.md)。应用只持有公开配置。License 首次输入，后续正常心跳由设备密钥及短期会话完成。自行实现时同样需要校验响应、授权截止和[失败处理](heartbeat-client.md)。

> 启用[应用密钥与设备认证](author-security.md)后，注册、激活、续会话和心跳均须使用[加密消息](secure-wire.md)。以下直接发送 Key 或会话的接入方式仅适用于兼容产品。三协议可运行示例见 [secure-access](../examples/secure-access/README.md)。

只做订阅校验时，可选择 HTTPS、原生 WebSocket 或 MQTT。需要从服务端发起操作时，再按设备网络条件选择一种控制协议。一个节点可以为不同服务分别选择协议。对同一绑定的同一服务再次上报能力会改写上次的选择。

## 对照表

| 使用场景 | 谁连接谁 | 数据及回执 | 从这里运行 |
| --- | --- | --- | --- |
| 桌面软件、命令行工具、后台进程只校验授权 | 设备向服务端发 HTTP POST | 注册返回会话，心跳返回在线确认、权益与到期时间 | [完整 Bash 演练](api-examples.md) · [Go 示例](../cmd/demo-product/main.go) |
| 通过长连接校验授权 | 设备连接 `/access/ws` | 发送注册或激活帧，随后逐次发送心跳，逐条返回结果 | [消息格式](native-access.md) · [Go 客户端](../examples/access-ws/README.md) |
| 通过 Broker 校验授权 | 设备和服务端都主动连接 MQTT Broker | 独立请求与响应主题，QoS 1，逐条确认注册、激活和心跳 | [配置和 ACL](mqtt-access.md) · [Go 客户端](../examples/access-mqtt/README.md) |
| 同一内网内可提供回调地址的节点 | 服务端向节点的 HTTP 端点发 POST | 正文只有转换后的参数，在 HTTP 响应中返回结果 | [Python 回调示例](control-examples.md#http) |
| 防火墙后只允许主动出站的桌面程序 | 节点主动建立 WebSocket 长连接 | 同一连接接收指令、返回进度或结果 | [连接与上报](control-examples.md#websocket) · [Go 应答节点](../examples/ws-node/main.go) |
| 已使用消息代理的终端或网关 | 节点订阅 MQTT 主题，服务端向 Broker 发布 | QoS 1，节点执行后另用 HTTP 提交回执 | [本机 Broker 和示例](mqtt-integration.md#本机单次应答示例) · [Go 订阅节点](../examples/mqtt-node/main.go) |

**协议边界**　订阅接入和远控分开配置。WebSocket 订阅走 `/access/ws`，远控走 `/node-control/ws`。MQTT 订阅接入使用 `mqtt_access`，远控发布使用 `mqtt`。连接存活、MQTT 订阅确认及控制回执都不刷新在线席位。文档中的明文地址限于回环演练，跨主机使用 HTTPS、WSS 和受保护的 Broker 连接。

## 只接入授权

下面以 HTTP 为例。WebSocket 和 [MQTT 客户端](mqtt-access.md)可直接使用[原生消息](native-access.md)，不需要先发 HTTP 注册请求。

1. 业务后端发证并安全交付 Key。设备保存服务地址、稳定设备码、产品 ID、已发布的版本号和自己的凭据。不要内置管理员令牌。
2. 向 `POST /access/register` 提交上述身份字段与 `request_session: true`。如果同一绑定已有有效会话，优先复用会话心跳。轮换时需要原会话。参见[注册和会话示例](access-sessions.md)。
3. 立即向 `POST /access/heartbeat` 发送相同的设备、产品和版本，用 `Authorization: Bearer <session_token>` 认证。第一次收到匹配身份且 `online=true` 的成功响应后才开放订阅功能。
4. 按 `heartbeat_interval` 持续确认。应对[断网、会话失效和强制下线](heartbeat-client.md)时暂停使用，避免自动重新注册抵消管理员操作。续费由业务后端携带[订单操作号](license-renewal.md)完成，设备从后续成功心跳读取新的到期时间。

## 增加控制通道

先在独立环境开启 `NEXUS_CONTROL_ENABLED=true`。管理员定义服务并核对目标授权的[远控服务范围](license-management.md#远控服务范围)。节点用首次注册取得的 `node_token` 上报能力，不能复用心跳会话冒充节点凭据。

以下三种演练共用 [read_health 示例](control-examples.md#1-创建控制服务)的服务定义与参数。管理员只需定义一次服务。按下表逐项验证时，请保持心跳，切换协议后复查 `GET /node-capabilities?node_id=实际ID`。

| 步骤 | HTTP | WebSocket | MQTT |
| --- | --- | --- | --- |
| 开始接收 | 先监听可达回调地址，再上报端点 | 上报能力后以节点 Bearer 握手，等待 101 | 确认订阅后上报主题。示例自动完成 |
| 管理员提交 | 三种方式均向 `POST /control-commands` 提交 `sample_count: "3"` | 同左 | 同左 |
| 节点接收 | 指令 ID 来自 `X-Nexus-Command-ID` 请求头，正文为 `{"samples":3}` | 指令 ID、节点 ID、服务标识和 `payload` 组成消息 | 消息格式与 WebSocket 一致。核对主题和目标节点 |
| 节点回答 | 返回 2xx 与 `{"ok":true}` | 原连接提交 `command_id`、`status` 和 `result` | 使用节点令牌向 `POST /control-commands/{id}/complete` 回执 |
| 完成依据 | 管理员查询该指令，确认 `status=3` 且 `result.healthy=true` | 同左 | 同左，确认后续心跳不再列出该待办 |

三种方式都要区分「请求已接收」和「设备已执行」。传入 `sample_count: "11"` 应在派发前被拒绝。需要耗时执行、回执重试或处理失效指令时，先阅读[控制审计与恢复](control-audit.md)。

## 联调时常见的误判

- 管理台「接入调试」每次点击只发一次请求，需自行保持心跳。`ws-node` 和 `mqtt-node`只负责控制，不自动刷新订阅。
- 设备位于 NAT 后且没有入站映射时，服务端通常无法访问设备填报的内网回调地址。选用 WebSocket 或 MQTT。示例里的 `127.0.0.1` 指发起请求的进程所在机器或容器。
- 远控 WebSocket 握手必须设置 Authorization 请求头，普通网页的原生 WebSocket 构造器无法直接添加该请求头。可用支持握手头的设备程序。不要把令牌放进 URL。
- MQTT 主题和节点身份要同时核对。发布确认只说明 Broker 接受消息。断线时不要根据心跳中的待办编号猜测指令内容。

## 设备只能使用其他协议时

下面是已有设备网关的适配建议。Nexus Core 没有内置 gRPC 或 JSON-RPC 授权监听器。网关需要将设备请求转换为上文的两个 HTTP 接口，保持每台设备的真实身份和请求顺序。

| 设备侧协议 | 可以怎样映射注册和心跳 | 需要特别处理 |
| --- | --- | --- |
| gRPC | 两个一元 RPC 分别转发到 `/access/register` 和 `/access/heartbeat`，用 metadata 传会话 | 将截止时间与取消传给上游，保留业务 `code`、`reason` 和 `retryable`，授权拒绝不能统一转成网络不可用 |
| JSON-RPC 2.0 | 例如把 `license.register` 和 `license.heartbeat` 两个方法的 `params` 映射为各自的 JSON 请求体 | 使用请求 ID 配对，拒绝无响应的通知模式。收到对应成功响应后才允许使用，避免把上一轮响应误当作新确认 |

网关仅在上游确认后向对应设备返回可用状态。设备离线后应停止代发心跳。验收时先让两台设备争用一个席位，再从管理台强制下线，确认旧会话无法自动恢复。最后模拟断网并检查迟到响应不会重新启用授权。
