# 一条命令保持订阅在线

接入方提供受信任的产品公开配置、服务地址、版本及每台设备独立的私有状态目录。用户只在首次绑定时输入 License Key。客户端生成设备签名密钥，加密注册，再用设备证书和短期会话发送心跳。服务端私钥永远留在服务端。**后续心跳不发送原 License Key。**

先在[作者后台](../../docs/author-security.md)为产品启用设备认证，并用可信渠道将该产品的公开配置保存到 `profile.json`。在仓库根目录构建后即可启动。下面的 Bash 示例通过标准输入交付一次性输入，命令行和工作目录不会留下 License Key。

```bash
umask 077
go build -mod=readonly -o ./access ./examples/secure-access
args=(-watch -profile ./profile.json -state "$HOME/.my-app-device" \
      -url https://license.example.com/access/secure -version 1.0.0)
(read -rsp 'License Key ' key && printf '%s\n' "$key") | ./access "${args[@]}" -key-stdin
```

按 Ctrl+C 退出。以后运行 `./access "${args[@]}"` 即可，重启终端后先重新定义 `args`。可以直接分发编译后的可执行文件，终端用户无需安装 Go。省略 `-device` 时用本地公钥和应用标识派生稳定设备码，首次绑定后可从私有的 `session.json` 核对 `device_code`，勿公开该文件。已有稳定设备码时可显式传入。

持续模式 `-watch` 固定使用加密签名的 [v2 消息](../../docs/secure-wire-v2.md)，无需另加 `-compact`。同样的命令可将 `-url` 换为 `wss://license.example.com/access/ws`，或换为 `ssl://broker.example.com:8883` 并增加 `-channel alpha` 及下文的 MQTT 设备凭据。请先在测试产品确认对应的证书链、服务端版本和 MQTT 主题 ACL。明文端点仅用于回环 IP 的本机实验。

## 在 Go 应用内接入

业务只调用 [secureclient.Run](../../secureclient/client.go)，在受控功能入口读取最新状态。以下函数用 `context` 管理生命周期，阻塞至用户退出或终止错误。可在应用自己的后台任务中运行。以本仓库模块为例，导入 `context`、`sync/atomic`、`nexus-core/secureaccess`、`nexus-core/secureclient`。

```go
var subscription atomic.Value

func watchLicense(ctx context.Context, profile secureaccess.Profile, stateDir, firstKey string) error {
    return secureclient.Run(ctx, secureclient.Options{
        URL: "https://license.example.com/access/secure", Profile: profile,
        StateDir: stateDir, Version: "1.0.0", LicenseKey: firstKey,
    }, func(s secureclient.Status) { subscription.Store(s) })
}

func enabled() bool {
    status, _ := subscription.Load().(secureclient.Status)
    return status.Active()
}
```

- `profile` 由发行方从受信配置读取。`firstKey` 仅在首次登记时提供，之后传空字符串。若启动时已有有效状态，客户端不使用输入的长期 Key。
- 回调须快速返回。应用应替换整个状态，每次执行受限操作前调用 `Active()`，按需检查 `FeatureMask`，并在暂停时中断已开始的订阅任务。不要只读取第一次成功，也不要把上次允许状态写入磁盘。进程退出或 Run 返回后保持暂停。
- 同一状态目录只允许一个运行实例。Linux、macOS、Windows 使用随进程释放的文件锁。请先停止旧进程再切换协议。使用后备目录锁的平台异常退出后，须确认无进程占用再清理 `.access.lock`。
- 首跳确认后才启用。每次成功心跳自动延长会话空闲时限，第二跳按服务端建议间隔的 50% 至 100% 随机错峰，以后按该间隔发送。重启时若保存的会话已空闲到期、临近到期或是无截止记录的旧格式，先用证书和原会话签名执行 `resume`，再发心跳。每次轮换先原子保存新令牌。服务端仍核验持钥证明、当前绑定和授权。
- 心跳网络错误、过载或满席会暂停受限功能，最多退避 5 次，采用随机抖动，上限依次为 1、2、4、8、16 秒。过载遵守服务端等待下限，超过预算时停止。掉线后重建连接，MQTT 会重新订阅。每次重试重新签名和加密。注册、激活和轮换的应答丢失会停止，避免盲目重发有副作用的操作。
- 明确拒绝、强制下线、证书异常、身份或权益校验失败均停止，不会自动改用长期 Key 注册。排查终止错误后由用户主动决定是否恢复，避免用进程管理器无限重启。设备码或密钥丢失时参照下文的一次性恢复流程。

### 可选的短时离线宽限

默认关闭。服务端设置 `NEXUS_OFFLINE_GRACE_SECONDS`，持续客户端同时设置 `-grace 120s` 或 `Options.Grace` 才能使用。窗口从**最近一次成功心跳发出时**起算，最长 120 秒，同时受服务端签发时限、客户端上限、订阅及会话截止时间约束。只有当前进程验签通过的在线确认可在随后的网络中断时提供有限宽限，此时 `Status.Offline` 为真。客户端会继续有界重试，重试耗尽可能提前停止。任何明确拒绝、验签失败、过载或进程退出均停止使用宽限。断网期间无法实时获知封禁和撤销，要求即时停用的产品保持关闭。

## 单次验证与管理操作

默认单次命令发送 v1。确认服务端已升级后，在下列命令中加入 `-compact` 即可使用 v2。原应用配置、私钥、证书和会话可继续使用。三种传输和四种操作均支持该参数，失败不会切回旧格式。单次命令只验证一次在线状态后退出，不应独立用于持续授权。

### 可选的硬件签名

默认使用软件私钥。Linux 设备可先按 [TPM 签名与设备证明](../../docs/hardware-identity.md)配置 `NEXUS_TPM_HANDLE`、`NEXUS_TPM_AUTH_FILE` 及设备证明，再使用下列命令。启用 TPM 后，设备通过持久化句柄签名，状态目录不再生成或读取 `device.p8`。签名器不可用时客户端终止运行。

### 准备可信配置

1. 在独立测试库创建产品、发布版本并签发测试授权。使用开启安全接入的产品。请关闭远控，示例不保存首次签发的远控节点令牌。
2. 从管理台复制该产品的完整公开配置，保存为 `profile.json`。文件顶层应有 `product_id`、`app_key`、`signing_key` 和 `encryption_key`。如果使用管理 API，请只保存 `data.profile`。通过受信任的发布渠道分发这个文件，防止他人替换其中的服务器公钥。
3. 在仓库根目录使用 Bash 执行下列命令。将设备码、版本及服务地址换为真实测试值。明文地址仅限本机回环测试，远程连接需要有效的 TLS 证书和正确的主机名。服务端与设备需校准时间。

```bash
umask 077
demo=$(mktemp -d)
go build -mod=readonly -o "$demo/access" ./examples/secure-access
profile="$PWD/profile.json"
state="$demo/device-a"
device=desktop-a
common=(-profile "$profile" -device "$device" -version 1.0.0)
http_url=http://127.0.0.1:8080/access/secure
ws_url=ws://127.0.0.1:8080/access/ws
```

每个设备和授权绑定使用独立的 `-state` 目录。正式接入时在受保护的用户目录中选择固定路径，避免把私钥放入安装包、源码、同步盘或日志。保留同一份状态时请串行启动，不能让多个进程同时轮换一个会话。

### 首次激活

```bash
read -rsp 'License Key ' NEXUS_LICENSE_KEY && echo
export NEXUS_LICENSE_KEY
"$demo/access" "${common[@]}" -state "$state" -op activate -url "$http_url"
unset NEXUS_LICENSE_KEY
```

将 `activate` 换为 `register` 可验证首次注册自动激活，两者任选其一。客户端先验证服务器签名、设备证书及会话，再发出心跳。只有响应身份与请求匹配、权益版本有效且确认在线，才会输出 `heartbeat online=true`。程序退出后停止续报，在线席位按超时规则释放。

### 复用设备身份

第二次启动无需输入 License Key。可切换到 WebSocket 发送心跳，然后通过 HTTP 主动轮换短期会话。成功轮换后会立即用新会话发一次心跳。

```bash
"$demo/access" "${common[@]}" -state "$state" -op heartbeat -url "$ws_url"
"$demo/access" "${common[@]}" -state "$state" -op resume -url "$http_url"
```

`heartbeat` 是默认操作。会话正常空闲到期后可以显式执行 `resume`。客户端提交原会话、设备证书和本次签名，由服务端核对状态。明确拒绝、响应超时或校验失败时程序直接失败，不会自动尝试长期 Key 或重新注册。

### 使用 MQTT

按 [MQTT 接入与 ACL](../../docs/mqtt-access.md) 配好仅允许设备 `alpha` 读写自己主题的账号，使用同一绑定继续验证。Broker 地址、通道和前缀按实际配置填写。设置下方的 MQTT 参数后，首次激活也可直接使用 MQTT，无需经过 HTTP。

```bash
read -rsp 'Device MQTT password ' NEXUS_MQTT_PASSWORD && echo
export NEXUS_MQTT_USERNAME=alpha NEXUS_MQTT_PASSWORD
mqtt_args=(-url tcp://127.0.0.1:1883 -channel alpha -prefix nexus/access/v1)
"$demo/access" "${common[@]}" -state "$state" -op heartbeat "${mqtt_args[@]}"
unset NEXUS_MQTT_USERNAME NEXUS_MQTT_PASSWORD
```

远程示例地址为 `https://license.example.com/access/secure`、`wss://license.example.com/access/ws` 和 `ssl://broker.example.com:8883`。MQTT 使用清洁会话，先订阅再发布。PUBACK 不能证明已授权，客户端只接受匹配当前请求且已验证的业务响应。

## 强制下线、遗失和重新授权

强退或撤销后保留旧目录以便核对，停止自动续报。用户主动确认重新登录后，由管理员核实绑定、签发一次性恢复授权码。使用同一设备码、原 License Key、新状态目录和新设备密钥完成激活。管理端按设备码绑定恢复码，不能跨设备使用。

```bash
read -rsp 'License Key ' NEXUS_LICENSE_KEY && echo
read -rsp 'One-time device grant ' NEXUS_DEVICE_GRANT && echo
export NEXUS_LICENSE_KEY NEXUS_DEVICE_GRANT
next="$demo/device-a-recovered"
if "$demo/access" "${common[@]}" -state "$next" -op activate -url "$http_url"; then
  state="$next"
fi
unset NEXUS_LICENSE_KEY NEXUS_DEVICE_GRANT
```

如果换机且需要改变设备码，先由管理员解绑旧设备，再用新码和独立目录注册。不要把原设备的密钥文件复制到新设备。

## 凭据与示例边界

- `app_key` 是公开应用标识。每次请求在本地签名，业务内容随后加密，设备私钥不会发送。响应解密、验签和关联检查由 [secureaccess](../../secureaccess) 完成。
- 软件示例在 `-state` 内保存 `device.p8` 和 `session.json`。前者是未额外加密的 PKCS#8 私钥，后者包含设备证书、短期会话和已确认权益版本，不保存 License Key 或恢复授权码。Unix 下目录和文件仅允许当前用户访问，Windows 下需预先限制目录 ACL。复制完整软件状态仍可能复制身份。生产环境优先以硬件保护的 `crypto.Signer` 替换 [deviceSigner](../../secureclient/signer.go)。
- 注册响应确认后先保存新会话再发首跳。若首跳因满席失败，可以按[重试策略](../../docs/heartbeat-client.md)再试心跳。若激活响应在途中丢失，本机可能没有证书，需联系管理员核实授权后恢复。
- 退出单次演练后在受控环境中清理临时目录。实际部署使用持续模式，保留并保护设备状态。
