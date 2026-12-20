"""Regenerate the Chinese summary from per-run data. Never silently exclude failures."""
import argparse
import json
from pathlib import Path
from statistics import median

PHASES = {"enrollment": "注册与首次激活", "first": "首次心跳", "steady": "持续心跳", "mixed": "心跳与续期混合"}
PROTOCOLS = {"https": "HTTPS", "wss": "WSS", "mqtts": "MQTT TLS"}


def parse(path):
    report = json.loads(path.read_text())
    a = report["params"]
    sides = {"before": [], "after": []}
    for r in report["runs"]:
        sides[r["label"]].append(r)
    if any(sorted(r["pair"] for r in rs) != list(range(1, a["pairs"]+1)) for rs in sides.values()):
        raise SystemExit("Incomplete paired measurements")
    return report, sides


def num(x):
    if x is None:
        return "—"
    return f"{x:,.2f}"


def relative(before, after):
    if not before or after is None:
        return "—"
    return f"{(after/before-1)*100:+.1f}%"


def table(lines, headers, rows):
    lines.append("| " + " | ".join(headers) + " |")
    lines.append("| " + " | ".join(["---"]*len(headers)) + " |")
    lines.extend("| " + " | ".join(map(str, row)) + " |" for row in rows)
    lines.append("")


def generate(path):
    report, sides = parse(path)
    a = report["params"]
    h = report["host"]
    n = a["devices"]
    total = n*(2+a["steady"]+a["mixed"]) + a["mixed"]*n//20
    records = {}
    for label, rs in sides.items():
        records[label] = {}
        for r in rs:
            for p in r["phases"]:
                records[label].setdefault(p["name"], []).append(p)

    def get(name, fn):
        def side_median(label):
            values = [fn(p) for p in records[label][name]]
            return median(values) if all(v is not None for v in values) else None
        return side_median("before"), side_median("after")

    def med(name, metric):
        return get(name, lambda p: p.get(metric))

    def fmt(values):
        return f"{num(values[0])} → {num(values[1])}"

    baseline = "兼容接入" if a.get("legacy_before", True) else "严格认证 v1"
    if a.get("baseline_v2"):
        baseline = "严格认证 v2"
    candidate = "严格认证 v1" if a.get("candidate_v1", True) else "严格认证 v2"
    lines = ["# Nexus Core 多协议混合压测", "",
             f"基线 [{report['before'][:7]}](https://github.com/Yui100901/nexus-core/commit/{report['before']})，"
             f"候选版 [{report['after'][:7]}](https://github.com/Yui100901/nexus-core/commit/{report['after']})。"
             f"两个版本均使用 TLS 1.3。基线使用{baseline}，候选版使用{candidate}。测量服务、SDK 和 SQLite 的整体变化。", ""]
    if a.get("timing_both") or a.get("timing"):
        scope = "双方" if a.get("timing_both") else "候选版"
        lines.extend([f"**单独诊断轮次**　{scope}已开启接入计时，不与正式对照合并。", ""])
    passed = all(r["valid"] for r in report["runs"])
    if not passed:
        lines.extend(["**存在请求失败或状态不一致。** 请先检查原始数据的 errors 和 database 字段。延迟统计只含成功请求。", ""])
    lines.extend([f"每版 {a['pairs']} 轮，每轮 {n:,} 台，HTTPS、WSS、MQTT TLS 各 {n//3:,} 台，共用 {a['workers']} 个客户端并发任务。每版共计 {a['pairs']*total:,} 次业务操作。", "",
                  "## 业务吞吐与延迟", "",
                  "箭头左侧为基线，右侧为候选版。吞吐为每秒成功业务操作数。延迟单位为毫秒。先按单轮求分位数，再按版本取各轮中位数。", ""])
    rows = []
    for phase, description in PHASES.items():
        throughput = med(phase, "successful_ops_s")
        rows.append([description, fmt(throughput), relative(*throughput), *[fmt(med(phase, f"p{p}_ms")) for p in [50, 95, 99]]])
    table(lines, ["场景", "操作/秒", "吞吐变化", "P50", "P95", "P99"], rows)
    lines.extend(["## 正确性与可重复性", "", "每轮重新建立数据库、应用和独立授权。在线席位来自管理 API，激活数量、绑定数量、续期订单及累计时长由 SQLite 单独复核。", ""])
    rows = []
    for r in report["runs"]:
        ps = {p["name"]: p for p in r["phases"]}
        db = r["database"]
        attempts = sum(ps[name]["attempts"] for name in PHASES)
        fail = sum(ps[name]["attempts"]-ps[name]["success"] for name in PHASES)
        version = "基线" if r["label"] == "before" else "候选"
        rows.append([f"{r['pair']} {version}", f"{fail}/{attempts} ({fail*100/attempts:.3f}%)", f"{db['activated']}/{db['bound']}",
                     " → ".join(str(ps[name]["seats"]) for name in PHASES),
                     f"{db['renewals']}/{db['added_hours']}", num(ps["enrollment"]["successful_ops_s"]),
                     num(ps["steady"]["successful_ops_s"]), num(ps["mixed"]["successful_ops_s"]),
                     "通过" if r["valid"] else "未通过"])
    table(lines, ["次序", "失败/请求", "激活/绑定", "四阶段在线数", "续期单/新增小时", "注册激活/秒", "持续心跳/秒", "混合操作/秒", "核对"], rows)
    lines.extend(["## 混合阶段的管理端续期", "",
                  "完成速率为该轮成功续期笔数除以整段混合用时。P50、P95、P99 仅统计成功续期，单位为毫秒。", ""])
    def renew_rate(p):
        return p["detail"]["renew"]["success"] / p["seconds"]
    rows = []
    for r in report["runs"]:
        mixed = next(p for p in r["phases"] if p["name"] == "mixed")
        renew = mixed["detail"]["renew"]
        version = "基线" if r["label"] == "before" else "候选"
        rows.append([f"{r['pair']} {version}", f"{renew['success']}/{renew['attempts']}",
                     num(renew_rate(mixed)), *[num(renew.get(f"p{q}_ms")) for q in (50, 95, 99)]])
    rows.append(["中位数对比", "—", fmt(get("mixed", renew_rate)),
                 *[fmt(get("mixed", lambda p: p["detail"]["renew"].get(f"p{q}_ms"))) for q in (50, 95, 99)]])
    table(lines, ["次序", "成功/请求", "续期笔数/秒", "P50", "P95", "P99"], rows)
    lines.extend(["## 按协议查看", "", "以下是混合负载中各协议完成一次请求的耗时，包含客户端封装、传输、服务端处理和客户端核验。报文大小只统计每次收发的业务正文和 HTTP Bearer 凭据，单位为字节，不含网络层或协议层开销。", ""])
    rows = []
    for phase in ["enrollment","first","steady","mixed"]:
        metrics = (list(PROTOCOLS.items()) if phase != "mixed" else [("heartbeat","心跳"),("renew","续期")])
        for code, desc in metrics:
            def metric(field):
                return get(phase, lambda p: p["detail"][code].get(field))
            rows.append([PHASES[phase], desc, *[fmt(metric(f"p{p}_ms")) for p in [50,95,99]], fmt(metric("avg_body_bytes"))])
    table(lines, ["场景", "协议或操作", "P50", "P95", "P99", "平均字节"], rows)
    lines.extend(["## 资源开销", "",
                  "CPU 使用率以 100% 代表占满一个逻辑核心。每千次 CPU 为服务或驱动在该阶段累计消耗的 CPU 秒乘以 1000 再除以成功次数。RSS 为各阶段每 20 毫秒采样的服务端驻留内存峰值，单位 MiB。Broker 和 TLS 代理进程均独立，不计入服务端和客户端 CPU。", ""])
    rows = []
    for phase, desc in PHASES.items():
        rows.append([desc, fmt(get(phase, lambda p:p["server_cpu_ms"]/10/p["seconds"])),
                     fmt(get(phase,lambda p:p["server_cpu_ms"]/p["success"] if p["success"] else None)),
                     fmt(get(phase,lambda p:p["client_cpu_ms"]/p["success"] if p["success"] else None)),
                     fmt(get(phase,lambda p:p["server_peak_rss_kib"]/1024))])
    table(lines, ["场景","服务端 CPU %","服务端 CPU 秒/千次","客户端 CPU 秒/千次","服务端 RSS 峰值"], rows)
    lines.extend(["## 条件和边界","",
        f"- {h['os']} {h['machine']}，{h['model']}，{h['go']}，{h['broker']}。服务端使用逻辑 CPU {a['server_cpu']}，驱动 {a['driver_cpu']}，代理 {a['proxy_cpu']}，Broker {a['broker_cpu']}。进程固定核范围，云端其他负载仍可能影响时延。",
        f"- 单机 SQLite，文件系统类型标识 {h['file_system']}，WAL、FULL、单连接，内存席位。接入队列并发 4，排队上限 1024。管理端远控关闭。每台设备拥有一张独立 License，最多绑定一台且允许一个席位。",
        "- 两端用 License Key 注册，以短期会话心跳。严格模式每台设备使用独立 P-256 软件密钥、签名和加密收发。HTTPS 和 WSS 通过同机 TLS 代理，MQTT 通过启用 ACL 的 TLS Broker，QoS 1，禁用 retain。端上硬件签名耗时、真实广域网和证书供应链不在测量范围内。",
        f"- 相邻两轮版本顺序交替。预发证、生成设备密钥、预热 HTTPS 连接、建立长连接及订阅均在业务计时前完成。注册阶段 HTTPS 自动激活，WSS 与 MQTT 各有一半使用显式 activate。每台设备随后发首跳，连续心跳 {a['steady']} 轮，再进行 {a['mixed']} 轮心跳混合续期，每 20 个心跳附加一次 HTTPS 管理端续期。",
        "- 采用闭环并发，每波设备均完成后进入下一波，不按生产环境的 60 秒节拍等待。没有客户端业务重试。P50/P95/P99 使用成功请求近邻秩统计。总耗时包括每波调度及末尾排空。CPU 从 Linux 进程统计读取，短阶段受采样粒度影响。",
        "- 本试验测量指定负载下的吞吐与正确性。没有逐级加压到饱和或进行长时间稳定性试验，不能据此推算最大在线设备数。", ""])
    return "\n".join(lines)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    parser.add_argument("output", type=Path)
    a = parser.parse_args()
    a.output.write_text(generate(a.source))
