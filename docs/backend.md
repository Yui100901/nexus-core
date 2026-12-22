# 后端结构与开发指南

Nexus Core 以单进程运行，生产使用本地 SQLite。每个数据库对应一个 `service.Runtime`，同一实例的 HTTP、WebSocket、MQTT 和定时任务共用它。设备密钥、席位、控制通道和业务写入需要落到同一实例。

## 从哪里开始读

| 维护任务 | 入口 | 职责 |
| --- | --- | --- |
| 启动和停机 | [main.go](../main.go) · [application.go](../application.go) | 处理系统信号、预检、初始化数据库、监听、等待后台任务退出 |
| HTTP 和其他接入协议 | [engine.go](../api/engine.go) · [access_controller.go](../api/access_controller.go) | 装配路由、认证、准入队列和接入控制器 |
| 服务与依赖 | [runtime.go](../domain/service/runtime.go) | 绑定数据库、控制配置、设备认证策略、席位状态和远控连接 |
| 发证与续期 | [license_issuance.go](../domain/service/license_issuance.go) · [license_renewal.go](../domain/service/license_renewal.go) | 校验、事务、审计和续期幂等 |
| 产品与版本 | [product_service.go](../domain/service/product_service.go) · [product_release.go](../domain/service/product_release.go) | 产品生命周期、版本发布和定时扫描 |
| 设备注册和心跳 | [enrollment.go](../domain/service/enrollment.go) · [heartbeat_admission.go](../domain/service/heartbeat_admission.go) · [secure_heartbeat.go](../domain/service/secure_heartbeat.go) | 绑定、激活、授权复核和心跳提交 |
| 席位并发 | [seatlock](../domain/service/internal/seatlock/coordinator.go) · [seat_lifecycle.go](../domain/service/seat_lifecycle.go) | 序列化授权变更、协调跨授权操作、提交后更新在线席位 |
| 远控 | [control_capability.go](../domain/service/control_capability.go) · [control_execution.go](../domain/service/control_execution.go) | 能力上报、指令创建、派发、回执和权限复核 |
| 数据库 | [manager.go](../persistence/base/manager.go) · [migration.go](../persistence/base/migration.go) | 连接池所有权、失败回收、迁移和历史数据修复 |

## 实例与生命周期

1. 入口读取本次启动的 YAML，校验传输方式和生产配置。调用 `api.ReadSettings()` 解析管理员与接入策略。配置错误时，在打开数据库前返回。
2. 用 `base.OpenDBManager` 打开连接池。生产重启先检查已有数据库、HMAC 和产品密钥，再执行迁移和 HMAC 初始化。首次初始化完成后直接退出。
3. 完成指令对账后，调用 `settings.Mount(engine, db, cfg)`。传入空的 `gin.New()` 引擎，确保所有路由都经过同一套认证中间件。返回的服务实例供业务层和发布任务使用，接入控制器负责三协议共用的队列和指标。
4. 端口绑定成功后启动席位监控、MQTT 订阅、定时发布和 HTTP 服务。收到终止信号或监听异常时取消后台任务，同时关闭接入与远控 WebSocket。HTTP 停机和后台等待共用 10 秒预算，超时会报告错误。连接池由创建它的启动流程关闭。

运行时配置在构建时读取。修改席位模式、远控开关、应用密钥目录或设备 CA 路径后应重启服务。已启用的设备 CA 会在验证时重新读取原路径，证书失效、移除或格式错误会拒绝认证。构建多个测试实例时，分别准备数据库、HMAC 文件、产品密钥目录和引擎。环境变量仍属于进程，避免并行修改。

旧的 `api.NewServer`、`RegisterDefaultRoutes`、`service.New…Service` 等入口仍可使用默认实例。新增业务从已有的运行时取得服务，避免同一请求混用默认数据库与独立实例。单机多进程共享数据库时请参阅[数据库席位模式](seats.md)。

## 扩展一个功能

- **管理动作**　先确定操作者权限与审计内容，在服务层处理业务，再把控制器注册到 `registerRoutes`。新路由默认需要管理员身份。为兼容路径、拒绝访问和 TOTP 重放添加用例。参考[管理员权限](admin-roles.md)。
- **发证或授权变更**　单张与批量发证共用事务。产品存在性检查、写入和审计都用同一 `tx`。SQLite 单连接模式下，事务中再次通过根连接查询会等待自己占用的连接。任何失败都应回滚，成功提交后才更新内存席位。
- **席位操作**　跨授权清理使用排他锁。单授权操作先取得共享生命周期锁，再取得 License 锁，注册还需设备锁，最后才开事务。使用 `LockResolved` 时，定位查询仅提供 ID，等待锁时不得占用数据库连接。取得锁后重新检查当前授权。
- **接入协议**　将新传输接入同一个 `AccessController`，复用设备认证、业务错误映射和过载处理。测试通过其他协议注册的会话能否继续心跳、是否能正确拒绝强退后的请求。
- **自定义远控 MQTT 发布器**　实现 `service.MQTTPublisher`，构建时使用 `settings.Mount(engine, db, cfg, service.WithMQTTPublisher(publisher))`。只替换该实例的远控发布，不影响设备订阅通道。默认实现使用 Paho。

## 本地验证

在仓库根目录执行。真实 Broker 测试的依赖与环境变量、生产模式演练和硬件跳过条件见[回归指南](regression.md)。

```bash
go test -count=1 ./domain/service/internal/seatlock
go test -run 'TestMount|TestListenerLifecycle|TestInvalidAPISettings' . ./api
go test -mod=readonly -count=1 -timeout=4m ./...
go test -mod=readonly -race -count=1 -timeout=6m ./...
go vet -mod=readonly ./...
go build -mod=readonly ./...
```

[双实例测试](../api/mount_test.go)在两个库中使用相同产品、授权和设备 ID。核对单侧强退、凭据、在线席位和数据库关闭不会影响另一侧。[监听生命周期测试](../application_test.go)覆盖正常取消、监听异常和配置错误时不落库。
