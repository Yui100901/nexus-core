# 单机生产启动检查

生产服务显式设置 `NEXUS_PRODUCTION=true`。未设置或为 `false` 时沿用本机开发配置。空字符串和其他拼写均会阻止启动。请把生产开关写进服务管理器的固定配置，并在脚本里检查必需的环境变量是否存在。只在开发环境使用默认配置和兼容的 YAML 加载行为。

## 准备服务目录

以下示例以已授权写入 `/srv/nexus` 的 Linux 服务账号执行。使用本地持久磁盘，在部署前核实真实挂载点。程序拒绝数据库 URI、相对路径和 UNC 路径，无法判断普通路径底层是否挂载了网络文件系统。管理员应将数据和密钥置于静态目录之外。

```bash
cd /srv/nexus
umask 077
install -d -m 0700 data data/access-keys
export NEXUS_PRODUCTION=true GIN_MODE=release
export NEXUS_TRANSPORT=proxy
export NEXUS_LICENSE_HMAC_FILE=/srv/nexus/data/license-hmac.key
export NEXUS_ACCESS_KEY_DIR=/srv/nexus/data/access-keys
```

生产模式支持两种身份来源，必须二选一。建议为多人值守配置 [NEXUS_ADMIN_USERS_FILE 与写操作二次认证](admin-roles.md)，移除旧的 `NEXUS_ADMIN_TOKEN`。监控用只读身份。用户文件及 TOTP 种子需另外加密备份。

使用兼容单管理员模式时，通过服务管理器或密钥管理工具注入 `NEXUS_ADMIN_TOKEN`，建议编码至少 32 个随机字节。程序只检查令牌长度至少 32 个字符且全部为可见 ASCII，不检测随机性。禁止把令牌写进命令行、安装包或日志。

`proxy` 只接受来自本机回环并带单一 HTTPS 转发头的请求。必须先在可信反向代理启用 HTTPS，覆盖客户端提供的转发头，将管理接口限制在受控网络。若服务进程直接供外部设备访问，使用 `NEXUS_TRANSPORT=tls`，设置 `NEXUS_TLS_CERT_FILE` 和 `NEXUS_TLS_KEY_FILE`，服务启动会核对证书与私钥和证书有效期。仍需要在实际设备上验证信任链、域名和代理配置。详见[部署与维护](operations.md)。

在工作目录保存一个 `config-dev.yml`。生产模式要求文件存在、字段名正确、只有一份 YAML 文档，端口、数据库路径、类型及默认名称均需明确给出。关闭 Swagger 和自动打开浏览器。SQLite 使用单连接，省略两个连接数时均默认为 1。服务使用 WAL 和 FULL，拒绝在路径中加入覆盖参数。

```yaml
port: 8080
swagger_enabled: false
auto_open_browser: false
db_list:
  default_db_name: prod
  connect_list:
    - name: prod
      db_type: sqlite
      db_path: /srv/nexus/data/nexus-core.db
      max_open_conns: 1
      max_idle_conns: 1
      conn_max_lifetime: 30
```

- 数据库及 HMAC 文件的直接上级目录和应用私钥目录使用 `0700`。数据库、HMAC 文件、TLS 私钥及应用私钥使用 `0600`。Windows 使用服务账号专属 ACL，程序不检查 Windows ACL。
- 启用 MQTT 时配置 `ssl://主机名:端口` 和独立账号，使用 `NEXUS_MQTT_ACCESS_PASSWORD` 注入设备接入口令。若配置文件含口令，文件须私有。远控 MQTT 还需单独的发布凭据。参阅 [MQTT 主题权限](mqtt-access.md)。
- 生产开关不会自动改变产品的认证策略。正式发放授权前，按[作者后台](author-security.md)验证测试产品并启用设备认证。切换后旧会话失效，需同步更新客户端。

## 首次初始化和日常启动

仅在新安装且目标数据库和 SQLite 辅助文件均不存在时，单独执行一次初始化。成功后进程关闭数据库并退出，不监听端口、不连接 Broker、不启动后台任务。HMAC 文件可预先安全提供 32 个随机字节，缺失时由初始化生成。

```bash
./nexus-core --init-production
```

重复初始化会报错且不会覆盖数据库。初始化中途被打断时，先在隔离位置核查和保留现场，确认后再使用新的空目录重试。不要把初始化参数写入常规服务启动命令。

```bash
./nexus-core
```

常规启动使用已有数据库，在迁移业务表前验证 License HMAC 记录、现有应用的私钥与公钥是否匹配。丢失数据库、密钥错配或数据库没有初始化记录均会阻止启动。连接池更换连接时同样禁止自动建库。通过实际 TLS 入口完成一次[部署验收](operations.md#验证部署)，测试注册、心跳、续期和重启，确认席位及审计记录符合预期。

## 现有安装升级

1. 停止写入，核对原进程的工作目录、实际数据库、HMAC 文件和应用私钥目录，制作配套备份。即使文件名相同也要核对真实路径。不要为已有部署再次执行初始化。
2. 在隔离环境把配置改为同一份数据和密钥的绝对路径，调整文件权限并验证。若旧版尚无 HMAC 元数据或设备认证表，先在隔离副本按[旧库升级说明](license-key-handling.md)完成迁移，使用本机回环入口并断开外部网络。核对原 Key、绑定和续期记录后再开启生产检查。
3. 按演练过的步骤应用到生产实例并启动，出现密钥错误时应从配套备份恢复。禁止删除数据库、替换 HMAC 文件或关闭生产检查来绕过报错。
