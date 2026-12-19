# 节点控制接口示例

本文档记录节点控制链路的最小调用顺序。示例假设服务端地址为 `http://localhost:8080`，并且已经完成产品、版本、License 创建，以及节点注册，已拿到 `node_id` 及本次绑定的 `node_token`。先在服务端开启 `NEXUS_CONTROL_ENABLED=true`。下面的管理请求使用管理员令牌。设备端只使用自身的节点令牌（示例中存放在 `NEXUS_NODE_TOKEN`），不要把管理员凭据交给设备。

## 1. 创建控制服务

控制服务是服务端定义的能力，例如 `restart_process`。

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/control-services \
  -H "Content-Type: application/json" \
  -d '{
    "product_id": 1,
    "identifier": "restart_process",
    "name": "Restart Process",
    "service_type": "command",
    "input_schema": {
      "type": "object",
      "properties": {
        "process_name": {"type": "string"},
        "delay_seconds": {"type": "integer"}
      },
      "required": ["process_name"]
    },
    "output_schema": {
      "type": "object"
    }
  }'
```

## 2. 上报节点能力

节点能力声明某个节点支持的服务、节点侧字段 Schema 和通信协议。

### HTTP 节点

HTTP 协议下，`endpoint` 表示节点接收命令的 URL。

```bash
curl -H "Authorization: Bearer $NEXUS_NODE_TOKEN" -X POST http://localhost:8080/node-capabilities \
  -H "Content-Type: application/json" \
  -d '{
    "node_id": 1,
    "service_identifier": "restart_process",
    "protocol": "http",
    "endpoint": "http://127.0.0.1:19090/control/restart",
    "schema": {
      "fields": {
        "proc": {"source": "process_name", "type": "string", "required": true},
        "delay": {"source": "delay_seconds", "type": "integer", "default": 0}
      }
    }
  }'
```

### MQTT 节点

MQTT 协议下，`endpoint` 表示服务端发布命令的 topic。服务端需要在 `config-dev.yml` 中配置 `mqtt.broker_url`。完整的发布、订阅、心跳和回执验证见 [Mosquitto 集成测试](mqtt-integration.md)。

```bash
curl -H "Authorization: Bearer $NEXUS_NODE_TOKEN" -X POST http://localhost:8080/node-capabilities \
  -H "Content-Type: application/json" \
  -d '{
    "node_id": 1,
    "service_identifier": "restart_process",
    "protocol": "mqtt",
    "endpoint": "nodes/1/control/restart_process",
    "schema": {
      "fields": {
        "proc": {"source": "process_name", "type": "string", "required": true}
      }
    }
  }'
```

### WebSocket 节点

WebSocket 协议下，节点不需要提供 `endpoint`，而是主动连接服务端：

```text
ws://localhost:8080/node-control/ws?node_id=1
```

WebSocket 握手请求头需携带 `Authorization: Bearer <node_token>`，令牌不要放入 URL。服务端会在创建控制指令时按 `node_id` 找到该连接并发送命令。

## 3. 创建并下发控制指令

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/control-commands \
  -H "Content-Type: application/json" \
  -d '{
    "node_id": 1,
    "service_identifier": "restart_process",
    "payload": {
      "process_name": "worker",
      "delay_seconds": "3"
    }
  }'
```

服务端会根据节点能力中的 `schema.fields` 把标准 payload 转换为节点 payload。例如上面的请求会被转换为：

```json
{
  "proc": "worker",
  "delay": 3
}
```

## 4. 协议消息格式

MQTT 和 WebSocket 下发给节点的消息格式一致：

```json
{
  "command_id": 10,
  "node_id": 1,
  "service_identifier": "restart_process",
  "payload": {
    "proc": "worker",
    "delay": 3
  }
}
```

WebSocket 节点执行后返回：

```json
{
  "command_id": 10,
  "status": "success",
  "result": {
    "ok": true
  }
}
```

`status` 可取 `success`、`running`、`failed`、`timeout`。

## 5. 异步回执

MQTT 节点或无法保持 WebSocket 响应等待的节点，可以在执行完成后通过 HTTP 回执更新指令状态：

```bash
curl -H "Authorization: Bearer $NEXUS_NODE_TOKEN" -X POST http://localhost:8080/control-commands/10/complete \
  -H "Content-Type: application/json" \
  -d '{
    "status": "success",
    "result": {
      "ok": true
    }
  }'
```

服务端会根据控制服务的 `output_schema` 转换并记录返回结果。

## 6. 心跳待执行摘要

节点心跳响应会包含待处理控制任务摘要：

```json
{
  "online": true,
  "pending_control": {
    "count": 1,
    "command_ids": [10]
  }
}
```

`count` 统计当前绑定下仍有权限处理的全部在途指令，`command_ids` 按 ID 降序最多返回 10 项。收紧服务范围会同时过滤数量和 ID。恢复权限后，原绑定仍能看到未结束的指令。

## 7. 查询指令结果

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" http://localhost:8080/control-commands/10
```

状态值说明：

- `0`：pending，待发送。
- `1`：sent，已发送。
- `2`：running，执行中。
- `3`：success，执行成功。
- `4`：failed，执行失败。
- `5`：timeout，执行超时。
- `6` 表示绑定已失效，服务端停止等待回执。参见[绑定失效和临时权限收紧](control-audit.md#绑定失效和临时权限收紧)。

## 8. 协议转换测试产品

需要完整验证字段映射、类型转换、默认值、枚举、范围、格式校验和输出转换时，可以使用协议转换测试产品：

```bash
go run ./cmd/protocol-demo-product -server http://localhost:8080
```

该测试产品会自动创建产品、License、节点和控制服务，并分别通过 HTTP 和 WebSocket 模拟节点侧协议，验证服务端转换后的节点 payload。
