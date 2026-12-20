# WebSocket 订阅接入示例

使用同一条 WebSocket 连接完成一次注册或显式激活，随后立即发送一次会话心跳。无需开启远控。请使用关闭远控的测试实例、临时设备码和测试授权。示例不会保存远控开启时首次签发的 `node_token`。运行后会建立真实设备绑定并占用在线席位。

在仓库根目录使用 Bash 执行。将产品 ID、版本和测试设备码换成自己的值。首次运行请确保没有设置 `NEXUS_SESSION_TOKEN`。

```bash
read -rsp 'License Key ' NEXUS_LICENSE_KEY && echo
export NEXUS_LICENSE_KEY
go run ./examples/access-ws -device ws-demo -product-id 1 -version 1.0.0 \
  -op register -url ws://127.0.0.1:8080/access/ws
unset NEXUS_LICENSE_KEY
```

- `-op register` 首次注册会自动激活。可改成 `-op activate` 执行同一业务操作。每次运行只选一个。
- 明文 `ws` 只允许回环 IP。远程连接使用 `-url wss://license.example.com/access/ws`，证书须由客户端信任。URL 中不要传凭据。
- 只有响应与当前请求匹配、设备和授权一致、权益与会话有效且首次心跳确认在线，才会输出 `heartbeat online=true`。握手成功不会占席。

示例只在内存中保存令牌，退出后停止心跳，席位按超时规则释放。短期会话仍可能有效。重复测试同一绑定遇到 `session_active` 时，等待会话空闲到期或请管理员核实并撤销。若确实持有原会话，可通过 `NEXUS_SESSION_TOKEN` 传入原始令牌进行轮换。轮换会使原令牌失效，示例不会输出新令牌。

参考[消息格式](../../docs/native-access.md)、[协议选择](../../docs/protocols.md)、[会话轮换](../../docs/access-sessions.md)和[持续心跳策略](../../docs/heartbeat-client.md)。
