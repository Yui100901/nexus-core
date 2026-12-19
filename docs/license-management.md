# 授权的局部更新与筛选

## 发放初始功能

管理台的“新增 License”和“批量创建”均可填写功能掩码。提交后在一次性 Key 对话框和授权列表核对每份授权的实际值。管理员也可通过 `POST /licenses`、`POST /licenses/batch` 和兼容入口 `POST /license/createLicense` 设置同一字段。

```json
{"product_id": 1, "validity_hours": 720, "feature_mask": "tier.pro"}
```

- `feature_mask` 是产品自行解释的客户端功能标识，保留大小写。不同产品可采用各自的标识体系。这个字段不授予节点远控权限，后者由服务范围和有效绑定单独控制。
- 创建时省略或传入空字符串均表示无附加功能。批量创建还需提供 `count`，整批使用相同掩码。发放、初始功能与必要审计同事务提交，失败时整批回滚。
- 创建和修改均接受最多 255 个 Unicode 码点。首尾空白、控制字符、替换字符 U+FFFD、非字符串和 `null` 返回 HTTP 400。接口不会自动修剪或截断输入。管理端、审计和客户端均能读取功能标识，请勿填写密钥或个人信息。

## 客户端功能同步

注册和已通过准入检查的心跳均在 `data` 中返回以下字段，示例省略其他响应内容。

```json
{
  "product_id": 1,
  "license_id": 42,
  "node_id": 7,
  "feature_mask": "tier.pro",
  "entitlement_version": 3,
  "expired_at": "2027-01-01T00:00:00Z"
}
```

1. 注册时保存当次会话的产品、授权与节点 ID，初始化功能快照。心跳直接返回完整快照，无需另拉权益或重新注册。
2. 只处理当前会话且三个 ID 一致的响应。对同一绑定，只有更高的 `entitlement_version` 才能替换功能与到期时间。较低版本和相同版本不覆盖当前快照。空掩码表示清空附加功能。
3. `expired_at` 为 RFC 3339 到期时间，旧数据可能为 `null`。以服务端的最新有效授权和心跳结果为准。明确拒绝或已到期时停止使用对应权益并丢弃在途旧响应。暂时网络故障时按接入协议重试，不从旧响应延长有效期。
4. 版本按授权独立递增，使用已持久化的 `lifecycle_version` 加一，旧记录也有正整数版本。激活、显式写入掩码、续期、吊销和恢复会推进版本。失败回滚与单纯心跳不会推进版本。旧客户端可忽略新增字段，升级期间应先更新所有服务端实例再使用版本比较。

## 更新授权

管理端通过 `PATCH /licenses/{id}` 修改授权。只提交要改动的字段，例如给授权 42 补充备注时，向 `/licenses/42` 发送以下 JSON。

```json
{"remark": "客服已确认设备迁移"}
```

省略的字段保留原值。请求至少要包含一个可修改的字段。完整表单仍受支持。兼容入口 `POST /license/update` 采用相同的更新规则，可在 JSON 中提供 `id`，也可以使用查询参数 `?id=42`。路径或查询参数中的 ID 优先于请求体。

| 字段 | 有效值 | 清除或解除限制 |
| --- | --- | --- |
| `max_nodes` | 非负整数，最多绑定的设备数 | `0` 表示不限 |
| `max_concurrent` | 非负整数，同时在线的设备上限 | `0` 表示不限 |
| `feature_mask` | 字符串 | `""` 清空 |
| `remark` | 字符串或 `null` | `null` 清除，`""` 保存为空字符串 |

空请求、仅提供 ID、负数配额、非整数配额或将配额和功能掩码设为 `null` 均返回 HTTP 400，整笔修改不生效。管理台只发送发生变化的字段，清空备注时发送 `null`。

若新的 `max_concurrent` 大于零且小于当前在线数，保存后立即保留最早上线的设备，释放超额的后上线席位。所有绑定保留。仅调整 `max_nodes` 不影响已在线的设备。详情见[调低并发上限](seats.md#调低并发上限)。

## 查询与时间判定

`GET /licenses` 支持组合使用 `product_id`、`license_key_suffix` 和 `status`。Key 尾号为 1 到 4 个英文字母或数字。每次查询以同一时间点判定所有授权，先按实际状态筛选，再按 ID 降序分页。示例请求 `GET /licenses?product_id=1&status=2&page=1&page_size=20` 返回该产品前 20 条已过期授权。

| 状态 | 判定 |
| --- | --- |
| 0 未激活 | 尚未激活，且未被吊销 |
| 1 已激活 | 已激活且未吊销，当前时间早于或等于到期时间，或到期时间为空 |
| 2 已过期 | 已激活且未吊销，当前时间严格晚于到期时间 |
| 3 已吊销 | 已吊销，优先于激活和自然到期状态 |

列表、`GET /licenses/{id}` 和 `POST /licenses/lookup` 均返回以下字段。

- `activated_at` 和 `expired_at` 为带时区的 RFC 3339 时间。尚未激活时两者均为 `null`，管理台显示为 `-`。有值时按浏览器本地时间显示。
- `current_node_count` 为当前绑定数。在线并发数另由心跳统计。
- `validity_hours` 为累计调整后的时长。已过期授权正向续期时从续期时刻起算，因此判断实际到期时间请读取 `expired_at`。

续期重试与吊销恢复规则见 [license-renewal.md](license-renewal.md)。批量归档前请核对[保留范围与历史查询](license-archive.md)。归档后原授权无法再配置远控范围，重新发放时请在交付新 Key 前确认服务范围。

## 远控服务范围

服务端启用 `NEXUS_CONTROL_ENABLED=true` 后，管理员可从授权列表的“远控范围”打开设置，查看通用服务、该产品专属服务和当前生效的名单。客户端功能掩码 `feature_mask` 单独维护，修改其中一项不会改变另一项。

用管理员令牌查询授权 42 并指定允许的服务。以下示例假设 `restart_process` 是适用且启用的服务。

```bash
curl -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" \
  http://localhost:8080/licenses/42/service-scope

curl -X PUT -H "Authorization: Bearer $NEXUS_ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"mode":"allowlist","service_identifiers":["restart_process"]}' \
  http://localhost:8080/licenses/42/service-scope
```

`PUT` 整体替换这一份授权的服务范围。选择模式时应考虑后续新增的服务。

| 模式 | 范围 | 变更请求 |
| --- | --- | --- |
| 允许全部 | 当前及今后适用的所有启用服务 | `{"mode":"all"}` |
| 指定服务 | 只允许名单内适用且启用的服务 | `{"mode":"allowlist","service_identifiers":["restart_process"]}` |
| 全部禁止 | 无可用服务 | `{"mode":"none"}` |

- 撤销最后一项时，`allowlist` 加空数组保存为 `none`。只有明确指定 `all` 才能放开限制。模式缺失、`allowlist` 缺少数组或含有重复项、未识别字段，以及给 `all` 或 `none` 提供非空名单均返回 400。
- 查询和变更响应都含 `license_id`、`product_id`、`mode`、`legacy`、`service_identifiers` 和 `services`。后者每项的 `allowed` 仅表示该服务当前满足范围和启用条件。实际执行还要核验产品、节点、有效绑定、授权及节点能力。
- 停用、删除或转至其他产品的服务立即失去执行资格。已有名单可保留这些标识以便管理员核对。未从名单移除的服务在恢复启用和适用条件后可再次生效。管理台保存时移除当前不可用项。跨产品、不存在或停用的服务不能写入名单，返回 403。
- 远控关闭或节点令牌访问管理入口时返回 403。每次替换与 `license / service_scope_update` 审计同事务提交，失败保留原范围。审计记录管理员、授权、产品和变更前后的模式与名单。
- 已建立的 WebSocket 也会在下发和回执时复核范围。收紧权限不会撤回设备已经收到的命令，变更后不符合条件的回执无法写入。同步通道会提示回执待处理，详见[回执恢复](control-audit.md)。

### 从旧版本升级

升级前备份数据库，停掉旧进程再启动新版。自动迁移为 `license` 增加 `service_scope_mode` 列，保留 `license_service_scope` 历史记录。列值为空、尚未显式设置时，响应标记 `legacy=true`。原来没有范围记录的授权仍允许全部，有记录的只认可已启用的条目，只有禁用记录时禁止全部。新建授权在首次设置前沿用同一规则。

首次通过管理入口保存后，模式会独立持久化，清空名单不会恢复为允许全部。避免与不识别该列的旧服务混用。回退时应停机并使用升级前的版本和配套备份。
