# 节点控制接口示例

本例读取测试节点的模拟运行状态。先在隔离环境按[启动说明](../README.md)设置 `NEXUS_ADMIN_TOKEN`，给服务进程设置 `NEXUS_CONTROL_ENABLED=true` 并重启。默认关闭远控。只需验证链路时，在同一台机器的仓库根目录、带相同管理员令牌的终端执行以下命令。

```bash
go run ./cmd/protocol-demo-product -server http://127.0.0.1:8080
```

示例程序会写入新的产品、版本、授权和控制服务，模拟 HTTP 和 WebSocket 节点，校验字段转换、非法输入和执行结果。完成时输出 `protocol demo completed`。MQTT 请单独运行 [Mosquitto 验收](mqtt-integration.md)。

## 手动接入前的准备

按[管理台开通流程](admin-guide.md#开通首份订阅)创建独立测试产品和授权。在「接入调试」注册后立即保存节点令牌，再发送一次成功心跳。演练期间每 60 秒手动刷新心跳，或由客户端持续上报。下列 Bash 示例用到 curl 和 jq，模拟 HTTP 接收端用到 Python 3。把注册响应 `data` 中的数字填入对应终端，示例值仅用于本机联调。跨主机使用 HTTPS 和 WSS。

| 凭据 | 如何使用 |
| --- | --- |
| 管理员令牌 | 仅在管理端创建服务、维护授权范围、下发和查询指令 |
| `data.node_token` | 在节点端单独保存为 `NEXUS_NODE_TOKEN`，仅供当前绑定上报能力、WebSocket 握手和提交回执 |
| `data.session_token` | 申请短期会话后用于心跳。远控接口不接受此令牌 |

开启远控后，首次注册或尚无节点凭据的绑定可领取 `node_token`。已领取的绑定再次注册可能省略该字段，保留原值。如需轮换，用原节点 Bearer 和原注册参数单独注册，省略 `request_session`，成功后保存新值、重连 WebSocket。详见[凭据遗失与轮换](auth.md)。

管理端终端执行以下初始化。确认 `data.control_enabled` 为 `true`。

```bash
BASE=http://127.0.0.1:8080
PRODUCT_ID=1
LICENSE_ID=1
NODE_ID=1
nexus_admin() {
  printf 'Authorization: Bearer %s\n' "${NEXUS_ADMIN_TOKEN:?}" |
    curl -qsS --max-time 15 -H @- -H 'Content-Type: application/json' "$@"
}
nexus_admin "$BASE/admin/session" | jq .data.control_enabled
```

节点端终端使用独立的环境。不要将管理员令牌分发给设备。

```bash
BASE=http://127.0.0.1:8080
NODE_ID=1
unset NEXUS_ADMIN_TOKEN
if [[ -z ${NEXUS_NODE_TOKEN:-} ]]; then
  read -rsp 'Node token: ' NEXUS_NODE_TOKEN && echo
fi
nexus_node() {
  printf 'Authorization: Bearer %s\n' "${NEXUS_NODE_TOKEN:?}" |
    curl -qsS --max-time 15 -H @- -H 'Content-Type: application/json' "$@"
}
```

## 1. 创建控制服务

管理员创建服务并检查当前授权的服务范围。

```bash
nexus_admin "$BASE/control-services" -d "$(jq -nc --argjson p "$PRODUCT_ID" '{
  product_id:$p, identifier:"read_health", name:"读取运行状态", service_type:"query",
  output_schema:{fields:{healthy:{source:"ok",type:"boolean"}}}
}')" | jq .
nexus_admin "$BASE/licenses/$LICENSE_ID/service-scope" | jq .data
```

- `identifier` 全局唯一。新服务默认启用。省略 `product_id` 创建通用服务，仍需有效绑定及服务权限。
- 确认 `data.services` 中 `read_health` 的 `allowed` 为 `true`。如需限制范围，按[远控服务范围](license-management.md#远控服务范围)操作。`PUT` 会整体替换名单。
- 服务定义的 `input_schema` 供描述输入。派发时由**节点能力的 `schema.fields`** 执行转换和校验，返回结果按服务的 `output_schema.fields` 转换。仅填写 JSON Schema 的 `properties` 不会触发字段约束。

## 2. 上报节点能力

同一节点的同一服务只能由一个有效绑定持有。以下协议选一种。同一绑定重复上报将更新协议、端点和字段映射。下面的 HTTP 接收端仅用于同机联调。

### HTTP

另开终端，运行仅监听本机回环地址的模拟节点。按 Ctrl+C 结束。

```bash
python3 - <<'PY'
from http.server import BaseHTTPRequestHandler, HTTPServer
import json

class Probe(BaseHTTPRequestHandler):
    def do_POST(self):
        data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        print(self.headers.get("X-Nexus-Command-ID"), data, flush=True)
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"ok": data == {"samples": 3}}).encode())

HTTPServer(("127.0.0.1", 19090), Probe).serve_forever()
PY
```

在节点终端上报能力。服务端向 `endpoint` 发 POST，请求体只有转换后的 JSON，指令 ID 在 `X-Nexus-Command-ID` 请求头中。示例将 `sample_count` 映射为整数 `samples`，缺省取 1，允许 1 至 10。

```bash
nexus_node "$BASE/node-capabilities" -d "$(jq -nc --argjson n "$NODE_ID" '{
  node_id:$n, service_identifier:"read_health",
  protocol:"http", endpoint:"http://127.0.0.1:19090/health",
  schema:{fields:{samples:{source:"sample_count",type:"integer",default:1,minimum:1,maximum:10}}}
}')" | jq .
```

接收端直接返回结果对象，例如 `{"ok":true}`。服务端将最终 HTTP 2xx（含 202）按同步成功处理，其他响应按失败处理，结果转换错误也会记为失败。接收端不会收到管理员或节点 Bearer。实际部署请限制可访问的目标和回调入口，指令 ID 用于去重，不能用于鉴别调用方。

### MQTT

可以直接运行[本机 MQTT 订阅节点](mqtt-integration.md#本机单次应答示例)。自行实现时，按 [Broker 配置](mqtt-integration.md)先完成认证和订阅。在上报示例中改用 `protocol:"mqtt"`，把 `endpoint` 改成该节点已订阅的具体主题，如 `"nodes/1/control/read_health"`。收到消息后使用第 5 节的 HTTP 接口回执。

### WebSocket

在节点终端上报 WebSocket 能力，省略 `endpoint`。确认返回的 `data.protocol` 为 `websocket`。

```bash
nexus_node "$BASE/node-capabilities" -d "$(jq -nc --argjson n "$NODE_ID" '{
  node_id:$n, service_identifier:"read_health", protocol:"websocket",
  schema:{fields:{samples:{source:"sample_count",type:"integer",default:1,minimum:1,maximum:10}}}
}')" | jq .
```

在同一终端进入仓库根目录，运行[单次应答示例](../examples/ws-node/main.go)。此示例只连接本机，若服务端口已修改，请同步调整 `-port` 和两端的 `BASE`。

```bash
NEXUS_NODE_TOKEN="${NEXUS_NODE_TOKEN:?}" go run ./examples/ws-node -node-id "$NODE_ID" -port 8080
```

看到 `ready node_id=…` 后，60 秒内在管理端执行第 3 节的下发命令。示例仅接受发给自身、有正整数指令 ID、参数仅含整数 `samples`（1 至 10）的 `read_health` 请求。它通过原连接返回模拟结果，输出 `replied command_id=… samples=3` 后退出。管理员应见 `data.status=3` 和 `data.result.healthy=true`。再次联调需重新运行示例。示例不负责注册、心跳或自动重连。

自行实现时，节点用支持握手请求头的客户端连接 `ws://127.0.0.1:8080/node-control/ws?node_id=1`，将查询参数替换为实际编号。握手带 `Authorization: Bearer <node_token>`，令牌不要放入 URL。收到 101 后再下发。

连接按绑定保存在当前进程，同一绑定的新连接会替换旧连接。多进程部署时，握手和下发请求要到达同一进程。WebSocket 不能替代授权心跳。

## 3. 创建并下发控制指令

管理员先确认当前协议和端点符合预期，再提交读请求。

```bash
nexus_admin "$BASE/node-capabilities?node_id=$NODE_ID" | jq .data
nexus_admin "$BASE/control-commands" -d "$(jq -nc --argjson n "$NODE_ID" '{
  node_id:$n, service_identifier:"read_health", payload:{sample_count:"3"}
}')" | jq .
```

保存 `data.id`。在 HTTP 示例中，节点收到 `{"samples":3}`，管理端应见 `data.status=3` 及 `data.result.healthy=true`。改用 `"11"` 应在派发前返回 400，模拟节点不会收到新请求。创建接口的 HTTP 200 也可能带失败状态，务必核对 `data.status`。

## 4. 协议消息格式

MQTT 与 WebSocket 收到的消息多一层指令信息。下例假设节点 ID 为 1，指令 ID 为 10。

```json
{"command_id":10,"node_id":1,"service_identifier":"read_health","payload":{"samples":3}}
```

WebSocket 节点通过原连接发送 JSON 回执。长任务应在 `control.dispatch_timeout_seconds`（默认 5 秒）内先回复 `{"command_id":10,"status":"running","result":{}}`，再发送终态。首次响应超时会记为状态 5，事后成功回执无法覆盖。单条上行消息上限为 1 MiB。

```json
{"command_id":10,"status":"success","result":{"ok":true}}
```

## 5. 异步回执

MQTT 节点、已返回 `running` 的 WebSocket 节点或需要补交结果的节点，使用原指令 ID 和当前绑定的节点凭据。只在实际执行后提交相应结果。

```bash
COMMAND_ID=10
nexus_node "$BASE/control-commands/$COMMAND_ID/complete" \
  -d '{"status":"success","result":{"ok":true}}' | jq .
```

`status` 使用 `running`、`success`、`failed` 或 `timeout`。错误文本可放入 `error_message`。所有回执都会执行输出转换，若输出含必填字段，进度和错误回执也须满足约束。

## 6. 心跳待执行摘要

读取心跳响应的 `data.pending_control`，例如 `{"count":1,"command_ids":[10]}`。`count` 统计当前绑定有权限处理的全部在途指令，ID 按降序最多返回 10 项。权限收紧时数量与 ID 一并过滤，恢复后可再次出现。摘要只提供线索，不包含指令内容，也不会触发重新投递。

## 7. 查询指令结果

管理员把下列编号替换为创建时的 `data.id`，核对指令与审计。

```bash
COMMAND_ID=10
nexus_admin "$BASE/control-commands/$COMMAND_ID" | jq .data
nexus_admin "$BASE/audit-logs?resource_type=control_command&resource_id=$COMMAND_ID" | jq .data
```

| 状态 | 含义 |
| --- | --- |
| 0 / 1 / 2 | 待发送 / 已开始派发 / 执行中 |
| 3 / 4 / 5 | 执行成功 / 失败 / 超时 |
| 6 | 原绑定失效，停止等待回执 |

如遇 HTTP 202、回执冲突、长期停留在状态 1 或 2，参见[派发审计与回执恢复](control-audit.md)。
