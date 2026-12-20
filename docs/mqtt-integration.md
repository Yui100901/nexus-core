# MQTT 远控与隔离验收

要直接通过 MQTT 注册、激活和心跳，请使用[原生订阅接入](mqtt-access.md)及其独立账号和 ACL。

本页的 MQTT 连接用于下发指令。示例使用 HTTP 注册、心跳、上报能力和回执，设备也可通过[独立 WebSocket](native-access.md)注册和心跳。节点无需向 Broker 发布回执。验证仓库代码可直接跳到[独立集成测试](#独立集成测试)。

## 连接已有 Broker

1. 给服务端分配只允许写入指定命令主题的发布账号。每台节点用独立的订阅账号，只读自己的主题。Broker 账户、管理令牌、节点令牌和心跳会话分别管理。
2. 在服务进程的工作目录中修改 `config-dev.yml` 的 `mqtt` 段。下例仅用于本机 Broker。替换账号和密码占位符，限制文件访问，勿提交真实配置。设置服务端 `NEXUS_CONTROL_ENABLED=true` 并重启。
3. 节点按[节点控制示例](control-examples.md)注册并心跳，连接 Broker 并确认订阅成功，再上报 `protocol:"mqtt"` 和具体主题。派发前从管理端核对 `GET /node-capabilities?node_id=1` 的 `endpoint` 与目标节点匹配。主题由节点上报，服务端不会自动拼接或验证节点编号。
4. 接收端检查消息中的节点 ID、服务标识，按 `command_id` 去重。执行后用节点 Bearer 请求 `POST /control-commands/{id}/complete`。成功后管理员应查到状态 3，节点下一次心跳的待办中应不再有该 ID。

```yaml
mqtt:
  broker_url: "tcp://127.0.0.1:1883"
  client_id: ""
  username: "<发布账号>"
  password: "<发布口令>"
  publish_timeout_seconds: 5
```

服务端按指令新建连接，以 QoS 1、非保留方式发布，随后断开。将 `client_id` 显式置空会为每次连接生成 ID，避免并发连接复用示例配置中的固定 ID。跨主机请使用受保护的传输。连接和发布分别有等待时间，默认各 5 秒。留空 `broker_url` 时仍可启动服务，但 MQTT 派发会失败。

发布成功后若待办长期未消失，检查订阅确认、主题 ACL、节点执行日志及 HTTP 回执。断线期间无法依靠保留消息补收。收到心跳待办摘要时不要仅依据 ID 执行未知指令。另见[派发审计](control-audit.md)。

## 本机单次应答示例

[MQTT 示例节点](../examples/mqtt-node/main.go)只连接 `127.0.0.1` 上的 API 和 Broker，使用独立的订阅账号。它会在订阅成功后**更新该节点的 `read_health` 能力**，收到一条有效指令后返回模拟健康状态并退出。请使用独立测试库、测试设备和临时账号。切换回 HTTP 或 WebSocket 时重新上报相应能力。

### 准备设备与服务

1. 按[快速开始](quickstart.md)准备测试服务。将上方配置中的发布账号改为 `publisher`，使用独立临时口令，端口选空闲的 `1883`。启动服务前设置 `NEXUS_CONTROL_ENABLED=true`。服务端、节点和 Broker 应在同一台机器上运行。
2. 按[管理台开通流程](admin-guide.md#开通首份订阅)创建测试产品和授权，用独立设备码注册，保存实际节点编号及首次返回的 `node_token`，完成一次心跳。按照[控制示例](control-examples.md#手动接入前的准备)初始化管理端终端，执行其中的[创建控制服务](control-examples.md#1-创建控制服务)步骤。确保 `read_health` 允许当前授权使用，且结果字段 `healthy` 的来源为 `ok`。
3. 使用已有本机 Broker 时，为这台节点配置订阅账号 `reader`，仅允许读取 `nodes/<节点编号>/control/read_health`，可跳过下一节。示例不会代发订阅心跳，首次派发前请在管理台「接入调试」再次发送心跳，保持节点在线。

### 可选的临时 Broker

用普通用户在单独的 Bash 终端执行以下命令。输入实际节点编号。交互创建 `publisher` 时输入服务端配置的发布口令，创建 `reader` 时使用另一份临时口令。此命令只在新建的目录中创建配置。

```bash
(
  set -eu
  umask 077
  read -rp 'Node ID: ' NODE_ID
  [[ "$NODE_ID" =~ ^[1-9][0-9]*$ ]] || exit 1
  broker_dir=$(mktemp -d)
  cd "$broker_dir"
  printf 'Broker directory: %s\n' "$broker_dir"
  mosquitto_passwd -c users publisher
  mosquitto_passwd users reader
  cat > acl <<ACL
user publisher
topic write nodes/$NODE_ID/control/read_health
user reader
topic read nodes/$NODE_ID/control/read_health
ACL
  cat > broker.conf <<'CONF'
listener 1883 127.0.0.1
allow_anonymous false
password_file users
acl_file acl
persistence false
CONF
  exec mosquitto -c broker.conf
)
```

### 启动订阅并下发

在节点终端进入仓库根目录，使用 Bash 输入设备凭据和订阅口令。启动时无需管理员令牌、License Key 或心跳会话。

```bash
(
  set +x
  set -eu
  unset NEXUS_ADMIN_TOKEN
  read -rp 'Node ID: ' NODE_ID
  read -rsp 'Node token: ' NEXUS_NODE_TOKEN && echo
  read -rsp 'Reader password: ' NEXUS_MQTT_PASSWORD && echo
  export NEXUS_NODE_TOKEN NEXUS_MQTT_PASSWORD NEXUS_MQTT_USERNAME=reader
  go run ./examples/mqtt-node -node-id "$NODE_ID" -server-port 8080 -broker-port 1883
)
```

看到 `ready topic=nodes/1/control/read_health qos=1` 后，确认编号与实际节点一致。此时已收到 QoS 1 订阅确认，并已通过 HTTP 上报主题和字段映射。请在 120 秒内于上面准备好的管理端终端发送一条指令。

```bash
nexus_admin "$BASE/node-capabilities?node_id=$NODE_ID" | jq .data
COMMAND_ID=$(nexus_admin "$BASE/control-commands" -d "$(jq -nc --argjson n "$NODE_ID" '{
  node_id:$n, service_identifier:"read_health", payload:{sample_count:"3"}
}')" | jq -er '.data.id')
printf 'Command ID: %s\n' "$COMMAND_ID"
```

节点只接受本主题的 QoS 1、非保留消息，检查指令 ID 为正数、目标节点正确、服务为 `read_health`，且转换后的参数只有一个 1 至 10 的整数 `samples`。无效消息会被忽略。收到有效消息时，节点携带节点令牌向原指令的 HTTP 回执接口报告 `{"status":"success","result":{"ok":true}}`，不会跟随重定向。

节点输出 `completed command_id=… samples=3 healthy=true` 后，在管理端按原指令 ID 核对最终状态和转换结果。

```bash
nexus_admin "$BASE/control-commands/$COMMAND_ID" |
  jq -e '.data | .status == 3 and .result.healthy == true'
```

若连接中断或等待超时，示例以非零状态退出。若回执未获确认，先[按指令 ID 核查](control-audit.md)，避免重复下发。示例不持久化指令历史，正式节点应按指令 ID 去重。完成后按 Ctrl+C 停止临时 Broker，清理本次新建的 Broker 目录和测试配置中的口令。

## 独立集成测试

`TestMQTTBrokerEndToEnd` 的 Access 子测试使用独立 Broker 验证设备注册和心跳。随后远控测试启动本机 Mosquitto、真实 HTTP 服务和两个 Paho 订阅端。它使用正常的服务端 MQTT 发布实现、默认 API 路由和临时 SQLite 数据库。测试独立运行，无需已有的用户、节点、常驻 Broker 或生产配置。

### 执行方式

在仓库根目录使用普通用户执行。需要可运行本仓库测试的 Go 工具链，`mosquitto` 和 `mosquitto_passwd` 均须在 `PATH` 中。[GitHub 回归工作流](../.github/workflows/regression.yml) 在 Ubuntu 24.04 核对 Mosquitto 2.0.18。本机可运行以下命令，让测试输出检测到的版本。

```sh
NEXUS_MQTT_INTEGRATION=1 \
  go test -mod=readonly -count=1 -timeout=60s -v -run '^TestMQTTBrokerEndToEnd$' ./api
```

- 普通 Go 回归默认跳过外部进程测试。带 `-v` 可查看跳过原因。设置 `NEXUS_MQTT_INTEGRATION=1` 后，缺少工具、启动失败、消息未到、回执或状态异常均以非零状态退出。
- `NEXUS_MQTT_BROKER_VERSION` 可选。设置时严格校验 Broker 的实际版本。测试其他发行版时替换成该环境锁定的版本。省略时会记录实际版本。
- `-count=1` 确保每次实际运行。可加 `-race` 检查并发访问。
- `scripts/release-validate.ps1 -MqttBrokerUrl` 用于验证指定配置下的服务启动。完整集成验收独立创建本机 Broker，不会向指定的外部地址投递测试消息。

### 判定规则

测试使用随机主题前缀、临时口令和 ACL。HTTP 服务和 Broker 均只监听本机回环地址。两个节点都订阅本轮的主题前缀，ACL 仅允许读取自己的指令和一条共享的同步标记。收到两个 QoS 1 订阅确认后才开始下发。

| 场景 | 必须满足 |
| --- | --- |
| 产品专属及通用服务 | 两个节点分别验证通用和产品专属指令。主题、节点 ID、指令 ID、服务标识、QoS 1、非保留消息和字段映射均正确。 |
| 心跳与回执 | 目标节点待办数量从 0 到 1 再归零，唯一待办 ID 与实际指令相符。节点提交两次相同 HTTP 回执，终态结果一致，执行历史只有一次成功。 |
| 隔离 | 无关节点的待办始终为空。两端按顺序收到同步标记，无多余指令，避免将断开连接误判为隔离成功。 |
| 发布者口令错误、Broker 停止 | 测试将重试次数设置为 1，首次失败后追加一次重试，最终持久化为失败，记录连接错误，待办保持为空。恢复口令或重启 Broker 并重新订阅后，新指令正常完成。 |
| 范围变更和解绑 | 两条待办随授权范围变化呈 2 → 1 → 0 → 2。完成其中一条后模拟失效审计写入失败，解绑和剩余指令失效同时回滚。再次解绑成功后仅剩余指令变为状态 6。 |

下发请求的 HTTP 200 表示服务端已记录该指令。测试继续核对指令最终状态和设备收到的消息。MQTT 发布确认本身不能证明设备已执行。测试退出时停止子进程、关闭客户端并删除临时资源。
