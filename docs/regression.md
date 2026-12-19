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
