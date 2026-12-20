# 从空库到第一台在线设备

> 启用[应用密钥与设备认证](author-security.md)后，注册、激活、续会话和心跳均须使用[加密消息](secure-wire.md)。以下直接发送 Key 或会话的接入方式仅适用于兼容产品。三协议可运行示例见 [secure-access](../examples/secure-access/README.md)。

本例使用 Bash、Go 1.24.1 以上、curl 和可选的 jq。管理台另需 Node.js 24 和 npm。先在仓库根目录运行命令，选择未被占用的 8080 端口。测试服务默认只监听 127.0.0.1。

## 1. 建立独立工作目录

以下命令把测试程序、配置和数据库放到新目录。关闭终端前记住输出的路径。服务从**启动时所在目录**读取配置。

```bash
umask 077
demo_dir=$(mktemp -d)
printf 'Test directory: %s\n' "$demo_dir"
cp config-dev.yml "$demo_dir/"
go build -mod=readonly -o "$demo_dir/nexus-core" .
go build -mod=readonly -o "$demo_dir/" ./cmd/...
```

用密码管理器生成一个不含空格的临时随机令牌，保留到本次演练结束。以下命令在同一终端启动前台服务。要联调控制协议，在启动前另行执行 `export NEXUS_CONTROL_ENABLED=true`。仅测试订阅时保留默认关闭。

```bash
read -rsp 'Admin token: ' NEXUS_ADMIN_TOKEN && echo
export NEXUS_ADMIN_TOKEN
(cd "$demo_dir" && exec ./nexus-core)
```

第一次启动时自动创建 `data/nexus-core.db` 和表结构。若修改端口，请同步修改下文的服务地址和管理台中的 API 地址。

## 2. 区分进程存活、管理员认证与设备上线

另开终端，将第一步输出的实际目录粘贴到提示处。输入相同的管理员令牌。

```bash
read -r -p 'Test directory: ' demo_dir
read -rsp 'Admin token: ' NEXUS_ADMIN_TOKEN && echo
export NEXUS_ADMIN_TOKEN
export NEXUS_BASE_URL=http://127.0.0.1:8080
curl -qfsS "$NEXUS_BASE_URL/health"
printf 'Authorization: Bearer %s\n' "$NEXUS_ADMIN_TOKEN" |
  curl -qfsS -H @- "$NEXUS_BASE_URL/admin/session"
"$demo_dir/demo-product" -server "$NEXUS_BASE_URL" -heartbeats 3 -heartbeat-interval 1s
```

| 观察 | 应看到什么 |
| --- | --- |
| 健康检查 | HTTP 200，`data.status` 为 `ok`，仅表示路由可用 |
| 管理员会话 | HTTP 200，`data.control_enabled` 表示远控开关。401 时检查两个终端的令牌 |
| 示例程序 | 输出产品、版本、License 和节点 ID，连续三次 `online=true`，最后为 `demo completed` |
| 程序结束 | 停止心跳，最后一次成功上报后最多 120 秒释放席位。授权和绑定仍存在 |

示例程序会代为创建产品、发布版本和发证。每次运行都会写入数据。要查看按订单续费且重试不重复入账的完整步骤，请运行 [Bash 接入示例](api-examples.md)。正式客户端应仅持有自己的凭据。

## 3. 启动管理台

在另一个终端从仓库根目录启动。将管理员令牌留在后端和管理会话中，前端构建无需该令牌。

```bash
cd web
npm ci --no-audit --no-fund
npm run dev -- --host 127.0.0.1 --strictPort
```

打开 [本机管理台](http://127.0.0.1:5173/)，在顶栏确认 API 地址为 `http://127.0.0.1:8080`，保存后使用相同管理员令牌登录。点击「仪表盘」刷新，按示例输出的三个 ID 核对。若只看见绑定、在线数为 0，可在第二个终端再次运行示例，并在 120 秒内刷新。接下来可按[管理台操作手册](admin-guide.md)手工发证并演练换机。

想让设备只通过长连接注册、激活和心跳时，可直接运行 [WebSocket 示例](../examples/access-ws/README.md) 或[配置 MQTT 接入](mqtt-access.md)。请单独签发测试授权，保持远控关闭。两套示例都校验首跳后退出。

## 4. 可选的控制演练

服务进程需在启动时已开启远控。若刚设置变量，请先用 Ctrl+C 停止原服务，再从第一步的同一目录启动。下列示例在第二个终端执行，回调使用本机地址。

```bash
"$demo_dir/protocol-demo-product" -server "$NEXUS_BASE_URL"
"$demo_dir/shell-demo-product" -server "$NEXUS_BASE_URL" -command echo -args hello
```

前者验证 HTTP 与 WebSocket 字段映射和回执，输出两次 `conversion: ok`。后者执行固定白名单内的只读命令，成功时输出 `status=3` 和 `shell demo completed`。需要独立 Broker 的场景见 [MQTT 验收](mqtt-integration.md)。

## 5. 停止与保留数据

用 Ctrl+C 停止服务和 Vite，再在使用了凭据的终端执行 `unset NEXUS_ADMIN_TOKEN NEXUS_CONTROL_ENABLED`。重启时沿用原测试目录、配置与令牌。若不保留测试数据，停服后核对路径，仅清理第一步新建的目录。正式部署请阅读[部署与维护](operations.md)。
