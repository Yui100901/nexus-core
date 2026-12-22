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

服务端全量测试包含[模块依赖检查](backend.md#模块依赖约束)。可用 `go test -mod=readonly -count=1 ./internal/architecture` 单独运行。遇到禁止导入或调用时，根据报错中的包名和源码位置核对分层。修改存储逻辑时同时运行 `go test -mod=readonly -count=1 ./domain/entity ./persistence/repository ./domain/service`，覆盖纯规则、真实 SQLite 事务和服务编排。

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
go test -mod=readonly -race -count=1 ./secureaccess ./secureclient ./examples/secure-access
go test -mod=readonly -race -count=1 -run '^TestSecure' ./api
NEXUS_SEAT_MODE=database go test -mod=readonly -count=1 -run '^TestSecure' ./api
```

另按 [Mosquitto 集成](mqtt-integration.md)运行完整的 `TestMQTTBrokerEndToEnd`。其中 `Secure` 子测试验证真实 Broker 上的注册和心跳密文。管理台切换产品前先按[作者指南](author-security.md)准备独立授权，验证强制下线、设备恢复及轮换。切勿使用生产密钥做回归。

[TPM 签名与设备证明](hardware-identity.md)包含独立的模拟和实机回归步骤。按[混合压测说明](../scripts/security-benchmark/README.md)可在隔离测试机对同一个 SQLite 配置、设备数、TLS 版本和协议分配做前后对照。压测使用软件密钥，硬件签名延迟应在目标设备另测。


## 生产启动与恢复验收

在隔离的 Linux 测试机上按[备份说明](backup.md)准备 Python 依赖。以下命令只为测试创建临时库和密钥。异常退出测试会强制终止它创建的子进程。TestSQLiteFullRenewalRecovery 在专属数据库上设置页数上限，于审计写入阶段触发真实 SQLITE_FULL。验证授权时长、续期记录和审计均回滚，恢复后相同业务单号只入账一次。此测试无需填满主机磁盘。核对 Go 测试输出中真实运行的用例，使用独立目录避免覆盖已有程序。

```bash
work=$(mktemp -d)
go test -race -count=1 -v . ./api ./domain/service -run 'Production|Crash|Kill|SQLiteFull'
go build -mod=readonly -o "$work/nexus-core" .
python3 -B scripts/backup_test.py --service "$work/nexus-core"
```


## 生产脚本回归

在临时 Linux 工作目录、Python 3 环境按[部署脚本](deploy.md)和[备份](backup.md)准备依赖。以下脚本自动创建隔离测试目录，不传生产配置、令牌或真实数据库。部署演练使用测试服务控制器，宿主机的 systemd 仍需单独验收。

```bash
set -eu
work=$(mktemp -d)
go build -mod=readonly -o "$work/nexus-core" .
python3 -B scripts/backup_test.py --service "$work/nexus-core"
python3 -B scripts/test_watch.py
python3 -B scripts/test_retention.py --service "$work/nexus-core"
python3 -B scripts/test_deploy.py --service "$work/nexus-core" --strict-probe
python3 -B -m unittest discover -s scripts/security-benchmark
```

按[真实时间压测](../scripts/security-benchmark/soak.md)另做服务与 Broker 集中重连和多日验证。结果须注明提交、运行时长、成功数、失败数、超期波次和数据库核对状态。硬件密钥模式需在配置专用测试密钥的实机补测。

## 真实服务和客户端验收

使用隔离 Linux 测试主机，禁止来自外部的入站流量，不要在客户主机上执行。两个脚本各自创建空库、一次性管理员身份、密钥和短期测试证书，并在退出时移除临时目录。需要 OpenSSL、Python 3.10+、Playwright Chromium 和已构建的管理台。订阅测试使用服务自带 TLS，临时端口会监听所有网卡，测试流量只发到本机。管理台测试使用本机 TLS 1.3 代理，浏览器仅信任本次测试的临时证书公钥。

```bash
set -eu
umask 077
work=$(mktemp -d)
go build -mod=readonly -o "$work/server" .
go build -mod=readonly -o "$work/client" ./examples/secure-access
(cd web && npm ci --no-audit --no-fund && npm run build)
python3 -B scripts/production/management.py --server "$work/server" >"$work/management.json"
python3 -B scripts/production/subscriptions.py --service "$work/server" --client "$work/client" >"$work/subscriptions.json"
```

- 管理台测试支持 `--dist` 与 `--chromium` 指定静态资源和浏览器可执行文件。核对管理员、只读、运营的权限及真实 TOTP 写入，验证 SQLite 锁定、服务中断和恢复时的探测、告警与审计。普通回归还应单独运行 `web/tests/management.py`。
- 订阅测试使用一次 License 输入和后续真实定时心跳，服务暂停后验证签名宽限，恢复后核对无重复注册。强退先在服务端释放席位，在线设备下一次心跳收到拒绝后必须停止。另验证旧凭据拒绝、恢复授权、换机、封禁与幂等续期。大约需要三分钟。使用 `--quick` 只跑预检，不能作为完整结果。
- 检查两条命令退出码和 JSON。临时凭据、证书和日志禁止作为报告上传。数据库、主机电源故障、真实硬件密钥、跨公网和异地灾备仍需按目标部署单独演练。
