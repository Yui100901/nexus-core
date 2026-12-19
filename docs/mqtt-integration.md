# MQTT 发布、心跳与回执验收

`TestMQTTBrokerEndToEnd` 启动本机 Mosquitto、真实 HTTP 服务和两个 Paho 订阅端。它使用正常的服务端 MQTT 发布实现、默认 API 路由和临时 SQLite 数据库。测试独立运行，无需已有的用户、节点、常驻 Broker 或生产配置。

## 执行方式

在仓库根目录使用普通用户执行。需要可运行本仓库测试的 Go 工具链，`mosquitto` 和 `mosquitto_passwd` 均须在 `PATH` 中。已在 Linux 上用 Mosquitto 2.0.21 验证。可在构建环境中固定安装该版本，并通过以下命令核对实际运行的版本。

```sh
NEXUS_MQTT_INTEGRATION=1 NEXUS_MQTT_BROKER_VERSION=2.0.21 \
  go test -mod=readonly -count=1 -timeout=60s -v -run '^TestMQTTBrokerEndToEnd$' ./api
```

- 普通 Go 回归默认跳过外部进程测试。带 `-v` 可查看跳过原因。设置 `NEXUS_MQTT_INTEGRATION=1` 后，缺少工具、启动失败、消息未到、回执或状态异常均以非零状态退出。
- `NEXUS_MQTT_BROKER_VERSION` 可选。设置时严格校验 Broker 的实际版本。测试其他发行版时替换成该环境锁定的版本。省略时会记录实际版本。
- `-count=1` 确保每次实际运行。可加 `-race` 检查并发访问。
- `scripts/release-validate.ps1 -MqttBrokerUrl` 用于验证指定配置下的服务启动。完整集成验收独立创建本机 Broker，不会向指定的外部地址投递测试消息。

## 判定规则

测试使用随机主题前缀、临时口令和 ACL。HTTP 服务和 Broker 均只监听本机回环地址。两个节点都订阅本轮的主题前缀，ACL 仅允许读取自己的指令和一条共享的同步标记。收到两个 QoS 1 订阅确认后才开始下发。

| 场景 | 必须满足 |
| --- | --- |
| 产品专属及通用服务 | 两个节点分别接收各一条。主题、节点 ID、指令 ID、服务标识、QoS 1、非保留消息和字段映射均正确。 |
| 心跳与回执 | 目标节点待办数量从 0 到 1 再归零，唯一待办 ID 与实际指令相符。节点提交两次相同 HTTP 回执，终态结果一致，执行历史只有一次成功。 |
| 隔离 | 无关节点的待办始终为空。两端按顺序收到同步标记，无多余指令，避免将断开连接误判为隔离成功。 |
| 发布者口令错误、Broker 停止 | 每条指令最多重试一次，最终持久化为失败，记录连接错误，待办保持为空。恢复口令或重启 Broker 并重新订阅后，新指令正常完成。 |

下发请求的 HTTP 200 表示服务端已记录该指令。测试继续核对指令最终状态和设备收到的消息。MQTT 发布确认本身不能证明设备已执行。测试退出时停止子进程、关闭客户端并删除临时资源。
