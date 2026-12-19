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
    "release_date": "2030-07-01T10:00:00+08:00",
    "release_method": 1
  }'
```

定时发布使用包含时区的时间，请将示例日期换成需要的未来时刻。服务启动后会自动补发已到期的排期。保存草稿请使用 `"release_method": 2` 并省略 `release_date`。参阅[发布规则与旧版草稿核对](product-releases.md)。

管理端可通过 `PATCH /products/{id}` 单独更新产品状态。下面的示例会立即停用产品 1，拒绝该产品的新注册、重连、心跳和远控，并释放其在线席位。改回 1 后，客户端需要重新通过正常校验。废弃（3）同样立即生效。参阅[产品停用与恢复](product-status.md)。

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" -X PATCH http://localhost:8080/products/1 \
  -H "Content-Type: application/json" \
  -d '{"status": 2}'
```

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
    "feature_mask": "tier.pro",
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
    "feature_mask": "tier.basic",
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

归档前，过期 License 可以正向续期，吊销 License 需要先恢复再续期。批量归档须先调用 `POST /license-cleanups/preview`，默认排除已吊销授权。归档后只能重新发放，详见[归档范围与历史查询](license-archive.md)。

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

注册和每次成功心跳都会返回当前授权的[功能快照](license-management.md#客户端功能同步)。升级、降级或清空功能后，客户端可直接应用心跳中的新版本。正常响应中的 `pending_control` 提供待处理的控制任务摘要，摘要查询失败时该字段可能省略。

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

### 解绑、删除与重新注册

以下管理接口需要管理员凭证。解绑和删除在事务提交后立即释放对应的[在线席位](seats.md)。写入审计失败时，服务会回滚该次操作。

| 接口 | 成功后的状态 |
| --- | --- |
| `DELETE /node-bindings` | 按请求体的 `node_id` 和 `license_id` 解除一条绑定，保留节点。 |
| `DELETE /licenses/{id}/bindings` | 解除该授权的全部绑定，绑定计数归零，其他授权保持不变。 |
| `DELETE /nodes/{id}` | 删除指定节点，解除其全部绑定。旧节点的审计记录继续保留。 |
| `DELETE /node-cleanups/unbound` | 只删除没有有效绑定的节点，返回实际删除数 `data.deleted`。已解绑和软删除的关系均不计入有效绑定。空库或重复清理返回 0。 |

只解绑时，客户端可以用原设备码和有效授权重新调用 `POST /access/register`，继续使用原节点 ID。重绑仍受 `max_nodes` 限制，重复注册同一绑定只计一次。旧版本清理产生的软删除绑定会在重绑时自动恢复。

删除节点或清理无绑定节点后，使用原设备码重新注册会创建**新节点 ID**，只建立本次申请的绑定。服务将旧节点的设备码替换为唯一归档值，并以旧节点 ID 写入 `device_code_reused` 审计，记录原设备码和新节点 ID。若需阻止设备再次注册，请保留该节点并使用封禁功能。

重新绑定或删除后重新登记均不会继承原控制凭证、控制能力和待执行指令。开启控制功能时，客户端应保存新返回的 `node_token`，并重新上报能力。首个成功心跳才占用在线席位。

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
