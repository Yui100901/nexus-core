# MQTT 订阅接入示例

通过可信 Broker 完成一次显式激活或注册和一次会话心跳。全程使用 MQTT，无需开启远控。请使用关闭远控的测试实例、临时设备码和测试授权。示例不会保存远控开启时首次签发的 `node_token`。成功后会留下真实绑定并占用在线席位。

先启用服务端 `mqtt_access`，确认服务端已经订阅请求主题。在 Broker 上禁用保留消息，为设备单独配置账号和 ACL。下例的设备账号只需写入 `nexus/access/v1/alpha/request` 和读取 `nexus/access/v1/alpha/response`。每个设备使用独立通道，服务端使用另一个账号。Broker 可读取消息正文，生产环境须限制其日志和持久化访问。

在仓库根目录使用 Bash 执行。将产品 ID、版本、设备码和通道换成自己的值。首次运行请确保没有设置 `NEXUS_SESSION_TOKEN`。

```bash
read -rp 'Device MQTT username ' NEXUS_MQTT_USERNAME
read -rsp 'Device MQTT password ' NEXUS_MQTT_PASSWORD && echo
read -rsp 'License Key ' NEXUS_LICENSE_KEY && echo
export NEXUS_MQTT_USERNAME NEXUS_MQTT_PASSWORD NEXUS_LICENSE_KEY
go run ./examples/access-mqtt -device mqtt-demo -product-id 1 -version 1.0.0 \
  -op activate -channel alpha -prefix nexus/access/v1 -broker tcp://127.0.0.1:1883
unset NEXUS_MQTT_USERNAME NEXUS_MQTT_PASSWORD NEXUS_LICENSE_KEY
```

- `-op` 可选 `activate` 或 `register`，首次注册会自动激活。明文 `tcp` 只允许回环 IP。远程连接用 `-broker ssl://broker.example.com:8883`，服务端证书须由客户端信任。
- 示例使用清洁会话，先等 QoS 1 订阅确认，再以 QoS 1、`retain=false` 发布请求。收到 PUBACK 仅表明 Broker 确认收包。客户端按 `request_id` 和 `op` 关联响应，并校验身份、权益和会话有效期。首次心跳确认后才会输出 `heartbeat online=true`。
- 没有匹配的业务响应时，检查服务端是否已连接、主题前缀、通道和 ACL。手动重试请用新的请求 ID。示例每次发送均生成新 ID。

示例退出后停止心跳，席位按超时规则释放。会话令牌仅保存在内存，重复运行遇到 `session_active` 时，等待会话空闲到期或请管理员核实并撤销。若持有原会话，可通过 `NEXUS_SESSION_TOKEN` 传入原始令牌进行轮换。轮换会使原令牌失效，示例不会输出新令牌。

参考[Broker 配置和 ACL](../../docs/mqtt-access.md)、[协议选择](../../docs/protocols.md)、[会话轮换](../../docs/access-sessions.md)和[持续心跳策略](../../docs/heartbeat-client.md)。
