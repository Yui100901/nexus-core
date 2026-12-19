# License Key 交付与接口迁移

已签发的 Key 无需转换。新客户端可在注册后使用[短期接入会话](access-sessions.md)发送心跳。旧客户端继续向 `POST /access/register` 和 `POST /access/heartbeat` 的 JSON 请求体提交原 `license_key`。注册响应改为返回 `license_id` 和 `license_key_hint`，客户端应从自己的安全存储读取原 Key。

## 发放与后续管理

- 管理员成功调用 `POST /licenses`、`POST /licenses/batch` 或兼容的 `POST /license/createLicense` 时，每份授权的创建响应包含完整 `license_key`。这些响应使用 `Cache-Control: no-store`。管理台仅在本次发放对话框中展示和提供复制操作，关闭后无法再次获取。请及时向收件人安全交付，使用剪贴板后注意清理其历史记录。
- 普通查询、列表、恢复和注册响应只返回脱敏标识 `license_key_hint`。通常显示为 `****1234`，长度不超过八个字符的旧 Key 仅显示 `****`。请使用授权 ID 区分相同尾号。
- `GET /monitor/online` 的节点记录使用 `node_id` 和 `license_id`，`by_license[].key` 是十进制授权 ID 字符串。
- 若丢失原 Key，请先核对授权 ID 和订阅权益，再吊销原授权并重新签发。系统未提供取回原文的接口。

## 查询接口

| 停用的请求（返回 HTTP 410） | 替代请求 |
| --- | --- |
| `GET /license-keys/{key}`、`GET /license/getByKey?key=…` | `POST /licenses/lookup`，在 JSON 请求体中传入 `{"license_key":"…"}` |
| `GET /licenses?license_key=…` | `GET /licenses?license_key_suffix=1234`，仅接受末尾 1 至 4 位字母或数字 |

升级时同步更新调用方与管理台，避免将完整 Key 放入 URL、备注、设备码、调试输出或工单。生产环境使用 HTTPS，关闭代理和追踪系统对凭据请求体、响应体和原始 URL 的采集，并按保留策略处理旧日志。此次变更保留原有数据库存储格式，仍需限制数据库、备份和数据库自身日志的访问权限。
