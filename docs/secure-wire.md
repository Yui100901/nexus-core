# 应用密钥、设备证书与加密消息

本文说明默认 v1 格式。升级服务端后可显式选用 [v2 紧凑编码](secure-wire-v2.md)，保留完整设备证书、会话、请求签名及双向加密。两种编码共用同一防重放记录。客户端按请求固定版本，拒绝自动降级。

设备每次发送应用的公开标识 `app_key`。心跳还在加密正文内携带设备证书、短期会话和本次请求的持钥签名。授权服务需要同时核对这些信息及当前的在线资格。**设备和服务端的私钥始终保存在各自一侧。**

首次接入可以直接运行 [Go 示例](../examples/secure-access/README.md)。下文说明 [secureaccess 包](../secureaccess/) 的消息格式，供其他语言的客户端对接。

## 可信配置与密钥分工

通过受信任的安装包或经过验证的配置渠道，将管理台导出的完整应用配置分发给对应的客户端。应用配置可以公开，但必须防止被替换。拒绝从尚未验证的响应或同一条 MQTT 消息中接受新的信任公钥。

| 配置字段 | 含义 |
| --- | --- |
| `product_id` | 产品 ID，正整数 |
| `app_key` | 32 个小写十六进制字符，路由和选择应用配置时使用 |
| `signing_key` | 应用签名公钥，验证设备证书和服务端响应 |
| `encryption_key` | 独立的应用加密公钥，供设备加密请求 |

设备另行生成自己的长期 P-256 签名密钥，支持 Go 的 `crypto.Signer` 接口。外部签名器的 `Public()` 返回 `*ecdsa.PublicKey`，`Sign` 接收 SHA-256 摘要，返回 ASN.1 DER 编码的 ECDSA 签名。SDK 验证签名后转换为 ES256 所需的定宽格式。每个请求再生成一对独立的临时响应密钥，用完即丢弃。

## 可选的设备证明

部署专用设备 CA 时，在每个请求的签名正文中加入 `attestation` 字段，值为一张 PEM 编码的 X.509 叶证书字符串。该证书将产品、设备码与签名公钥绑定。它与激活时签发的业务设备证书 `certificate` 分别校验。配置方法及信任边界见 [TPM 签名与设备证明](hardware-identity.md)。

## 三种传输共用的外层消息

| 传输 | 发送方式 |
| --- | --- |
| HTTPS | 向 `POST /access/secure` 发送 JSON |
| WSS | 连接 `/access/ws` 后发送一条 UTF-8 文本消息 |
| MQTT over TLS | 按 [Broker 部署说明](mqtt-access.md) 配置设备专属通道，订阅响应后向请求主题发布，QoS 1，禁用保留消息 |

加密请求和加密应答均为以下四字段对象。每个完整对象上限 16 KiB，包括 JOSE 和 JSON 编码开销。下例省略了真实的密文。

```json
{
  "request_id": "be295ced105c4968ca73d1ed3bed90ef",
  "op": "secure",
  "app_key": "0123456789abcdef0123456789abcdef",
  "sealed": "<compact JWE>"
}
```

`request_id` 是每次请求独立生成的 16 字节安全随机数，转为 32 位小写十六进制。签名内外的应用标识和请求 ID 必须一致。网络代理或 Broker 仍能看到这些外层字段、主题、消息大小和时间。请继续验证 TLS 证书，限制设备和主题权限，不记录完整报文或解密后的凭据。

## 签名与加密顺序

1. 把请求或应答正文编码为 UTF-8 JSON，用 ES256 生成 [JWS Compact](https://www.rfc-editor.org/rfc/rfc7515) 字符串。受保护头的 `typ` 分别是 `nexus-request-v1` 和 `nexus-response-v1`。签名验证以实际收到的 JWS 编码为准，验证前不要先解析再重排 JSON。
2. 用 [JWE Compact](https://www.rfc-editor.org/rfc/rfc7516) 加密整段 JWS。限定 `alg=ECDH-ES`、`enc=A256GCM`，不使用压缩。请求接收方持有应用解密私钥。应答接收方持有该请求的临时响应私钥。
3. 将 JWE 字符串写入 `sealed`。应用配置和正文中的公钥都是 P-256 的 X.509 SubjectPublicKeyInfo DER，采用无填充 base64url。JWE 自身的 `epk` 仍按 JOSE 规范使用 JWK。

## 已签名的请求正文

`SealRequest` 负责设置 `request_id`、`app_key` 和 `issued_at`，附加产品 ID、设备签名公钥和临时响应公钥。设备私钥签署整个对象，包括业务操作、产品、凭据、版本、时间和响应密钥。示例使用占位值，实际请求应使用当前时间。

```json
{
  "request_id": "be295ced105c4968ca73d1ed3bed90ef",
  "app_key": "0123456789abcdef0123456789abcdef",
  "op": "heartbeat",
  "issued_at": 1797724800,
  "product_id": 1,
  "device_public": "<设备签名公钥>",
  "reply_key": "<本次临时响应公钥>",
  "certificate": "<设备证书 JWS>",
  "token": "<当前会话原值>",
  "data": {"device_code":"desktop-a","product_id":1,"version_code":"1.0.0"}
}
```

- 首次 `activate` 或 `register` 时，在 `data` 内增加 `license_key` 和 `request_session: true`。有一次性恢复授权码时，使用签名正文顶层的 `grant`。按产品策略提供的设备证明放入 `attestation`。未使用的可选字段直接省略。
- 后续 `heartbeat` 携带当前设备的证书和会话。会话令牌无需 `Bearer` 前缀。正常轮换会话时使用 `resume`。不得收到明确拒绝后自动使用原始 Key 重注册。
- `issued_at` 为 Unix 秒，允许与本地时钟相差最多 90 秒。校准设备与服务端时钟。服务端还要原子检查请求 ID，单纯检查时间不能阻止重复使用。超时后丢弃本次等待状态，重试需从头生成新 ID、临时响应密钥和签名。

### 设备证书

设备证书由服务端决定序列号并签发，格式为 ES256 JWS，受保护头 `typ=nexus-device-v1`。正文为 `product_id`、`node_id`、`license_id`、`app_key`、`device_public`、`serial`。它用于描述授权绑定，与 TLS 证书、硬件证明分别验证。

客户端用 `VerifyCertificate` 核对签名、应用和产品，再把证书中的设备公钥与本机签名器的公钥比较。服务端还要验证当前绑定和序列号，检查授权状态、会话、强制下线与并发限制。持有一份证书不能证明当前可用。

## 已签名的应答正文

`request_hash` 是对应请求的完整紧凑 JWS 字符串的 SHA-256 摘要，使用无填充 base64url 编码。应答另含服务端当前的 `issued_at`。以下为解密后的拒绝示例。

```json
{
  "request_id": "be295ced105c4968ca73d1ed3bed90ef",
  "app_key": "0123456789abcdef0123456789abcdef",
  "op": "heartbeat",
  "request_hash": "<请求 JWS 摘要>",
  "issued_at": 1797724801,
  "reply": {
    "request_id": "be295ced105c4968ca73d1ed3bed90ef",
    "op": "heartbeat",
    "code": 403,
    "message": "access session invalid or expired",
    "reason": "session_invalid",
    "retryable": false
  }
}
```

使用发送时保留的 `Pending.OpenResponse` 解密、验证服务端签名、时效、请求摘要和应答关联。每个等待对象只接收一次有效应答。未验证、超时、无对应请求、重复或明文的响应都不能授予使用权。

成功解封只表示应答可信。客户端仍需核对 `reply.code`、设备、产品、授权、权益版本和到期时间，并且仅在成功心跳的 `data.online=true` 时开放使用。明确失败时遵循[心跳恢复规则](heartbeat-client.md)。不要在超时后保留可恢复使用的旧成功应答。
