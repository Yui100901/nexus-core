# 订阅与设备 API 示例

> 启用[应用密钥与设备认证](author-security.md)后，注册、激活、续会话和心跳均须使用[加密消息](secure-wire.md)。以下直接发送 Key 或会话的接入方式仅适用于兼容产品。三协议可运行示例见 [secure-access](../examples/secure-access/README.md)。

本页演示 HTTP。设备也可通过[原生 WebSocket](native-access.md) 或 [MQTT](mqtt-access.md) 完成注册、激活和心跳。

首次接入可先完成[本地启动](quickstart.md)，再执行下方演练。管理脚本用[管理员 Bearer](auth.md)，设备用自己的 License Key 注册并申请[接入会话](access-sessions.md)。正式客户端只需实现注册与心跳，勿打包管理员令牌。

## 从发证到确认续期

在**独立测试库**上用 Linux Bash、curl 和 jq 执行整段。运行前在同一个终端设置服务端使用的 `NEXUS_ADMIN_TOKEN`，若本地端口不同，可设置 `NEXUS_BASE_URL`。每次会创建一个新产品、一份 720 小时授权和一个测试节点。脚本只输出核对结果，退出后丢弃测试 Key 和会话，业务记录会留在测试库中。

```bash
(
  set +x
  set -euo pipefail
  : "${NEXUS_ADMIN_TOKEN:?请先设置测试实例的管理令牌}"
  base=${NEXUS_BASE_URL:-http://127.0.0.1:8080}
  base=${base%/}
  tag="$(date +%s)-$RANDOM"

  # 通过文件描述符传递请求头，避免把令牌展开到 curl 命令行。
  nexus_admin() {
    curl -qfsS --max-time 15 -H 'Content-Type: application/json' \
      -H @<(printf 'Authorization: Bearer %s\n' "$NEXUS_ADMIN_TOKEN") "$@"
  }

  # 管理端创建产品、立即发布 1.0.0，再给该产品发证。
  product=$(nexus_admin "$base/products" -d "{\"name\":\"sample-$tag\"}" | jq -er '.data.id')
  nexus_admin "$base/products/versions" \
    -d "{\"product_id\":$product,\"version_code\":\"1.0.0\",\"release_method\":0}" |
    jq -e '.data.status == 1' >/dev/null
  issued=$(nexus_admin "$base/licenses" \
    -d "{\"product_id\":$product,\"validity_hours\":720,\"max_nodes\":2,\"max_concurrent\":1,\"feature_mask\":\"tier.pro\"}")
  license=$(jq -er '.data.id' <<<"$issued")

  # 设备只在注册请求体中发送 Key。将响应中的会话单独用于心跳。
  device=$(jq -cn --arg d "sample-$tag" --argjson p "$product" \
    '{device_code:$d,product_id:$p,version_code:"1.0.0"}')
  registered=$(jq -c --argjson device "$device" \
    '$device + {license_key:.data.license_key,request_session:true}' <<<"$issued" |
    curl -qfsS --max-time 15 -H 'Content-Type: application/json' --data-binary @- "$base/access/register")
  node=$(jq -er '.data.node_id' <<<"$registered")
  session=$(jq -er '.data.session_token' <<<"$registered")
  nexus_beat() {
    curl -qfsS --max-time 15 -H 'Content-Type: application/json' \
      -H @<(printf 'Authorization: Bearer %s\n' "$session") -d "$device" "$base/access/heartbeat"
  }
  first=$(nexus_beat)
  jq -e --argjson n "$node" --argjson l "$license" --argjson p "$product" \
    '.data | .online and .node_id == $n and .license_id == $l and .product_id == $p' <<<"$first" >/dev/null

  # 用同一订单号重复提交两次，只应增加 24 小时。
  for attempt in 1 2; do
    nexus_admin "$base/licenses/$license/renew" \
      -d "{\"operation_id\":\"order-$tag\",\"extra_hours\":24}" >/dev/null
  done
  nexus_admin "$base/licenses/$license" |
    jq -e '.data | .status == 1 and .current_node_count == 1 and .validity_hours == 744' >/dev/null
  nexus_admin "$base/audit-logs?resource_type=license&resource_id=$license&action=renew" |
    jq -e '(.data | length) == 1 and .data[0].data.extra_hours == 24' >/dev/null
  nexus_admin "$base/monitor/online" |
    jq -e --argjson n "$node" --argjson l "$license" \
      'any(.data.nodes[]; .node_id == $n and .license_id == $l)' >/dev/null

  # 提前续费沿用原会话。再次心跳应得到更新后的权益版本和到期时间。
  revision=$(jq -er '.data.entitlement_version' <<<"$first")
  expiry=$(jq -er '.data.expired_at' <<<"$first")
  nexus_beat | jq -e --argjson v "$revision" --arg old "$expiry" \
    '.data | select(.online and .entitlement_version > $v and .expired_at != $old)
     | {product_id,license_id,node_id,online,feature_mask,entitlement_version,expired_at}'
)
```

预期最后输出 `online: true`、`feature_mask: "tier.pro"` 和更新后的到期时间。脚本为了快速验证连续发送两次心跳，实际客户端应按注册返回的 `heartbeat_interval` 秒数定时上报。脚本退出后停止心跳，席位最多再保留 120 秒，设备绑定继续保留。

## 请求与响应约定

- 带请求体时使用 `Content-Type: application/json`。下面的数字 ID 仅为示例，请取创建或查询响应中的实际 ID。路径末尾不要额外添加斜杠，服务端关闭了尾斜杠重定向。
- 成功时通常返回 HTTP 200，业务码为 `code: 200`。例如 `GET /health` 返回 `{"code":200,"message":"ok","data":{"status":"ok"}}`。部分写操作只返回消息或字符串，读取最新状态请再查询详情。
- 遇到 HTTP 错误时查看响应体。400 常见于字段不合法，401 先检查管理凭据，403 检查权限与业务状态，404 检查资源 ID，409 核对当前状态和配额。注册与心跳要按 [reason 和 retryable](heartbeat-client.md) 决定是否重试。示例的 `curl -f` 会隐藏错误体，本地排查时可移除该选项并用 `-w '\n%{http_code}\n'` 查看状态码，避免打印含 Key 或令牌的成功响应。

成功时 HTTP 状态和 `code` 均为 200，`message` 为 `ok`。三个操作的 `data` 如下。

| 请求 | 成功时的 data | 复核方式 |
| --- | --- | --- |
| `POST /licenses/{id}/renew` | `renew success` | 按订单号核对续期记录 |
| `DELETE /licenses/{id}/bindings` | `bindings cleared` | 确认绑定数归零 |
| `DELETE /licenses/{id}` | `license archived` | 在归档记录中按授权 ID 查询 |

旧版的后两项也会返回 `renew success`。客户端应按操作、状态码和业务结果判断，避免依赖提示文本。

## 通用查询参数

下表列表查询将结果数组放在 `data` 中。默认 `page=1&page_size=50`，每页最多 200 条。正数 `limit` 会覆盖 `page_size`。未提供分页总数，取下一页直到不足一页。

| 查询示例 | 结果 |
| --- | --- |
| `GET /products?name=sample&status=1` | 按名称模糊查找已启用产品，包含版本列表 |
| `GET /licenses?product_id=1&status=2&page=1&page_size=20` | 按实际状态筛选该产品的过期授权 |
| `GET /licenses?license_key_suffix=1234` | 按末尾 1 至 4 位字母或数字筛选，尾号可重复 |
| `GET /nodes?device_code=sample&status=0` | 按设备码模糊查找正常节点 |
| `GET /monitor/nodes/heartbeats?page=1&page_size=20` | 按最近心跳时间倒序查询节点，未上报者排在最后 |
| `GET /audit-logs?resource_type=license&resource_id=42&action=renew` | 按审计记录 ID 倒序查询授权 42 的续期操作 |

## 产品与版本

使用 `GET /products/1` 读取产品的 `versions` 和 `min_supported_version_id`。客户端上报版本字符串 `version_code`，管理操作使用版本记录的数字 ID `version_id`。最低版本按**发布时间**比较，服务端要求目标版本可用且发布时间不早于最低版本。

| 操作 | 接口 | JSON 请求体示例 |
| --- | --- | --- |
| 保存草稿 | `POST /products/versions` | `{"product_id":1,"version_code":"1.1.0","release_method":2}` |
| 排期发布草稿 | `POST /products/versions/release` | `{"product_id":1,"version_id":8,"release_date":"2030-07-01T10:00:00+08:00"}` |
| 将已发布版本设为最低版本 | `POST /products/min-supported-version` | `{"product_id":1,"version_id":8}` |
| 废弃旧版本 | `POST /products/versions/deprecate` | `{"product_id":1,"version_id":7}` |
| 停用产品 | `PATCH /products/1` | `{"status":2}` |

新建时可直接用 `release_method: 1` 和带时区的 `release_date` 排期，已到期的排期会立即发布。产品停用或废弃会释放在线席位。删除前需先处理关联授权和控制服务。详见[发布规则](product-releases.md)和[停用与恢复](product-status.md)。

## License 管理

| 操作 | 接口 | JSON 请求体示例或结果 |
| --- | --- | --- |
| 批量发证 | `POST /licenses/batch` | `{"product_id":1,"validity_hours":720,"max_nodes":2,"max_concurrent":1,"feature_mask":"tier.pro","count":10}` |
| 查询详情 | `GET /licenses/42` | `activated_at`、`expired_at` 在激活前均为 `null` |
| 按完整 Key 查找 | `POST /licenses/lookup` | `{"license_key":"<原始 Key>"}` |
| 修改配额与功能 | `PATCH /licenses/42` | `{"max_nodes":3,"max_concurrent":2,"feature_mask":"tier.pro"}` |
| 清除备注 | `PATCH /licenses/42` | `{"remark":null}` |
| 续期 | `POST /licenses/42/renew` | `{"extra_hours":168,"operation_id":"order-00042-01"}` |
| 强制下线 | `POST /licenses/42/force-offline` | 无请求体。保留绑定，要求各设备分别重新注册 |
| 吊销、恢复 | `POST /licenses/42/revoke`、`POST /licenses/42/restore` | 无请求体。吊销期间持续计时，恢复后核对到期时间 |

- 批量数量 `count` 为 1 至 1000。仅发证时返回完整 Key，单发见 `data.license_key`，批量见 `data[].license_key`。查询只含 `license_key_hint`，完整 Key 不得进入 URL。参阅[交付与迁移](license-key-handling.md)。
- 授权状态为 0 未激活、1 有效、2 过期、3 吊销。两个上限为 0 时分别表示不限绑定数、不限并发数。降低并发上限时优先保留最早上线的设备。详见[局部更新与筛选](license-management.md)。
- 每笔续期使用新的 `operation_id`，重试同一笔时保持标识和时长不变。省略标识会重复计时。已吊销的授权需先恢复，未归档的过期授权正向续费从本次续费时起算。批量归档必须先预览，归档后需要重新发证。详见[续期幂等](license-renewal.md)和[归档](license-archive.md)。

## 注册与心跳

设备向 `POST /access/register` 提交设备码、产品、已发布版本、Key 和 `request_session: true`。首次成功注册自动激活，返回绑定、权益快照和会话。**首次成功心跳才占用在线席位**。

向 `POST /access/heartbeat` 发送设备码、产品和版本，携带 `Authorization: Bearer <session_token>`。旧客户端可改用请求体中的 `license_key`，请勿同时发两种凭据。参阅[会话签发与撤销](access-sessions.md)和[功能同步](license-management.md#客户端功能同步)。

## 节点管理

- `GET /node-devices/demo-node-001` 可按设备码精确查找并读取 `data.id`。用 `GET /nodes/7` 查询节点。用 `PATCH /nodes/7` 提交 `{"metadata":"{\"os\":\"windows\"}"}`，其中 `metadata` 是承载 JSON 的字符串。
- `POST /nodes` 可用 `{"device_code":"demo-node-002"}` 预建节点。`POST /node-bindings` 可用 `{"node_id":7,"license_id":42}` 将正常节点绑定至已激活且有效的授权。手动绑定不签发设备会话。
- `POST /nodes/7/ban` 可用 `{"reason":"manual review"}` 封禁，`POST /nodes/7/unban` 解封。封禁适用于该设备的全部授权。

### 换机、解绑与重新注册

1. 核对旧设备和授权 ID，向 `DELETE /node-bindings` 发送 `{"node_id":7,"license_id":42}`。确认代理转发 DELETE 请求体。成功后该绑定的席位释放，旧接入会话和控制凭据失效，节点本身保留。
2. 在新设备用独立设备码、原 Key 和支持的版本注册。保存新会话，若开启远控，还需保存新节点令牌并重新上报能力。成功心跳后用在线摘要核对新节点。
3. 持有原 Key 的旧设备仍可在名额允许时重新注册。如需持续阻止原节点接入，请保留节点并封禁。若怀疑 Key 已泄露，应吊销后重新发证。

`DELETE /licenses/42/bindings` 解除该授权的全部绑定。`DELETE /nodes/7` 删除节点并解除其全部绑定。`DELETE /node-cleanups/unbound` 清理所有无有效绑定的节点，返回 `data.deleted`。删除后同设备码再次注册会创建新节点 ID，并在原节点下留下 `device_code_reused` 审计。新登记不会沿用旧控制能力和待办。

### 节点强制下线

`POST /nodes/7/force-offline` 可附带 `{"reason":"operator requested"}`。仅正常或离线状态可执行。该节点下的各授权都会释放席位，旧会话失效。成功注册或管理员调用 `POST /nodes/7/restore-online` 可解除节点限制。恢复状态不会恢复旧会话，也不能解除某张 License 单独施加的重新注册要求。详见[状态转换](node-status.md)和[按授权下线](access-sessions.md#按-license-强制下线)。

## 监控与审计

`GET /monitor/online` 返回完整在线快照。`data.total_online` 统计席位，同一设备用两份授权上线时计两席。`data.nodes[]` 包含 `product_id`、`license_id`、`node_id` 和 `device_code`。`by_product`、`by_license` 分组中的 `key` 是十进制 ID 字符串。`GET /monitor/nodes/heartbeats` 中的 `last_seen_at` 只说明最近一次成功上报，不能据此断定当前仍在线。

检查续期时按授权 ID 和 `action=renew` 过滤审计，核对 `data[].data.operation_id`、`extra_hours`、`previous_expired_at` 和 `expired_at`。注册与单条解绑审计记在节点下，使用 `resource_type=node`、节点 ID 和动作 `register` 或 `unbind_license` 查询。参阅[审计事务](audit-transactions.md)和[控制接口示例](control-examples.md)。
