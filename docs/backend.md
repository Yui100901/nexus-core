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
| 领域规则 | [domain/entity](../domain/entity) | 计算授权状态、绑定决策、版本发布条件与回执允许的前置状态 |
| 查询与写入 | [Store](../persistence/repository/store.go) · [会话](../persistence/repository/session.go) · [心跳](../persistence/repository/heartbeat.go) | 复用调用方上下文和事务，执行条件更新，封装 SQLite 查询及凭据存储 |
| 数据库 | [manager.go](../persistence/base/manager.go) · [migration.go](../persistence/base/migration.go) | 连接池所有权、失败回收、迁移和历史数据修复 |

## 实例与生命周期

1. 入口读取本次启动的 YAML，校验传输方式和生产配置。调用 `api.ReadSettings()` 解析管理员与接入策略。配置错误时，在打开数据库前返回。
2. 用 `base.OpenDBManager` 打开连接池。生产重启先检查已有数据库、HMAC 和产品密钥，再执行迁移和 HMAC 初始化。首次初始化完成后直接退出。
3. 完成指令对账后，调用 `settings.Mount(engine, db, cfg)`。传入空的 `gin.New()` 引擎，确保所有路由都经过同一套认证中间件。返回的服务实例供业务层和发布任务使用，接入控制器负责三协议共用的队列和指标。
4. 端口绑定成功后启动席位监控、MQTT 订阅、定时发布和 HTTP 服务。收到终止信号或监听异常时取消后台任务，同时关闭接入与远控 WebSocket。HTTP 停机和后台等待共用 10 秒预算，超时会报告错误。连接池由创建它的启动流程关闭。

运行时配置在构建时读取。修改席位模式、远控开关、应用密钥目录或设备 CA 路径后应重启服务。已启用的设备 CA 会在验证时重新读取原路径，证书失效、移除或格式错误会拒绝认证。构建多个测试实例时，分别准备数据库、HMAC 文件、产品密钥目录和引擎。环境变量仍属于进程，避免并行修改。

旧的 `api.NewServer`、`RegisterDefaultRoutes`、`service.New…Service` 等入口仍可使用默认实例。新增业务从已有的运行时取得服务，避免同一请求混用默认数据库与独立实例。单机多进程共享数据库时请参阅[数据库席位模式](seats.md)。

## 一次业务变更经过哪些层

以[续期](../domain/service/license_renewal.go)为例，接口负责身份校验与参数转换。服务取得授权锁，在事务中读取授权和幂等记录。领域对象根据同一时刻计算续期结果，[续期仓储](../persistence/repository/license_renewal.go)按版本条件写入。服务检查写入结果，记录幂等键和审计，提交成功后再更新内存席位。

| 改动 | 放置位置 | 应验证的边界 |
| --- | --- | --- |
| 修改授权、绑定或发布规则 | `domain/entity` 的 `License.Restore`、`NodeLicenseBinding.PlanEnrollment`、`Version.PublishAt` 等方法 | 显式传入业务时刻。覆盖未激活恢复、到期时刻、归档后重绑及废弃版本 |
| 增加业务操作 | `domain/service` | 决定权限、锁顺序、事务范围、错误映射和提交后的动作。测试第二次写入或审计失败是否整体回滚 |
| 增加查询、条件更新或批量失效 | `persistence/repository` 的具名 `Store` 方法 | 过滤条件、分页、软删除、受影响行数和空范围。使用临时 SQLite，至少覆盖一次单连接事务 |
| 新增客户端入口或监控接口 | `api`、`api/dto` | 复用当前实例的服务，测试错误码、响应字段和实例隔离。就绪探测和管理员验证码同样经由运行时访问数据库 |

### 数据访问约定

- 请求使用 `repository.Use(db.WithContext(ctx))`。进入事务回调后使用 `repository.Use(tx)`，将同一个事务传给关联写入和审计。不要缓存事务内的 Store，或在回调中重新从运行时获取根连接。
- 单条读取用 `repository.IsNotFound(err)` 区分缺失与存储故障。旧构造器的可选查询保留 `(nil, nil)`。带版本或状态前置条件的写入还需处理零行更新，避免把竞争失败当作成功。
- 批量失效显式选择 `OneBinding`、`NodeBindings`、`LicenseBindings` 或 `ProductBindings`，零值范围会被拒绝。单张与批量发证都经过 Store 的凭据保护逻辑，明文只用于交付，日志与审计只使用提示信息。
- [心跳写入](../persistence/repository/heartbeat_write.go)先占用防重放标识，再设置保存点。拒绝心跳时可撤销遥测与会话变更，同时保留已消费的标识。单连接应用密钥查询只在排队时合并，获取连接后立即停止共享，避免复用轮换前的结果。

### 模块依赖约束

[自动检查](../internal/architecture/boundaries_test.go)随普通测试和竞态测试执行。它读取当前构建目标的生产包及其直接导入，用 Go 类型信息识别真实调用对象。集成测试可以跨层组装真实数据库。

- 领域实体、接口 DTO、席位锁、验证码计算只使用标准库，禁止引入数据库访问。仓储可使用领域类型和持久化模型，禁止反向依赖服务或接口。
- 服务层仅保留 GORM 的数据库句柄、上下文绑定、事务和 JSON 值类型。SQL、ORM 查询链和按列通用写入留在仓储层。接口层只允许装配入口使用数据库句柄类型。
- 兼容入口读取默认配置和全局实例的范围限定在 `api/legacy.go` 和 `domain/service/runtime.go`。新增子包继承最近的依赖规则。新增领域、持久化模块或引入新依赖时，先核对职责，再同步修改依赖表与[正反例](../internal/architecture/rules_test.go)。

## 扩展一个功能

- **管理动作**　先确定操作者权限与审计内容，在服务层处理业务，再把控制器注册到 `registerRoutes`。新路由默认需要管理员身份。为兼容路径、拒绝访问和 TOTP 重放添加用例。参考[管理员权限](admin-roles.md)。
- **发证或授权变更**　单张与批量发证共用事务。产品存在性检查、写入和审计都用同一 `tx`。SQLite 单连接模式下，事务中再次通过根连接查询会等待自己占用的连接。任何失败都应回滚，成功提交后才更新内存席位。
- **席位操作**　跨授权清理使用排他锁。单授权操作先取得共享生命周期锁，再取得 License 锁，注册还需设备锁，最后才开事务。使用 `LockResolved` 时，定位查询仅提供 ID，等待锁时不得占用数据库连接。取得锁后重新检查当前授权。
- **接入协议**　将新传输接入同一个 `AccessController`，复用设备认证、业务错误映射和过载处理。测试通过其他协议注册的会话能否继续心跳、是否能正确拒绝强退后的请求。
- **自定义远控 MQTT 发布器**　实现 `service.MQTTPublisher`，构建时使用 `settings.Mount(engine, db, cfg, service.WithMQTTPublisher(publisher))`。只替换该实例的远控发布，不影响设备订阅通道。默认实现使用 Paho。

## 本地验证

在仓库根目录执行。真实 Broker 测试的依赖与环境变量、生产模式演练和硬件跳过条件见[回归指南](regression.md)。

```bash
go test -mod=readonly -count=1 ./internal/architecture ./domain/entity ./persistence/repository
go test -count=1 ./domain/service/internal/seatlock
go test -run 'TestMount|TestListenerLifecycle|TestInvalidAPISettings' . ./api
go test -mod=readonly -count=1 -timeout=4m ./...
go test -mod=readonly -race -count=1 -timeout=6m ./...
go vet -mod=readonly ./...
go build -mod=readonly ./...
```

[双实例测试](../api/mount_test.go)在两个库中使用相同产品、授权和设备 ID。核对单侧强退、凭据、在线席位和数据库关闭不会影响另一侧。[监听生命周期测试](../application_test.go)覆盖正常取消、监听异常和配置错误时不落库。
