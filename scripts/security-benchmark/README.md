# Nexus Core 三协议加固前后对照

在独立测试实例对比 2a7cff3 与当前安全版。两版均使用 TLS 1.3，安全版还会启用应用级加密签名和设备证书校验。脚本生成 results.json 和 report.md，不使用实际的账号、凭据或业务数据库。

## 准备

使用网络隔离的 Linux 测试机和普通账户。安装 Go 1.26、Python 3.10 以上、OpenSSL、Mosquitto 2.0.21、mosquitto_passwd 和 util-linux（taskset 与 findmnt）。需要能下载 Go 模块或已具备本地依赖缓存。确保可用文件描述符充足，本轮上限为 16384。驱动只连接本机回环地址，基线服务本身仍会监听所有接口，请勿在对外开放的主机运行。

在有完整历史的 nexus-core 仓库根目录执行下面的 Bash 命令。默认取当前 HEAD 作为加固版本。若使用独立复跑包，请将 bench_dir 改为解压目录，并按包中 results.json 的 before 和 after 选择提交。以下命令在当前文件系统上创建临时目录，结果输出到该目录。运行前确认目标磁盘空间足够。

```bash
set -eu
bench_dir="$PWD/scripts/security-benchmark"
run_dir=$(mktemp -d "$PWD/../nexus-run-XXXXXXXX")
baseline=2a7cff39155fa0a368497c8e3a80d309cff08dcf
candidate=$(git rev-parse HEAD)
git worktree add --detach "$run_dir/before" "$baseline"
git worktree add --detach "$run_dir/after" "$candidate"
python3 "$bench_dir/run.py" --before "$run_dir/before" --after "$run_dir/after" \
  --work-root "$run_dir" --output "$run_dir/results.json" \
  --devices 1200 --workers 48 --pairs 4 --steady 5 --mixed 3
python3 "$bench_dir/analyze.py" "$run_dir/results.json" "$run_dir/report.md"
git worktree remove "$run_dir/before"
git worktree remove "$run_dir/after"
printf '%s\n' "$run_dir"
```

默认使用 9 个逻辑 CPU。可按主机实际可用 CPU 修改 `--server-cpu`、`--driver-cpu`、`--proxy-cpu`、`--broker-cpu`，填写 taskset 可识别的核号或范围。各进程在同一台机器上独立运行，改变核数或重叠分配会影响时延，不能与随附的绝对数值直接横比。快速自检可以改用 `--devices 120 --workers 12 --pairs 1 --steady 1 --mixed 1`。设备数须为 60 的倍数。

## 脚本说明

- `run.py` 在临时目录编译服务与负载驱动。所有账号、证书、密码、授权、设备与数据库均为当次生成。每个版本每轮分别启动独立服务、反向代理和专用 MQTT Broker，使用临时端口。临时证书仅由测试子进程信任。所有发证、切换产品安全模式及续期均在临时数据库中操作。流程结束后清理临时文件和进程。
- `driver.go` 负责 HTTPS、WSS、MQTT TLS 客户端、回环 TLS 代理、并发调度、响应与权益校验、计时和 CPU/RSS 采样。HTTP 注册自动激活。WSS 和 MQTT 交替使用 register 与 activate。设备在注册时分配到三个协议之一，后续同协议心跳复用本设备的会话。监控接口核对各阶段在线数。
- `secure.go` 对加固版调用该提交的安全 SDK。设备启动时在内存中独立生成软件密钥。业务计时包含签名、加密、收发、应答解密及验签。测试不模拟 TPM、远程证明和硬件介质读取延迟。
- `analyze.py` 从每轮结果生成中文表格。每对测试中两个版本各执行一次。下一对互换顺序。版本吞吐、分位时延及资源指标均对各轮取中位数，百分比按两个中位数计算。在每轮内独立统计错误数并复核 SQLite 激活、绑定、续期及新增时长。
- 驱动对连接准备失败直接退出。业务请求失败时保存本轮计数并在所有轮次结束后返回非零。不要删除报错轮次后宣称完整比较通过。增大设备数或并发时请同时复核席位超时、连接数限制和客户端饱和程度。
