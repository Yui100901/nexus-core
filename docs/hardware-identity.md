# TPM 签名与设备证明

适用于能统一登记设备的部署。Linux 客户端通过 tpm2-tools 访问持久化的 P-256 密钥，服务端可要求每条安全请求同时提交一张专用设备 CA 签发的 X.509 证书。此证书放在加密消息内，随设备签名一起校验。

| 凭据 | 谁保存 | 用途 |
| --- | --- | --- |
| TPM 签名私钥 | 设备 TPM | 签署请求。客户端仅持有对象句柄和使用授权 |
| X.509 设备证明 | 设备，签发机构可留存 | 由可信签发方确认特定设备、产品和设备公钥的对应关系 |
| 应用配置及业务设备证书 | 客户端 | 校验服务器身份和业务绑定。原有授权、席位、到期和强制下线规则继续生效 |
| 设备 CA 私钥 | 独立离线签发系统 | 签发设备证明。不可部署到 Nexus Core 或设备 |

**信任边界。** 服务端能验证签发链、身份、有效期和持钥签名。普通 CSR 只能证明申请者可使用该密钥。要保证硬件来源，签发方须独立检查设备登记信息、密钥属性和公钥，例如由受信任的现场管理员在受控设备上核对，或经独立 TPM 证明服务核准。不要仅凭客户端自报、软件 TPM 或 CSR 自动签发。当前未实现自动校验厂商背书证书、启动度量或远程 TPM Quote。已控制本机的进程仍可能调用有权使用的签名接口。

## 1. 在设备生成签名密钥

示例使用 Linux、TPM 2.0、资源管理器 `/dev/tpmrm0` 和 tpm2-tools 5.7。使用受信任的工具搜索路径，限制 TPM 访问权限。下列步骤需要设备管理员有权创建和持久化对象。先用 `tpm2_getcap handles-persistent` 核实选定句柄空闲。若设备已有托管策略，请使用组织规定的创建流程和层级授权。

在仓库根目录运行。每台设备为每个应用分配独立的签名密钥，妥善保存句柄和授权文件。只有首次配置才需执行本段。

```bash
set -e
umask 077
export TPM2TOOLS_TCTI=device:/dev/tpmrm0
export NEXUS_TPM_HANDLE=0x81010020
keydir="$HOME/.nexus-desktop-7"
mkdir -m 700 "$keydir"
export NEXUS_TPM_AUTH_FILE="$keydir/auth"
openssl rand 24 > "$NEXUS_TPM_AUTH_FILE"
tpm2_createprimary -Q -C o -G ecc -c "$keydir/primary.ctx"
tpm2_create -Q -C "$keydir/primary.ctx" -G ecc256:ecdsa-sha256 \
  -p "file:$NEXUS_TPM_AUTH_FILE" \
  -a 'fixedtpm|fixedparent|sensitivedataorigin|userwithauth|sign' \
  -u "$keydir/pub" -r "$keydir/priv"
tpm2_load -Q -C "$keydir/primary.ctx" -u "$keydir/pub" -r "$keydir/priv" -c "$keydir/device.ctx"
tpm2_evictcontrol -Q -C o -c "$keydir/device.ctx" "$NEXUS_TPM_HANDLE"
tpm2_readpublic -c "$NEXUS_TPM_HANDLE"
go run ./examples/device-csr -product-id 5 -device desktop-7 > "$keydir/device.csr"
openssl req -in "$keydir/device.csr" -verify -noout -text
```

`priv` 是由父密钥保护的 TPM 私有对象数据。签名程序只用持久化句柄。上述授权文件用于调用 TPM，须使用绝对路径、仅当前账号可读的普通文件，并保持父目录私有。切勿复制授权文件到应用配置、日志或管理台。设置 `NEXUS_TPM_HANDLE` 后，即使值为空、工具缺失、句柄无效、权限错误或设备不可用，客户端也会报错退出，不会改用文件私钥。

## 2. 签发设备证明

将 CSR 交给签发方。签发方核对产品 ID、实际设备、公钥和硬件来源后，按下列约束生成叶证书。

- 专用根 CA 直接签发，根证书自签、具备 CA 约束及 keyCertSign 权限。签发链仅支持一级，服务端使用一份 PEM 根证书。
- 叶证书公钥须与已核验的 TPM 签名公钥一致。要求 P-256、CA:FALSE、仅 digitalSignature 和仅 clientAuth，处于有效期内。
- 叶证书恰有一个 URI SAN，格式为 `urn:nexus-core:device:<十进制产品ID>:<设备码UTF-8原始字节的SHA-256小写十六进制>`。签发方须从自己的登记数据重新生成此值，不照抄 CSR 中的扩展。

示例中产品 ID 为 5，设备码为 `desktop-7`。在离线签发机上生成以下扩展，交给签发系统。证书有效期和序列号由签发系统管理。

```bash
hash=$(printf '%s' desktop-7 | sha256sum | cut -d ' ' -f 1)
cat > device.ext <<EXT
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=URI:urn:nexus-core:device:5:$hash
EXT
```

## 3. 配置验证与接入

服务端设置 `NEXUS_DEVICE_CA_FILE=/受保护目录/device-ca.pem` 并重启。变量未设置时不要求 X.509 证明。已设置时根证书为空、失效、不可读或格式不合法均拒绝验证。请先为目标产品启用安全接入，再核对旧式明文请求已被拒绝。根证书文件须防止未授权替换，在多进程部署中保持一致。启用此策略的实例应在全部安全请求中校验设备证明。

设备端保存收到的单张 PEM 叶证书，不附加证书链。将可信应用配置保存到 `profile.json`。沿用第一步的环境变量，运行[安全接入示例](../examples/secure-access/README.md)。

```bash
export NEXUS_DEVICE_ATTESTATION_FILE="$keydir/device.pem"
read -rsp 'License Key ' NEXUS_LICENSE_KEY && echo
export NEXUS_LICENSE_KEY
go run ./examples/secure-access -profile profile.json -state "$keydir/state" \
  -device desktop-7 -version 1.0.0 -op activate -url https://license.example.com/access/secure
unset NEXUS_LICENSE_KEY
go run ./examples/secure-access -profile profile.json -state "$keydir/state" \
  -device desktop-7 -version 1.0.0 -op heartbeat -url wss://license.example.com/access/ws
```

证明随每次请求发送。即使 TPM 正常，叶证书过期后也不能继续心跳。续证时使用同一签名公钥并重新核对登记关系。换机或更换签名密钥需走管理员重新授权流程。当前不查询 CRL 或 OCSP，设备丢失时应立即在业务后台封禁、撤销相关绑定并妥善处置可能泄露的凭据。CA 轮换需要协调替换全部受影响的叶证书和可信根。

## 4. 验收与限制

```bash
go test -mod=readonly -race -count=1 ./deviceidentity
bash examples/device-csr/test-swtpm.sh
```

第一条命令由测试临时签发证书，覆盖用途、公钥、身份、过期和错误根等情形。专用 TPM 入口在未指定测试句柄时跳过。第二条命令还需要 swtpm、tpm2-tools、swtpm TCTI、OpenSSL 和 sha256sum，使用回环端口 23690 和 23691，可通过 `NEXUS_TEST_TPM_PORT` 改起始端口。它单独启动软件 TPM、生成测试签名对象和临时 CA、签发设备证明并验证持钥签名，结束后清理测试文件。只在隔离测试机运行，避免其他进程接触回环测试端口。

要验证专用真实测试 TPM，先按第一步配置，保持相应的 TCTI 和授权文件，然后执行下列命令。仅在确认句柄是测试对象后设置该变量。

```bash
NEXUS_TEST_TPM_HANDLE="$NEXUS_TPM_HANDLE" go test -mod=readonly -count=1 -run '^TestTPMSign$' ./deviceidentity
```

本次验证使用 swtpm 0.7.1 与 tpm2-tools 5.7。真实设备的权限、性能、密钥持久性和厂商证明流程仍需在目标硬件验证。

参考 [tpm2_create](https://tpm2-tools.readthedocs.io/en/latest/man/tpm2_create.1/)、[tpm2_evictcontrol](https://tpm2-tools.readthedocs.io/en/latest/man/tpm2_evictcontrol.1/)、[tpm2_sign](https://tpm2-tools.readthedocs.io/en/latest/man/tpm2_sign.1/) 与 [Go X.509](https://pkg.go.dev/crypto/x509#Certificate.Verify)。
