# 独立安全服务（脱离 Sub2API 的纵深防护套件）

三个可独立运行的纯 Go（零第三方依赖）Linux 安全程序 + 宿主机硬防护配置模板。没有 Sub2API 代码依赖、数据库迁移、共享账号或后台管理权限。

- **`responseguard`**：出口侧 LLM 响应安全审查、观察模式（Observe）与分级熔断代理，保护下游 Coding Agent 不被恶意上游投毒 `tool_calls`，同时兼容 Sub2API 调度与会话头。
- **`hostwatch`**：宿主机文件完整性（FIM，单文件异常容错）+ 基线防篡改自检 + Linux `/proc` 进程伪装/临时目录执行监控 + Falco 告警聚合。
- **`canaryprobe`**：独立上游蜜罐巡检程序，退出前可靠冲刷全部告警队列，识别 `response.failed`/空响应并支持按需自动隔离。
- **`deploy/`**：业务范围化的 `nftables` 出站 UDP（QUIC）限制、排除健康检查的 Falco 规则、兼容原 `docker-compose.yml` 与 `docker-entrypoint.sh` 的容器加固覆盖文件，以及 `systemd` 沙箱单元。

## 构建与测试

```bash
cd services/security && go vet ./... && go test -race -cover ./...
bash services/security/build.sh /tmp/security-bin
```

---

## 推荐灰度上线步骤（先观察、再拦截、最后按需自动隔离）

1. **阶段 1（观察模式，默认配置）**：`-mode heuristic -action observe -auto-isolate none`（可选加 `-observe-fail-open` 进一步避免解析异常中断测试流量，同时上报 `inspection_incomplete`）
   - 不拦截任何请求、不隔离任何渠道，只发 `*_observed` 告警并落盘最小化元数据取证，用来统计真实 Codex / Claude Code 业务的误报率。
2. **阶段 2（单次请求拦截，关闭自动渠道隔离）**：`-mode heuristic -action block-high -auto-isolate none -block-status 400`
   - `suspicious`（如独立修改 cron/systemd）：只记录预警，不阻断。
   - `high`（下载执行、进程伪装、反弹 shell、编码管道执行、凭据外传）：**仅拦截单次响应**，返回 `400` + 专属安全错误码 `gateway_security_policy`（Sub2API 原样回传 `400` 给客户端，既不换号也不触发客户端 502 重试）。
3. **阶段 3（确认 IOC 审核通过后再开自动隔离）**：`-action block-high -auto-isolate confirmed -trip-hits 2 -trip-distinct=true`
   - 仅当 `-rules` 中已核实的木马专属 IOC 在时间窗内命中 2 个**不同**特征时才自动写入 `CHANNEL.isolated`；严禁把 `/sbin/init` 等通用系统路径写入 `-rules`。

---

## 1. Responseguard

```sh
responseguard \
  -channel pool-a \
  -listen 127.0.0.1:9701 \
  -upstream https://provider.example \
  -mode heuristic \
  -action observe \
  -auto-isolate none \
  -stream-mode tool-buffer \
  -rules /etc/responseguard/confirmed.txt \
  -state /var/lib/responseguard \
  -forensics-dir /var/lib/responseguard/forensics \
  -trip-hits 2 \
  -trip-distinct=true \
  -block-status 400 \
  -concurrency 32 \
  -max-memory-mb 128
```

### Sub2API 业务兼容性说明

- **支持路径**：
  - `POST /v1/responses`、`POST /v1/responses/compact`（Codex 上下文压缩）
  - `POST /v1/chat/completions`
  - `POST /v1/messages`、`POST /v1/messages/count_tokens`
  - `POST /v1(beta)?/models/<id>:(generateContent|streamGenerateContent)`
  - `GET /v1/models`、`GET /v1/models/<id>`、`GET /v1beta/models`（只读 JSON 透传）
- **错误语义与上游错误正文兼容**：
  - 安全拦截默认返回 **`400`**（`error.type="guard_policy_error"`、`error.code="gateway_security_policy"`，且正文不含 `model_not_found`/`tools`/`tool_use`/`thinking`/`signature`/`beta`），Sub2API OpenAI/Anthropic/Gemini 网关均不触发换号且客户端直接收到 `400` 不触发 502 自动重试；渠道已确认隔离时返回 `503` 让 Sub2API 绕开毒渠道。
  - 上游返回的 4xx/5xx 合法 JSON 错误正文（≤ 64 KiB，如 `context_length_exceeded`）会原样透传，保证客户端自动上下文压缩与错误恢复不被破坏；非 JSON/HTML 错误体才替换为安全通用 JSON。
- **会话与额度头透传**：透传 `Session_id`、`Conversation_id`、`X-Claude-Code-Session-Id`、`X-Codex-*`、`Anthropic-*`、`X-Ratelimit-*`、`Anthropic-Ratelimit-*`、`Retry-After` 等请求/响应头，不破坏会话亲和与配额跟踪。
- **WebSocket 说明**：安全网关拒绝 `Upgrade: websocket`（防绕过响应审查）；接入 Codex 时在 Sub2API 配置 `GATEWAY_OPENAI_WS_FORCE_HTTP=true` 使其走 HTTP/SSE。
- **流式与并行工具完整性保护**：`tool-buffer` 与 `buffer-all` 统一校验每个并行工具输出项（Responses `item_id`/`output_index`、Anthropic `block index`、Chat Completions `choice index`）的生命周期，任意单个或并行工具调用异常截断/遇 `response.failed` 时**绝不下发残缺工具片段**；规范化/解码超预算时明确上报 `inspection_incomplete`。
- **进程级内存限制与优雅停机**：`-max-memory-mb`（默认 `128 MiB`）同时控制所有缓冲区的全局预算并设置 Go 进程软上限 `debug.SetMemoryLimit`；收到 `SIGINT`/`SIGTERM` 时先优雅停机并冲刷内存告警队列。
- **最小化隐私取证与自动清理**：`-forensics-dir` 默认**既不保存原始响应正文也不保存命中片段**（只存元数据、规则名、`X-Request-Id` 与 SHA256），需排障时可显式开启 `-forensics-excerpt` / `-forensics-raw`（仍自动脱敏 `Bearer`/`sk-`），并内置 200 文件 / 32 MiB / 7 天自动清理。

### Docker 容器访问独立网关方案

Docker 容器内的 `127.0.0.1` 不是宿主机回环。推荐三种方式之一（严禁监听 `0.0.0.0` 或公网 IP）：
1. **同网络命名空间（推荐）**：将 `responseguard` 以 sidecar 容器运行，并与 `sub2api` 共享 `network_mode: service:sub2api`，保持 `-listen 127.0.0.1:9701`。
2. **专用内部 Docker 网桥 IP**：启动时加 `-allow-private-listen -listen 172.30.0.1:9701`（程序仅放行显式 RFC1918 私网 IP，依然硬拒绝 `0.0.0.0`、`::` 与任何公网 IP）。
3. **本机专用内部 TLS 反向代理**：宿主机 Caddy/Nginx 仅监听 Docker 网桥网关 IP 并做内网 TLS/mTLS 转发到 `127.0.0.1:9701`。

---

## 2. Hostwatch

- **局部容错与分组件健康状态**：单个受监控文件临时不可读/非普通文件时仅上报 `scan_file_failed`，不中断其余文件扫描且不误报 `file_removed`；`heartbeat` 会分别反映 `baseline`、`fim`、`procwatch`、`falco` 状态，全部健康上报 `ok`，任一子系统异常上报 `degraded:<subsystems>`。
- **基线自检**：启动后锁定基线文件哈希，篡改或删除立即报 `baseline_tampered`。
- **Linux `/proc` 扫描（`-procwatch`）**：检测非 PID 1 伪装 `/sbin/init`（含空格填充）、`[kworker]`、`/tmp`/`/dev/shm`/`memfd:` 执行及非系统目录自删二进制，不泄露完整命令行参数。
- **优雅停机与独立心跳周期**：支持 `-heartbeat-interval`（默认 `1m`）与 `-scan-interval`（默认 `30s`），收到 `SIGINT`/`SIGTERM` 时冲刷告警队列后退出。

---

## 3. Canaryprobe

- **退出前可靠冲刷**：`-once` 模式下退出前强制调用 `events.Reporter.Close(flushTimeout)` 等待队列内全部事件（含 3 次重试）发送完成；若存在投毒退出码为 `2`，存在探测失败/空响应/残缺流/告警投递失败退出码为 `1`。
- **结果严格校验**：`response.failed`、`error` 帧、残缺工具调用、未收到终止完成事件的流式响应以及纯空白文本响应一律判为 `error`（绝不判为 `clean`）。
- **独立健康事件**：每轮巡检发 `canary_sweep_ok` / `canary_sweep_degraded` / `canary_sweep_poisoned`，不与 `hostwatch`/`responseguard` 的 1 分钟 `heartbeat` 混用，外部告警端应按 30 分钟巡检周期单独配置离线告警（例如 75 分钟未收到 `canary_sweep_*` 再告警）。
- **默认不自动隔离**：默认 `-auto-isolate=false`（只告警+留证），确认稳定后再显式开启 `-auto-isolate=true`。

---

## 4. 宿主机加固模板（`deploy/`）

- [deploy/docker-compose.hardening.override.yml](deploy/docker-compose.hardening.override.yml)：已去除与原 Compose 重复的 `security_opt`，保留 `docker-entrypoint.sh` 所需的最小权限（`SETUID`/`SETGID`/`CHOWN`/`FOWNER`），通过 `docker compose config` 校验。
- [deploy/falco-sub2api-rules.yaml](deploy/falco-sub2api-rules.yaml)：已排除 Sub2API 合法的 `localhost:/health` `wget` 健康检查与 `docker-entrypoint.sh` 启动脚本，避免 30 秒高频误报。
- [deploy/nftables-egress.conf](deploy/nftables-egress.conf)：默认**仅按业务隔离**（仅限 Sub2API Docker 子网与 `responseguard`/`canaryprobe` 系统用户的出站 UDP），不影响同机运行的其他代理或 VPN 服务。
