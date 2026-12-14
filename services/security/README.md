# 独立安全服务（本地验证版）

两个可单独运行的 Linux 程序。没有 Sub2API 依赖、数据库迁移、共享账号或后台管理权限；仅共用事件格式和发送库。未接入生产。

## 构建

在仓库根目录执行 `bash services/security/build.sh /tmp/security-bin`。要求 Go 1.23+，清理本机 Go 构建缓存，运行测试并交叉编译两个 Linux amd64 文件；ARM 主机设置 ARCH=arm64。输出版本含 UTC 时间和 Git 短 SHA。此脚本不连接 VPS。

## Hostwatch

- 适用于三台主机。仅对核验过的干净系统建立基线。预先准备私有目录 /etc/hostwatch；以能读受监控文件的账号运行 `hostwatch -init`。拒绝覆盖已有基线。基线需另存至主机外可信位置。
- 运行 `hostwatch` 每 30 秒检查文件增删、内容和模式变化，报告恢复事件。默认范围见 cmd/hostwatch/main.go；可用 -paths 覆盖绝对路径列表，初始化与运行时必须一致。新增服务需明确加入路径。审阅合法变更后，用 -baseline 指定新文件重新初始化，再切换监控基线。
- 仅在已独立安装 Falco、配置 JSON 输出到 falco.service 的 journal 后增加 -falco；读取启动后的告警，监控服务活动状态。不是 Falco 安装器。未启用时不具备进程行为检测。轮询可能漏掉短时间内已还原的文件，软链接仅检查指向路径。
- 不登录 Sub2API、不绑定端口、不写业务数据、不自动杀进程。停用不影响业务流量。

## Responseguard

仅供隔离测试渠道。每个上游单独运行一个实例，例如：

```sh
responseguard -channel test-a -listen 127.0.0.1:9701 -upstream https://provider.example -state /var/lib/responseguard
```

- 上游地址仅限固定 HTTPS，不带协议路径 /v1、查询参数或密钥。只传必要认证和协议头，不跟随重定向。使用独立低权限账号和私有可写状态目录。
- 路径为 Sub2API → 对应渠道实例 → 原供应商。先在隔离分组用可自定义 Base URL 的测试账号验证；原地址、分协议地址及代理配置需事先记录。代理进程能读取转发中的密钥，按业务服务同级保护。
- 仅监听回环。Docker 中的 127.0.0.1 不是宿主机。可在同网络命名空间运行或通过受限的内网 TLS 入口接入；保持上游地址校验，禁止公网发布。固定端点、未接入的分协议地址、直接连接或其他回退渠道不受保护。回退测试需确保不会转到未审计账号。
- 支持 POST /v1/responses、/v1/chat/completions、/v1/messages 和 Gemini v1/v1beta generateContent、streamGenerateContent 的 JSON / SSE 结构检查。整条回复缓存后再发，不保留首字延迟。限制为每实例 4 并发、32 MiB 请求、4 MiB 响应、上游 180 秒。拒绝升级连接、未知路径或响应格式、解析失败、超限。上游错误正文替换为通用错误；可能改变客户端重试、降级和计费体验。未适配 WebSocket 和模型探测。
- 默认 strict 拒绝识别到的结构化工具调用，包括正常调用。测试策略时可用 -mode indicators -rules /etc/responseguard/confirmed.txt，仅拦截命中已知特征的工具。规则为不区分大小写的字面量，每行一个 8-512 字节的已核实特征，最多 128 行，# 开头为注释。不要使用普通编程关键词。此模式不识别未知恶意行为，不能保证还原交错分片，不能防止客户端执行纯文本指令。两种模式都不能替代客户端沙箱和人工确认。
- 五分钟内两次响应分别命中不同特征时，只隔离此实例；相同特征重复只拦截单次。首个命中保存在内存，已隔离状态写到状态目录下的 CHANNEL.isolated，重启仍生效。调查后停实例、归档标记并重启。隔离不修改 Sub2API 的账号状态。回退先在管理端恢复测试账号原地址，再停代理。

## 告警

配置 ALERT_WEBHOOK 为独立的 HTTPS JSON 接收端；可设 ALERT_TOKEN 作 Bearer 认证。密钥由服务管理器注入。未配置仅输出本机日志。事件包含 ID、Source、Version、Code、Subject、UTC，不包含对话或实际命令。Subject 可能含被监控路径，应限制日志访问。

接收端按 ID 去重，按 Source 区分主机或渠道（跨主机使用不同渠道名）。建议超过三分钟没有 heartbeat 触发离线报警，channel_isolated、isolation_persist_failed、falco_alert、falco_inactive 和 scan_failed 立即通知。队列上限 128，发送最多三次，非持久队列。异地存储、心跳超时判断及 Telegram / 邮件分发需要另接外部系统。
