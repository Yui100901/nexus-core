# 加密接入 v2 紧凑编码

v2 减少了心跳中重复编码的字节。它与 [v1 协议](secure-wire.md)共用应用配置、设备密钥、设备证书、会话和 HTTPS、WSS、MQTT TLS 入口。两版均要求签名、完整证书、请求去重与实时授权检查。v2 不压缩明文，也不允许用一次验签结果授权后续请求。

## 升级和调用

先更新全部服务实例。原客户端可继续使用 `secureaccess.SealRequest` 发送 v1。确认所有目标实例均支持 v2 后，客户端可对注册、激活、心跳、续会话按同一方式切换编码。

```go
frame, pending, err := secureaccess.SealCompactRequest(profile, signer, request)
if err != nil {
    return err
}
reply, err := exchange(frame)
if err != nil {
    return err
}
body, err := pending.OpenResponse(reply)
if err != nil {
    return err
}
return checkBusinessResult(body)
```

这里的 `exchange` 和 `checkBusinessResult` 由调用方实现。前者通过原有加密传输发送帧，后者检查业务结果、身份、版本与权益。只有有效的成功心跳且 `online=true` 才能授予使用权。请求失败或遇到不支持此格式的实例时，不自动重试其他协议版本。超时重试仍要重新生成请求 ID、临时响应密钥、签名和密文。

## 跨语言互通

1. 使用 v1 的请求字段。当签名正文包含非空 `certificate` 时，省略同一正文顶层的 `device_public`，完整的设备证书中已经包含该公钥。首次注册或其他不带证书的请求仍须发送 `device_public`。临时响应公钥 `reply_key` 始终必填。设备证明策略和凭据校验不变。
2. 将正文编码为 UTF-8 JSON。按 [RFC 7515 附录 F](https://www.rfc-editor.org/rfc/rfc7515#appendix-F) 生成分离载荷的 ES256 JWS。请求受保护头的 `typ` 为 `nexus-request-v2`，响应为 `nexus-response-v2`。签名输入仍包含按标准转为 base64url 的完整载荷，不启用 `b64=false`。设备证书自身保持 `nexus-device-v1`。
3. 将分离式 JWS 字符串、一个 LF 字节（十六进制 0A）和签名时的原始 JSON 字节按顺序拼接。分离式 JWS 只含受保护头、两个相邻的英文句点与签名。禁止重新序列化或整理载荷中的空白。拼接结果整体作为 JWE 明文，继续使用 ECDH-ES 和 A256GCM。外层 JSON 仍只有 `op`、`app_key`、`request_id` 和 `sealed`，整帧上限仍为 16 KiB。
4. 响应中的 `request_hash` 为上述请求 JWE 明文的完整 SHA-256 摘要，再以无填充 base64url 表示。计算时包括两个句点、LF 以及原始载荷。服务端使用请求对应的版本应答。客户端按发出时记录的版本严格验签，检查签名类型、请求摘要、应用、操作、请求 ID 和时效。每个 `Pending` 只接受一次应答。

服务端读取 v2 证书后，先用受信任的应用签名公钥校验证书、产品和应用，再用证书内的公钥验证本次请求签名。验签前读取的字段不具备授权效力。签名验证失败或证书无效时可能在建立可信应答通道前被拒绝。客户端不得依赖未验签的错误来决定重新注册或切换协议。

## 回归与测量

```bash
go test -race -mod=readonly ./secureaccess
go test -mod=readonly -run '^$' -bench '^BenchmarkSecureHeartbeat' -benchmem -count=5 ./secureaccess
```

微基准覆盖一次心跳的客户端封装、服务端验签、设备证书校验、服务端签名加密及客户端验签。输出中的 `wire-B/op` 是收发业务帧字节总数。微基准不包含数据库、网络和 TLS。评估服务吞吐请另行执行[多协议压测](../scripts/security-benchmark/README.md)。
