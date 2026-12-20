# 设备证书接入示例

默认发送 v1。确保服务端已升级后，在下列命令中加入 `-compact` 即可使用 [v2 紧凑编码](../../docs/secure-wire-v2.md)。同一设备可以保留原应用配置、私钥、证书和会话。三种传输和四种操作均支持该参数，失败不会切回旧格式。

同一个 Go 客户端可通过 HTTPS、WSS 或 MQTT 连接 Nexus Core。注册或激活后立即发送首跳。以后再次启动直接用原设备证书、设备签名和短期会话发送心跳，可以切换协议。每次运行只验证一次在线状态，然后退出。

## 可选的硬件签名

默认使用软件私钥。Linux 设备可先按 [TPM 签名与设备证明](../../docs/hardware-identity.md)配置 `NEXUS_TPM_HANDLE`、`NEXUS_TPM_AUTH_FILE` 及设备证明，再使用下列命令。启用 TPM 后，设备通过持久化句柄签名，状态目录不再生成或读取 `device.p8`。签名器不可用时客户端终止运行。

## 准备可信配置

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

## 首次激活

```bash
read -rsp 'License Key ' NEXUS_LICENSE_KEY && echo
export NEXUS_LICENSE_KEY
"$demo/access" "${common[@]}" -state "$state" -op activate -url "$http_url"
unset NEXUS_LICENSE_KEY
```

将 `activate` 换为 `register` 可验证首次注册自动激活，两者任选其一。客户端先验证服务器签名、设备证书及会话，再发出心跳。只有响应身份与请求匹配、权益版本有效且确认在线，才会输出 `heartbeat online=true`。程序退出后停止续报，在线席位按超时规则释放。

## 复用设备身份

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
- 软件示例在 `-state` 内保存 `device.p8` 和 `session.json`。前者是未额外加密的 PKCS#8 私钥，后者包含设备证书、短期会话和已确认权益版本，不保存 License Key 或恢复授权码。Unix 下目录和文件仅允许当前用户访问，Windows 下需预先限制目录 ACL。复制完整软件状态仍可能复制身份。生产环境优先以硬件保护的 `crypto.Signer` 替换 [deviceSigner](signer.go)。
- 注册响应确认后先保存新会话再发首跳。若首跳因满席失败，可以按[重试策略](../../docs/heartbeat-client.md)再试心跳。若激活响应在途中丢失，本机可能没有证书，需联系管理员核实授权后恢复。
- 真实客户端需要按注册返回的 `heartbeat_interval` 持续上报，逐次判断授权状态和到期时间。退出本次演练后在受控环境中清理临时目录。
