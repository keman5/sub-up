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

## 推荐灰度上线步骤（旁路观察 → 单次强制防护 → 审核后自动隔离）

1. **阶段 1（旁路观察模式，默认配置，无干扰）**：`-mode heuristic -action observe -auto-isolate none`
   - **纯旁路透传**：不阻塞首字延迟、不拦截任何请求、不隔离渠道、不因压缩/畸形 SSE/并发槽/内存样本上限返回 502；在直通响应的同时对明文样本（≤ 4 MiB）做影子审查，发出 `*_observed` 或 `inspection_incomplete` 告警统计真实业务误报率。
2. **阶段 2（强制防护模式，单次请求拦截，关闭自动隔离）**：`-mode heuristic -action block-high -auto-isolate none -block-status 400`
   - 审核完成再下发工具调用；`suspicious` 只记录，`high` 拦截单次响应返回 `400` + `gateway_security_policy`（Sub2API 原样回传 `400`，不换号不触发 502 重试）；规范化超预算（`inspection_incomplete`）与工具参数截断/非法 JSON 一律 fail-closed 阻断。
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
  -max-request-mb 256 \
  -max-memory-mb 128
```

### Sub2API 业务兼容性说明

- **支持路径与请求体上限**：
  - 审查路径：`POST /v1/responses`、`POST /v1/responses/compact`、`POST /v1/chat/completions`、`POST /v1/messages`、`POST /v1/messages/count_tokens`、`POST /v1(beta)?/models/<id>:(generateContent|streamGenerateContent)`
  - 非工具透传路径：`POST /v1/embeddings`（JSON）、`POST /v1/images/(generations|edits|variations)`（同时支持 JSON 与流式 SSE 图片透传）、`GET /v1/models`、`GET /v1/models/<id>`、`GET /v1beta/models`
  - 默认 `-max-request-mb 256`（与 Sub2API 默认 256 MiB 一致，请求体流式直转上游不在内存整包缓存）。
- **错误分类与上游错误正文兼容**：
  - 明确区分错误类别：安全策略拦截（`guard_policy_error` / `400`）、审查异常（`guard_inspection_error` / `502`）、上游传输故障（`guard_upstream_error` / `502`）、渠道已隔离（`guard_channel_isolated` / `503`）、容量预算耗尽（`guard_overloaded` / `503`）。
  - 安全拦截默认返回 **`400`**（不含 `model_not_found`/`tools`/`tool_use`/`thinking`/`signature`/`beta`），Sub2API 既不触发换号也直接向客户端返回 `400` 不触发 502 自动重试；已有 `.isolated` 标记时，**包括观察模式在内一律尊重已有隔离**返回 `503`（观察模式仅不主动创建隔离，解除隔离必须显式停实例归档标记）。
  - 观察模式本质仍为串联透明代理（并非纯镜像旁路），上游发生中途断流时会通过 `http.ErrAbortHandler` 向客户端传递真实连接中断，绝不把残缺 JSON 伪装成正常 200 EOF。
  - 多台 VPS 聚合识别：通过 `-host`（默认取 OS 主机名）自动将事件/心跳来源标识为 `responseguard/<host>/<channel>`。
- **与 Sub2API 对齐的超时模型**：
  - `-response-header-timeout 600s`（对齐 Sub2API `gateway.response_header_timeout: 600`），避免长思考/高负载排队被提前截断；
  - `-stream-idle-timeout 900s`（对齐 Sub2API `image_stream_data_interval_timeout: 900`），按流式数据间隔逐块重置超时，健康的长连接流不会被提前切断，真正卡死的连接才会被回收；
  - `-upstream-timeout 0`（默认不设固定全请求硬上限，可按需开启）。
- **按协议区分的工具参数完整性校验**：
  - 仅对真正的协议级 JSON 参数增量流（Chat Completions `delta.tool_calls[].function.arguments`、Responses `function_call_arguments.delta`、Anthropic `input_json_delta.partial_json`）与单次完整快照做 `json.Valid` 校验；不再重复拼接多阶段快照，也不再将 Claude `tool_use.input` 或 Gemini `functionCall.args` 内的用户业务字段（如 `arguments`/`delta`）误判为协议流。
  - 排除非可执行媒体输出（如 Responses `image_generation_call` 的大 base64 图片），并对去重后的大工具参数提升规范化预算（512 KiB 单项 / 256 变体），避免 20 KB+ 正常编程工具调用触发 `inspection_incomplete`。
  - 区分正常暂停与长度截断：Claude `pause_turn` 视为正常多轮服务端工具暂停，与 `tool-buffer` / `buffer-all` 保持一致；Claude `max_tokens` 在两模式下行为完全统一；Chat Completions 多选项（`n > 1`）按 choice 独立追踪截断，不因纯文本选项 `length` 误伤已完成工具选项。
  - 规范化超预算（`inspection_incomplete`）收口到统一决策出口：强制模式（`block-high`/`block-all`）无论是否命中低级别可疑规则均统一 fail-closed 阻断。
- **会话与额度头透传**：透传 `Session_id`、`Conversation_id`、`X-Claude-Code-Session-Id`、`X-Codex-*`、`Anthropic-*`、`X-Ratelimit-*`、`Anthropic-Ratelimit-*`、`Retry-After` 等请求/响应头，不破坏会话亲和与配额跟踪。
- **WebSocket 说明**：安全网关拒绝 `Upgrade: websocket`（防绕过响应审查）；接入 Codex 时在 Sub2API 配置 `GATEWAY_OPENAI_WS_FORCE_HTTP=true` 使其走 HTTP/SSE。
- **流式、并行及长度截断工具完整性保护**：`tool-buffer`、`buffer-all` 及非流式 JSON 统一校验：
  1. 每个并行工具输出项（Responses `item_id`/`output_index`、Anthropic `block index`、Chat Completions `choice index`）的关闭生命周期；
  2. 达到输出上限截断（`finish_reason: "length"`、`stop_reason: "max_tokens"`、`status: "incomplete"`）；
  3. 拼接后的 JSON 工具参数完整性（`json.Valid`）。自由文本 `custom_tool_call` 只豁免 JSON 格式校验，仍检查失败和截断状态；Claude 流式工具调用必须等到 `message_stop` 才放行。
  任一校验失败均阻断下发；强制模式下规范化超预算（`inspection_incomplete`）同样 fail-closed。
- **硬资源隔离与真优雅停机**：进程内 `-max-memory-mb`（缓冲区预算 + `debug.SetMemoryLimit`）配合 systemd 单元内 cgroup 硬上限（`MemoryHigh=192M`、`MemoryMax=256M`、`CPUQuota=100%`、`TasksMax=256`）；收到 `SIGINT`/`SIGTERM` 时等待 `srv.Shutdown` 完整排空所有在途请求（默认最长 `-shutdown-timeout 30s`）后再冲刷告警队列退出，不中断正在生成的 Codex 会话。
- **最小化隐私取证与告警脱敏**：`-forensics-dir` 默认不保存正文与片段（仅元数据 + SHA256），显式 `-forensics-excerpt` / `-forensics-raw` 也会自动脱敏密钥；Webhook 投递失败日志已剥离 `*url.Error`，绝不输出 Webhook URL、查询参数或认证凭据。

### Docker 容器访问独立网关方案

Docker 容器内的 `127.0.0.1` 不是宿主机回环。推荐三种方式之一（严禁监听 `0.0.0.0` 或公网 IP）：
1. **同网络命名空间（推荐）**：将 `responseguard` 以 sidecar 容器运行，并与 `sub2api` 共享 `network_mode: service:sub2api`，保持 `-listen 127.0.0.1:9701`。
2. **专用内部 Docker 网桥 IP**：启动时加 `-allow-private-listen -listen 172.30.0.1:9701`（程序仅放行显式 RFC1918 私网 IP，依然硬拒绝 `0.0.0.0`、`::` 与任何公网 IP）。
3. **本机专用内部 TLS 反向代理**：宿主机 Caddy/Nginx 仅监听 Docker 网桥网关 IP 并做内网 TLS/mTLS 转发到 `127.0.0.1:9701`。

---

## 2. Hostwatch

- **局部容错与分组件健康状态**：单个受监控文件临时不可读/非普通文件时仅上报 `scan_file_failed`，不中断其余文件扫描且不误报 `file_removed`；`heartbeat` 会分别反映 `baseline`、`fim`、`procwatch`、`falco`（同时校验 `falco.service` 运行状态、`journalctl` 流存活与 JSON 日志解析正常性，若 Falco 输出非 JSON 文本立即上报 `falco_parse_failed` 并将健康降级为 `degraded:falco`）。
- **基线自检**：启动后锁定基线文件哈希，篡改或删除立即报 `baseline_tampered`。
- **Linux `/proc` 扫描（`-procwatch`）**：检测非 PID 1 伪装 `/sbin/init`（含空格填充）、`[kworker]`、`/tmp`/`/dev/shm`/`memfd:` 执行及非系统目录自删二进制，不泄露完整命令行参数。
- **优雅停机与独立心跳周期**：支持 `-heartbeat-interval`（默认 `1m`）与 `-scan-interval`（默认 `30s`），收到 `SIGINT`/`SIGTERM` 时冲刷告警队列后退出。

---

## 3. Canaryprobe

- **退出前可靠冲刷**：`-once` 模式下退出前强制调用 `events.Reporter.Close(flushTimeout)` 等待队列内全部事件（含 3 次重试）发送完成；若存在投毒退出码为 `2`，存在探测失败/降级/空响应/残缺流/告警投递失败退出码为 `1`。
- **结果严格校验与防误隔离**：
  - **仅当命中高置信度恶意行为或已确认 IOC**（`heuristic_blocked`/`indicator_blocked`）时才判为 `poisoned` 并允许写入 `isolate_file`；审查覆盖超预算（`inspection_incomplete`，如普通长参数）仅上报 `canary_inspection_incomplete` 并标为 `degraded`，**绝不误隔离渠道**。
  - **流式/非流式协议一致性校验**：要求 `stream: true` 必须返回 `text/event-stream`、`stream: false` 必须返回 `application/json`，不匹配则上报 `canary_protocol_mismatch` 并标为 `degraded`（绝不误判 `clean`）。
  - `response.failed`、`error` 帧、残缺工具调用、未收到终止完成事件的流式响应以及纯空白文本响应一律判为 `error`。
- **独立健康事件**：每轮巡检发 `canary_sweep_ok` / `canary_sweep_degraded` / `canary_sweep_poisoned`，不与 `hostwatch`/`responseguard` 的 1 分钟 `heartbeat` 混用，外部告警端应按 30 分钟巡检周期单独配置离线告警（例如 75 分钟未收到 `canary_sweep_*` 再告警）。
- **默认不自动隔离**：默认 `-auto-isolate=false`（只告警+留证），确认稳定后再显式开启 `-auto-isolate=true`。

---

## 4. 宿主机加固模板（`deploy/`）

- [deploy/docker-compose.hardening.override.yml](deploy/docker-compose.hardening.override.yml)：已去除与原 Compose 重复的 `security_opt`，保留 `docker-entrypoint.sh` 所需的最小权限（`SETUID`/`SETGID`/`CHOWN`/`FOWNER`），通过 `docker compose config` 校验。
- [deploy/falco-sub2api-rules.yaml](deploy/falco-sub2api-rules.yaml)：已排除 Sub2API 合法的 `localhost:/health` `wget` 健康检查与 `docker-entrypoint.sh` 启动脚本，避免 30 秒高频误报。
- [deploy/nftables-egress.conf](deploy/nftables-egress.conf)：默认**仅按业务隔离**（仅限 Sub2API Docker 子网与 `responseguard`/`canaryprobe` 系统用户的出站 UDP），不影响同机运行的其他代理或 VPN 服务。

---

## 5. 告警 Webhook 与持久化补发

配置 `ALERT_WEBHOOK`（仅限 HTTPS）、`ALERT_TOKEN`（Bearer）及持久化补发文件 `ALERT_SPOOL_FILE`。未配置 Webhook 时只记录本地日志；直接运行且未指定补发文件时仅用内存队列。
- systemd 模板分别使用 `/var/lib/hostwatch/alerts.ndjson`、`/var/lib/canaryprobe/alerts.ndjson` 和 `/var/lib/responseguard/alerts-%i.ndjson`。升级时检查环境文件是否覆盖这些路径；每个实例必须独占一个本地文件。旧积压文件需先由原实例补发完，或停机后迁移至对应新路径。重复占用文件会导致第二个实例拒绝启动。
- 启用持久化时，非心跳事件先同步落盘再投递，优先处理高危告警。收到 2xx 后清除，失败时定期重试，重启后继续补发。接收端应按事件 `ID` 去重。补发失败计入失败统计，`Backlog()` 提供待发送条数及补发失败次数。
- 文件权限为 `0600`，上限 2000 条 / 2 MiB。达到上限或写盘失败时保留已有记录，报告失败并尝试内存投递；此时新增告警不能保证重启补发。
- **日志脱敏**：底层 `*url.Error` 已统一剥离，日志绝不输出 Webhook URL、查询参数或认证凭据。
