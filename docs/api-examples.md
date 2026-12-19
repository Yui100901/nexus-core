# API 示例

本文档补充 License、节点、访问接入、监控和审计接口的常用调用示例。示例假设服务端地址为 `http://localhost:8080`。

管理请求从环境变量 `NEXUS_ADMIN_TOKEN` 读取管理员令牌。请先按[认证说明](auth.md)配置。客户端注册和心跳不应携带管理员令牌。完整 Key 仅在[首次发放](license-key-handling.md)时返回。续期重试请参阅[续期幂等规则](license-renewal.md)。

## 通用查询参数

列表接口统一支持：

- `page`：页码，默认 `1`。
- `page_size`：每页数量，默认 `50`，最大 `200`。
- `limit`：兼容旧调用，传入后等同于 `page_size`。

例如：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" "http://localhost:8080/monitor/nodes/heartbeats?page=1&page_size=20"
```

## 产品与版本

创建产品：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/products \
  -H "Content-Type: application/json" \
  -d '{
    "name": "Demo Product",
    "description": "用于接口联调的测试产品"
  }'
```

创建并立即发布版本：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/products/versions \
  -H "Content-Type: application/json" \
  -d '{
    "product_id": 1,
    "version_code": "1.0.0",
    "release_method": 0
  }'
```

创建定时发布版本：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/products/versions \
  -H "Content-Type: application/json" \
  -d '{
    "product_id": 1,
    "version_code": "1.1.0",
    "release_date": "2026-07-01T10:00:00+08:00",
    "release_method": 1
  }'
```

定时发布版本会持久化在数据库中，服务启动后会自动扫描并发布到期版本。

产品删除采用保护策略：存在关联 License 或控制服务定义时会返回冲突错误，需要先处理依赖关系。

## License 管理

创建 License：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/licenses \
  -H "Content-Type: application/json" \
  -d '{
    "product_id": 1,
    "validity_hours": 720,
    "max_nodes": 2,
    "max_concurrent": 1,
    "remark": "demo license"
  }'
```

批量创建 License：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/licenses/batch \
  -H "Content-Type: application/json" \
  -d '{
    "product_id": 1,
    "validity_hours": 720,
    "max_nodes": 2,
    "max_concurrent": 1,
    "count": 10
  }'
```

单发及批量发放仅在创建响应中返回完整 Key，请立即安全保存。查询仅提供脱敏尾号，详见[凭据交付与迁移](license-key-handling.md)。

列表与详情的 `activated_at`、`expired_at` 返回实际时间，未激活时均为 `null`。`current_node_count` 统计绑定数。按 `status` 查询时，服务先用同一时刻判断实际状态，再分页。状态值为 0 未激活、1 有效、2 已过期、3 已吊销。

更新时只发送需要改变的字段。以下示例先只修改备注，再单独调整配额与功能掩码。两个上限显式传 0 表示不限，负数和空对象会被拒绝。用 `remark: null` 清除备注，用 `feature_mask: ""` 清除功能掩码。

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" http://localhost:8080/licenses/1
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" 'http://localhost:8080/licenses?license_key_suffix=1234'
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/licenses/lookup \
  -H "Content-Type: application/json" \
  -d '{"license_key":"YOUR_LICENSE_KEY"}'

curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X PATCH http://localhost:8080/licenses/1 \
  -H "Content-Type: application/json" \
  -d '{"remark": "已核对订阅"}'

curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X PATCH http://localhost:8080/licenses/1 \
  -H "Content-Type: application/json" \
  -d '{"max_nodes": 3, "max_concurrent": 2, "feature_mask": "control"}'

curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/licenses/1/renew \
  -H "Content-Type: application/json" \
  -d '{"extra_hours": 168}'

curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/licenses/1/revoke
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/licenses/1/restore
```

过期 License 可以通过正向续期恢复；吊销 License 需要先调用恢复接口，再执行续期。

## 注册与心跳

节点首次接入：

```bash
curl -X POST http://localhost:8080/access/register \
  -H "Content-Type: application/json" \
  -d '{
    "device_code": "demo-node-001",
    "license_key": "YOUR_LICENSE_KEY",
    "product_id": 1,
    "version_code": "1.0.0"
  }'
```

节点心跳：

```bash
curl -X POST http://localhost:8080/access/heartbeat \
  -H "Content-Type: application/json" \
  -d '{
    "device_code": "demo-node-001",
    "license_key": "YOUR_LICENSE_KEY",
    "product_id": 1,
    "version_code": "1.0.0"
  }'
```

心跳响应会包含 `pending_control`，用于提示节点是否存在待处理控制任务摘要。

## 节点管理

查询和更新节点：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" http://localhost:8080/nodes/1
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" http://localhost:8080/node-devices/demo-node-001

curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X PATCH http://localhost:8080/nodes/1 \
  -H "Content-Type: application/json" \
  -d '{"metadata": "{\"os\":\"windows\",\"version\":\"1.0.0\"}"}'
```

封禁、解封和解绑：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/nodes/1/ban \
  -H "Content-Type: application/json" \
  -d '{"reason": "manual review"}'

curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/nodes/1/unban

curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X DELETE http://localhost:8080/node-bindings \
  -H "Content-Type: application/json" \
  -d '{"node_id": 1, "license_id": 1}'
```

## 监控与审计

在线摘要：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" http://localhost:8080/monitor/online
```

节点最近心跳：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" "http://localhost:8080/monitor/nodes/heartbeats?page=1&page_size=20"
```

审计日志：

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" "http://localhost:8080/audit-logs?resource_type=license&resource_id=1&page=1&page_size=20"
```

## 节点强制下线

服务端可以将任意节点置为强制下线状态。强制下线后，节点继续发送心跳会收到 `403`；节点重新执行 `/access/register` 注册或握手时，服务端会恢复节点为正常状态并允许后续心跳。产品侧检测到 `403` 后的退出、重试或提示策略由产品自行实现。

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/nodes/1/force-offline \
  -H "Content-Type: application/json" \
  -d '{"reason": "operator requested"}'

curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X POST http://localhost:8080/nodes/1/restore-online
```
