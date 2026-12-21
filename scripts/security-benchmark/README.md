# Nexus Core 三协议性能对照

下列命令在独立测试实例对比 7dc7883 与当前提交。两版均使用 TLS 1.3、应用级双向签名和加密、设备证书及持久化防重放。两边均显式选择紧凑 v2，保持协议一致。脚本生成 results.json 和 report.md，不使用实际的账号、凭据或业务数据库。

逐级验证受 60 秒心跳约束的设备数量请见[在线容量阶梯](capacity.md)。混合测试用于衡量固定并发下的吞吐和延迟。按真实时钟运行三协议混合续期、72 小时测试及服务和 Broker 重启演练请见[长稳与集中重连](soak.md)。

- 默认各版本分别编译服务端和所在提交的压测客户端，共用同一 TLS 代理。通过 `--baseline-v2` 将两边固定为严格 v2，需双方驱动均支持紧凑编码。每轮 JSON 的 `wire` 标出实际选项。
- 复现 #93 时改用基线 `b40f4c9` 并去掉 `--baseline-v2`，此时默认基线严格 v1、候选严格 v2。只使用严格 v1 的对照可改用 `--candidate-v1`。这两个版本开关不能同时使用。
- 单独诊断两版等待时间时，另设输出路径并添加 `--timing-both`，双方服务端均需支持接入计时。仅诊断候选版时使用 `--timing`。每满 1,000 个加密请求输出一个窗口。以 1,200 台、3 轮持续心跳为例，前 2,400 个请求用于注册激活及首次心跳，第 4 至第 6 个窗口完整落在持续心跳内。结果中的 `timing` 仅含服务端[分段统计](../../docs/access-timing.md)的数值字段。正式对照关闭统计。
- 复现早期兼容接入基线时，显式设置 `--legacy-before --candidate-v1` 并将基线换为 `2a7cff3`。此时旧服务可能监听所有接口，务必放在完全隔离的测试网络。要复现 #84 当时的完整环境，请直接使用 b40f4c9 提交中的原始脚本。

## 准备

使用网络隔离的 Linux 测试机和普通账户。安装 Go 1.26、Python 3.10 以上、OpenSSL、Mosquitto 2.0.21、mosquitto_passwd 和 util-linux（taskset 与 findmnt）。需要能下载 Go 模块或已具备本地依赖缓存。确保可用文件描述符充足，本轮上限为 16384。驱动只连接本机回环地址，请勿在对外开放的主机运行。

在有完整历史的 nexus-core 仓库根目录执行下面的 Bash 命令。默认取当前 HEAD 作为加固版本。若使用独立复跑包，请将 bench_dir 改为解压目录，并按包中 results.json 的 before 和 after 选择提交。以下命令在当前文件系统上创建临时目录，结果输出到该目录。运行前确认目标磁盘空间足够。

```bash
set -eu
bench_dir="$PWD/scripts/security-benchmark"
run_dir=$(mktemp -d "$PWD/../nexus-run-XXXXXXXX")
baseline=7dc78836191c5f73798acc230bbb0ee9fcbcbd4b
candidate=$(git rev-parse HEAD)
git worktree add --detach "$run_dir/before" "$baseline"
git worktree add --detach "$run_dir/after" "$candidate"
python3 "$bench_dir/run.py" --before "$run_dir/before" --after "$run_dir/after" \
  --work-root "$run_dir" --output "$run_dir/results.json" \
  --baseline-v2 --devices 1200 --workers 48 --pairs 4 --steady 5 --mixed 3
python3 "$bench_dir/analyze.py" "$run_dir/results.json" "$run_dir/report.md"
git worktree remove "$run_dir/before"
git worktree remove "$run_dir/after"
printf '%s\n' "$run_dir"
```

默认使用 9 个逻辑 CPU。可按主机实际可用 CPU 修改 `--server-cpu`、`--driver-cpu`、`--proxy-cpu`、`--broker-cpu`，填写 taskset 可识别的核号或范围。各进程在同一台机器上独立运行，改变核数或重叠分配会影响时延，不能与随附的绝对数值直接横比。快速自检可以改用 `--devices 120 --workers 12 --pairs 1 --steady 1 --mixed 1`。设备数须为 60 的倍数。

## 脚本说明

- `run.py` 在临时目录编译服务与负载驱动。所有账号、证书、密码、授权、设备与数据库均为当次生成。每个版本每轮分别启动独立服务、反向代理和专用 MQTT Broker，使用临时端口。临时证书仅由测试子进程信任。所有发证、启用设备认证及续期均在临时数据库中操作。流程结束后清理临时文件和进程。
- `driver.go` 负责 HTTPS、WSS、MQTT TLS 客户端、回环 TLS 代理、并发调度、响应与权益校验、计时和 CPU/RSS 采样。HTTP 注册自动激活。WSS 和 MQTT 交替使用 register 与 activate。设备在注册时分配到三个协议之一，后续同协议心跳复用本设备的会话。监控接口核对各阶段在线数。
- `secure.go` 随各自版本编译，使用对应的安全 SDK。设备启动时在内存中独立生成软件密钥。业务计时包含签名、加密、收发、应答解密及验签。测试不模拟 TPM、远程证明和硬件介质读取延迟。
- `analyze.py` 从每轮结果生成中文表格。每对测试中两个版本各执行一次。下一对互换顺序。版本吞吐、分位时延及资源指标均对各轮取中位数，百分比按两个中位数计算。单列管理端续期成功笔数、每秒完成量和时延分位数，方便辨别混合吞吐上升时的续期变化。在每轮内独立统计错误数并复核 SQLite 激活、绑定、续期及新增时长。
- 驱动对连接准备失败直接退出。业务请求失败时保存本轮计数并在所有轮次结束后返回非零。不要删除报错轮次后宣称完整比较通过。增大设备数或并发时请同时复核席位超时、连接数限制和客户端饱和程度。
