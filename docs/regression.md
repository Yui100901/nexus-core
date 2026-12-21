# 持续回归

[Regression](../.github/workflows/regression.yml) 在向 main 提出或更新 PR、推送到 main 和手动运行时执行。GitHub Actions 页面和 PR 的检查页分别展示 Go、管理台和 MQTT 任务。三项均为必跑任务，任一命令失败时对应任务失败。使用只读仓库权限，无需生产数据或仓库密钥。

## 服务端

从干净检出运行，使用 go.mod 指定的 Go 版本和 go.sum。Race 检查要求可用的 C 编译器。测试使用临时数据库、合成设备和本地服务。

```sh
go mod download
go mod verify
go test -mod=readonly -count=1 -timeout=4m ./...
CGO_ENABLED=1 go test -mod=readonly -race -count=1 -timeout=6m ./...
go vet -mod=readonly ./...
go build -mod=readonly -o /tmp/nexus-core .
go build -mod=readonly ./cmd/...
git diff --exit-code -- go.mod go.sum
```

完整测试覆盖并发续期、重复通知、失效心跳拒绝、最后一席争用、超时重连与换机。TestSeatTimeoutHandoff 在测试实例内构造已超时席位，TestSeatExpiresWithLicenseWithoutAnotherHeartbeat 使用短期授权和真实后台定时器，TestDemoSessionLostConfirmation 模拟已成功上报但响应丢失。可用 -v -run 加用例名复查。

## 管理台

使用 Node.js 24 和 Python 3.12。在 web 目录执行以下命令。浏览器检查从 dist 加载构建产物并拦截 API，不依赖在线后端。

```sh
npm ci --no-audit --no-fund
npm run build
python -m pip install playwright==1.62.0
python -m playwright install --with-deps chromium
python tests/management.py
git diff --exit-code -- package.json package-lock.json
```

## MQTT

普通 Go 测试在未开启外部集成时跳过标准 Broker 用例，可用 -v 查看原因。CI 单独启用严格模式，以 Ubuntu 24.04 的 Mosquitto 2.0.18 验证。缺少可执行文件、版本不符或收发异常都会失败。升级时同步更新工作流中的版本约束，并在目标版本重新运行。

```sh
NEXUS_MQTT_INTEGRATION=1 NEXUS_MQTT_BROKER_VERSION=2.0.18 \
  go test -mod=readonly -v -count=1 -timeout=60s -run '^TestMQTTBrokerEndToEnd$' ./api
```

`TestMQTTBrokerEndToEnd/Access` 关闭远控，用两台设备验证订阅接入、重复消息、主题隔离、会话跨 MQTT、WebSocket、HTTP 轮换、共享队列、抢占席位、断线重连、强制下线、到期续费和封禁。父测试继续验证远控下发与回执。仅联调订阅时可运行[本机 MQTT 接入示例](mqtt-access.md)。

## 协议和接口文档检查

以下命令从仓库根目录运行。Swagger 检查对照实际路由、参数与认证要求，并比对编译进服务的规范和仓库里的 JSON。示例节点共用的参数检查覆盖错误节点、服务、指令 ID、取值范围、额外字段和超大输入。

```sh
go test -mod=readonly -count=1 -run '^Test(SwaggerRoutesAndCredentials|AccessWebSocket.*)$' ./api
go test -mod=readonly -count=1 ./examples/...
go build -mod=readonly ./examples/...
```

发布前再按[接入协议对照](protocols.md)实际下发一次 `read_health`，核对状态 3、转换结果和心跳待办。管理台的离线浏览器检查不会连接真实后端，建议在独立库中按[管理台操作手册](admin-guide.md)复查创建产品、首次注册、换机、降档、强制下线和归档。验收记录见[本轮报告](test-report.md)。

## Windows 发布演练

在安装了 Go、C 编译器及 PowerShell 的 Windows 测试机，从仓库根目录执行。该脚本使用临时目录和端口，覆盖测试、Race、构建、Swagger、示例程序及重启恢复。若本机策略限制脚本执行，请按所在组织的脚本签名流程处理。

```powershell
.\scripts\release-validate.ps1 -Port 18081
```

脚本可选参数 `-MqttBrokerUrl` 用于配置启动检查。真实收发仍须运行上文的 Broker 测试。

## 加密接入回归

```bash
go test -mod=readonly -race -count=1 ./secureaccess ./examples/secure-access
go test -mod=readonly -race -count=1 -run '^TestSecure' ./api
NEXUS_SEAT_MODE=database go test -mod=readonly -count=1 -run '^TestSecure' ./api
```

另按 [Mosquitto 集成](mqtt-integration.md)运行完整的 `TestMQTTBrokerEndToEnd`。其中 `Secure` 子测试验证真实 Broker 上的注册和心跳密文。管理台切换产品前先按[作者指南](author-security.md)准备独立授权，验证强制下线、设备恢复及轮换。切勿使用生产密钥做回归。

[TPM 签名与设备证明](hardware-identity.md)包含独立的模拟和实机回归步骤。按[混合压测说明](../scripts/security-benchmark/README.md)可在隔离测试机对同一个 SQLite 配置、设备数、TLS 版本和协议分配做前后对照。压测使用软件密钥，硬件签名延迟应在目标设备另测。


## 生产启动与恢复验收

在隔离的 Linux 测试机上按[备份说明](backup.md)准备 Python 依赖。以下命令只为测试创建临时库和密钥。异常退出测试会强制终止它创建的子进程。核对 Go 测试输出中真实运行的用例，使用独立目录避免覆盖已有程序。

```bash
work=$(mktemp -d)
go test -race -count=1 -v . ./api -run 'Production|Crash|Kill'
go build -mod=readonly -o "$work/nexus-core" .
python3 -B scripts/backup_test.py --service "$work/nexus-core"
```
