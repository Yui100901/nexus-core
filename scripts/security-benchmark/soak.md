# 单机 SQLite 长稳与集中重连演练

在隔离的 Linux 测试机上使用普通账号，先准备[压测工具和依赖](README.md)。按目标机核号配置进程，默认服务占用 0–2，客户端 3–5，TLS 代理 6–7，Broker 8。全部服务只绑定回环地址。请勿在客户主机上运行。

脚本每次在新目录生成临时授权、设备密钥、TLS 证书、MQTT 用户与主题 ACL。使用一个独立 SQLite 库和内存席位。设备按 HTTPS、WSS、MQTT TLS 轮流分配。设备与代理之间启用 TLS 1.3，MQTT 直连本地 TLS Broker。设备使用独立 P-256 软件密钥、严格 v2、设备证书和短期会话。注册后每轮核对已验签的身份、授权、在线状态、会话截止时间和业务有效期。心跳成功会刷新 15 分钟空闲期限，驱动不会在授权失效后自动重注册。临时 TLS 证书有效期按运行天数加一天设置。

## 先跑三分钟

在仓库根目录运行。工作目录需有足够的本地磁盘空间。输出文件必须尚不存在。

```bash
set -eu
bench="$PWD/scripts/security-benchmark"
work=$(mktemp -d "$PWD/../nexus-soak-XXXXXXXX")
python3 -B -m unittest discover -s "$bench"
python3 -B "$bench/soak.py" --work-root "$work" --output "$work/drill.jsonl" \
  --production --devices 120 --workers 12 --minutes 3 --period 60 --faults
tail -n 1 "$work/drill.jsonl"
```

- `--production` 启用生产启动校验，用 `--init-production` 初次建库，随后按生产模式重新启动。仅操作临时目录中的数据库、密钥和配置。省略此选项时仍使用相同的严格签名、TLS 和 Broker ACL。
- 计时从完成注册并确认尚无席位后开始。第 0 波立即发首跳，随后每隔 `--period` 秒向全部设备发一次心跳，包含计时终点的一波。3 分钟、60 秒周期共 4 波，120 台设备应累计 480 次心跳、18 笔续费。除首跳外，每 20 台选一台通过管理 API 加时 1 小时，每波轮换，20 波覆盖全部设备。
- `--faults` 在首跳后强制终止本次创建的 Broker 并重启，等待原服务重新订阅。在运行中段另一波前强制终止服务，使用相同 SQLite 和密钥重启，并确认内存席位为空。两次都由驱动集体重建三协议连接，复用原会话，下一波核对所有目标席位。HTTPS 使用分片连接池，WSS 和 MQTT 每台设备各自建立长连接。演练在两波之间注入故障，衡量集中重连和恢复，不测故障中的请求成功率，也不能替代[真实客户端](../../examples/secure-access/README.md)的重试策略验证。
- `--minutes` 取 1–10,080 分钟，`--period` 取 1–60 秒并需整除总秒数。模拟实际周期使用 60 秒。其他取值改变发送频率，不会加快系统时钟。`--faults` 至少需要两个间隔。默认 3 个分片，设置 `--workers` 时应为分片数的整数倍。

## 长稳计划

先确认主机可容纳所有长连接、文件描述符、数据库和 WAL 增量，准备数 GB 以上的空闲空间。下列两次长测各产生约 4,320 万次心跳和 216 万笔续期，需持续关注剩余空间。建议在独占的测试机上依次实跑。先做无中断基线，再独立开启故障演练，以免重启掩盖进程的资源增长。

```bash
python3 -B "$bench/soak.py" --work-root "$work" --output "$work/10k-72h.jsonl" \
  --production --devices 10000 --workers 48 --minutes 4320 --period 60
python3 -B "$bench/soak.py" --work-root "$work" --output "$work/30k-24h.jsonl" \
  --production --devices 30000 --workers 48 --minutes 1440 --period 60
python3 -B "$bench/soak.py" --work-root "$work" --output "$work/10k-reconnect.jsonl" \
  --production --devices 10000 --workers 48 --minutes 5 --period 60 --faults
```

## 验收记录

每个事件单独写入 JSONL 并同步落盘。可以用 `tail -f` 查看变化。终端输出和报告都不含原始凭据及请求正文。

| 事件 | 复核项 |
| --- | --- |
| `plan` | Git 提交、服务文件摘要、规模、周期及模式 |
| `connect`、`enroll` | 各协议建连、注册与激活结果 |
| `fault`、`reconnect` | 中断目标、重连成功数及从中断到重连完成的秒数。完整业务恢复另看下一波 |
| `heartbeat` | `after_restart` 标出故障后的首波。看 `protocol_success`、`renewed`、席位及数据库累计加时。延迟分位数包含心跳与续费。检查 `max_gap_s`、服务峰值 RSS、进程描述符、数据库与 WAL 体积及主机余量 |
| `final` | `complete`、实测秒数、总波数、累计心跳、续期与重连数。无结束记录或 `complete=false` 均不能视为通过 |

每波需在下一计划时刻前完成并核对结果，逐设备成功心跳间隔须小于 120 秒。任一请求失败、目标在线数或续费核对不符、子进程异常、内存或磁盘余量触及保护线都会中止。按 Ctrl+C 或向脚本发送 SIGTERM 可提早结束并回收临时服务，保留已有记录。脚本不为异常波次自动补发。试验只对实跑的时长、设备数和认证配置有效，三分钟通过不能代替 72 小时实测。
