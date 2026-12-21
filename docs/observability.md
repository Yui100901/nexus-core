# 单机就绪、运行指标与告警

把设备入口和管理入口分开。以下两个新路径只在受限管理网放行，使用 HTTPS 与管理身份。不要将令牌放在 URL、命令行或设备上。管理接口前有代理前缀时在基地址中保留它。

| 探测 | 作用 | 动作 |
| --- | --- | --- |
| `GET /health` | 无认证，进程存活。不访问数据库 | 持续无法响应再排查进程 |
| `GET /readyz` | 管理认证。1 秒上下文预算内申请连接，检查核心授权表，在回滚事务中尝试零行更新。正常 200，数据库不可用 503 | 暂停切入流量，查文件、磁盘、写锁与连接池，恢复后复查 |
| `GET /metrics` | 管理认证，Prometheus 文本格式。读取进程计数器，不执行探测写入 | 用于定位服务异常、接入拥塞和 SQLite 等待 |

就绪检查不会增加授权、席位或日志记录。SQLite 驱动等待底层锁的实际耗时可能超过上下文预算。探测不模拟落盘提交、密钥轮换或公网链路。不要高频抢占唯一连接。建议每 30 秒采集一次，另用隔离测试产品和专用设备跑[持续心跳](../examples/secure-access/README.md)，验证真实数据库提交及传输。在正式版本升级后复测注册、强退、续期和设备切换。探针失败时先保留日志并排查，避免用反复重启代替诊断。

## 本机运行一次检查

Python 3 标准库即可。由服务管理器注入 `NEXUS_MONITOR_TOKEN`，值取受限管理身份的 Bearer 凭据，不含 Bearer 前缀。若使用单管理员模式，此令牌可执行写操作，必须妥善保护。需要私有 CA 时增加 `--ca /path/to/ca.pem`。脚本要求可信 HTTPS，拒绝跳转和明文地址。

```bash
umask 077
install -d -m 0700 /srv/nexus/monitor
python3 -B scripts/watch.py --base https://admin.example.org/api \
  --state /srv/nexus/monitor/status.json --threshold 3
```

使用 systemd 定时器每分钟执行，或在已有监控平台按同样周期运行。每个目标独占一个状态文件，避免并发采集。第一轮建立基线。就绪或采集失败立即告警。两次成功采样间处理错误或接入过载增量达到阈值时告警。进入异常或异常类型改变时标准输出一条 JSON，持续异常返回非零，恢复时输出 recovered 并返回 0。将标准输出接入已有告警渠道。脚本本身不发送外部消息。重启计数器可能清零，采样无法捕获两次探测之间全部重启和故障。

## 已有 Prometheus 的部署

将以下片段合并到受限采集器的 scrape_configs，令牌文件只能由采集器读取。独立采集 /readyz 的 HTTP 状态和证书有效期。

```yaml
scrape_configs:
  - job_name: nexus
    scheme: https
    metrics_path: /api/metrics
    scrape_interval: 30s
    authorization:
      credentials_file: /run/secrets/nexus-monitor
    static_configs:
      - targets: ['admin.example.org:443']
```

- `nexus_access_total` 覆盖进入共享执行队列的请求及 MQTT 分发容量拒绝。success、denied、error、overload 分别统计成功、业务拒绝、内部异常、无法取得名额。密文按内部业务码计数。解析前丢弃、重复 MQTT 帧和网络发送失败不在此计数中。
- `nexus_access_active`、`nexus_access_waiting`、`nexus_access_queue_capacity` 是执行、排队及队列上限。过载包含取消、等待超时和队列已满。
- `nexus_db_in_use`、`nexus_db_wait_total` 和 `nexus_db_wait_seconds_total` 反映使用中的连接、累计连接等待次数与等待总秒数。后两项的 5 分钟增量相除可估计平均等待，分母为零时跳过。池等待包含管理和业务请求。
- `nexus_go_heap_bytes` 和 `nexus_go_goroutines` 观察 Go 堆及协程趋势。磁盘余量、内存驻留量及证书到期时间应由主机或代理监控补齐。

告警演练请使用隔离实例。将采集地址临时切到测试机未监听的 HTTPS 端口，应输出 probe_failed。恢复原地址后检查 recovered。另将队列设为 0，执行名额设为 1，向测试产品提交并发心跳，检查 overload 增量。恢复容量后再次采集验证告警解除。不要对在线客户做故障注入。
