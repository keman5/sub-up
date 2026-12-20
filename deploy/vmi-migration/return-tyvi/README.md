# tmi → tyvi 回迁（2026-12-02，北京时间）

生产业务运行在 `tyvi`（38.247.128.121）。3 套 Sub2API、2 个同步服务、LobeHub、GiftDock、Caddy 和原有的 tyvi 3x-ui 均运行；无旧机向 tmi 的转发。tmi 的业务、3x-ui、WARP、Docker 服务和 Docker socket 已停止并禁用，SSH socket 仍开启以便管理。遵照用户要求，保留 tyvi 的 3x-ui 数据；tmi 的 3x-ui 数据、程序、服务配置和自定义文件已另行备份至 tyvi 的 `/opt/tmi-xui-backup-20261202/`，两个归档均经过 SHA-256 校验，源数据库通过 SQLite 完整性检查。tmi 原盘尚未删除。

Sub2API、LobeHub、GiftDock 的数据从 tmi 停写后同步，启动业务前数据库统计与源一致。tyvi 替换前的数据保存在 `/opt/tmi-return-old-tyvi-20261201-r2/`；tmi 的原始数据也尚在。同步中临时受限 SSH 密钥已撤销。回迁脚本为一次性工具，生产系统正在运行，**不要重新执行 `build.sh cutover` 或历史迁移脚本**。

Cloudflare 中 api.3dbooks.top、giftdock.date、origin.giftdock.date、shop.giftdock.date、giftdock.rayshop.bid 改为 tyvi；核查时 a2t、api、ap1、lobe.upit.top 已指向 tyvi，3x-ui.upit.top 保留原有指向。tmi.upit.top 的 A 记录已删除。公网 9 项 HTTP 检查在 tyvi 与 51tokens 两处通过；3x-ui 面板和 4 个普通/Clash 订阅通过。没有执行真实支付、发信、模型调用、长时间稳定性或重启测试。

第一次切换遇到旧转发占用 19001，已回退后调整顺序并重新执行。Docker 曾遗留 RustFS 的空网络配置，已恢复 `lobehub_default` 网络并验证对象存储健康。目标机各容器自动重启和原生业务开机启动已启用。
