> **状态更新（2026-12-02，北京时间）**：业务已从 vmi/tmi 迁回 tyvi。以下“当前线上状态”为迁回前记录，不能据此操作。最新状态与验收见 [return-tyvi/README.md](return-tyvi/README.md)。

# tyvi → vmi 迁移

## 当前线上状态（2026-12-01）

Cloudflare DNS 已通过本机 Microsoft Edge 完成切换。按用户后续要求，`3x-ui.upit.top` 保留旧 IP **`38.247.128.121`**（已在 Edge 核对，保持代理和自动 TTL），新机独立使用 **`tmi.upit.top` → `77.216.157.56`**。其余 8 条现有 A 记录使用新 IP：`ap1.upit.top`、`api.upit.top`、`lobe.upit.top`、`api.3dbooks.top`、`giftdock.date`、`origin.giftdock.date`、`shop.giftdock.date`、`giftdock.rayshop.bid`；代理状态和 TTL 保留。`a2t.upit.top`、`tmi.upit.top` 原本已使用新 IP。变更与旧机例外回执见 `dns-cutover/dns-changes.json`。

从 vmi 与 51tokens 两个位置检查 11 个公网 HTTPS 入口，共 22 项全部通过，公开证书校验正常；GiftDock 主域名与旧别名都跳转到 `https://shop.giftdock.date/`。旧 3x-ui 已恢复旧机本地面板，不再跳转 tmi；`origin.giftdock.date` 的 403 是既有访问保护。新机 4 个客户端的普通及 Clash 订阅、5 条节点链接已复核通过。验证回执见 `dns-cutover/public-verification.json`、`dns-cutover/subscription-verification.json`。

准备脚本 `bash deploy/vmi-migration/dns-cutover/build.sh` 验证新机 12 个源站 Host 入口，已将旧 3x-ui 排除；其中 `api.51tokens.upit.top`、`ap1.51tokens.upit.top` 在 Cloudflare 中没有 DNS 记录，本次未新建这两个历史别名。`panel.upit.top` 对应的 CloudPanel 已卸载，其遗留 DNS 记录未移动；Cloudflare Pages 前端及仍在 51tokens 的独立服务也未移动。源站 IPv6 `2a02:c207:2380:2347::1` 已验证可访问，但本次变更只修改现有 A 记录。复查公网入口使用 `bash deploy/vmi-migration/dns-cutover/build.sh verify`，不修改 DNS。

业务由 `vmi` 承载，正常业务域名通过 Cloudflare 直接回源新机。`tyvi` 保留 Caddy、其余业务入口的受限 SSH 转发，以及独立的原生 3x-ui/Xray；旧机 2096/15045/31982/31983 四个端口已从转发中移除，改由旧机自己的面板和节点监听。两台 x-ui 均已自启；旧机其余业务服务仍停止，避免重复写入。

旧机恢复脚本为 `bash deploy/vmi-migration/old-xui/build.sh`，已执行，不能直接重复运行。它保留旧客户端标识、关联、配额和统计，只修正旧面板/订阅域名及本机分享地址，并补齐旧 Caddy 的普通、JSON、Clash 订阅路由；旧机原有隐藏节点策略保留，JSON 订阅原开关不变。旧机 3 个公开订阅的普通和 Clash 内容已通过公网 HTTPS 验证，均包含 `38.247.128.121`；只关联隐藏节点的 1 个订阅继续 404。回执见 `old-xui/verification.json`、`old-xui/public-verification.json`；只读复查使用 `bash deploy/vmi-migration/old-xui/build.sh verify`。旧机私密恢复备份位于 `/opt/tyvi-xui-restore-20261201`。两台面板从此各自维护自己的客户端数据，没有配置双向同步。

面板为 **https://tmi.upit.top/**，普通/Clash/JSON 订阅配置均使用 HTTPS。节点使用新 IP `77.216.157.56`，客户端标识、密码及配额保留。迁移后按用户反馈，将仅关联客户端 5 的 REALITY 入站 31983 从“排除在订阅之外”改为加入订阅，修复其订阅 404；当前 4 个客户端的普通和 Clash 订阅均已从公网 HTTPS 验证，新客户端链接也已从本机以 Stash 请求验证为 HTTP 200。JSON 功能仍关闭。Cloudflare 提供公网有效证书，源站使用 Caddy 内部证书，与当前区域的 Full TLS 策略配合；直接访问源站并不提供受公共 CA 信任的证书。

最终冷同步时间为北京时间 **2026-12-01 01:11:45**。激活目录为两台机器的 `/opt/vmi-activation-20261201-r3`，数据库启动前计数完全一致。激活回执见 `activate/activation.json`，公网订阅验收见 `xui-domain/verification-live.json`。临时传输密钥已撤销，回退计时器已停止。永久转发密钥只接受旧机 IP，并限制可访问的新机端口。

一次性切换通过 `ACTIVATION_TAG=20261201-r3 bash deploy/vmi-migration/activate/build.sh` 执行，**已完成，不可重复运行或恢复旧机数据覆盖新机**。在线域名配置和验收使用 `bash deploy/vmi-migration/xui-domain/build.sh live`，不停止服务、不还原数据库。测速使用 `bash deploy/vmi-migration/benchmark/build.sh`，补充物理网卡直连代理测试使用 `BENCHMARK_MODE=proxies bash deploy/vmi-migration/benchmark/build.sh`。测试只下载官方预编译客户端，不在 VPS 构建，不更改本机代理设置。

后续发布务必显式指定新机 `vmi`；其他历史部署脚本的默认 SSH 目标没有批量修改。未执行真实支付、邮件发送或模型调用。

通过 `bash deploy/vmi-migration/network/build.sh` 将新机拥塞控制补齐为旧机相同的 BBR，并持久化内核模块加载和 `fq` 默认调度配置。只重启了 3x-ui，使新接入连接使用 BBR。实测和方法见 `benchmark/README.md`，最终机器可读结果为 `benchmark/results.json`。

## 历史准备记录（以下停止状态仅为切换前）

2026-12-01 已完成快照迁移和隔离验收。源为 SSH `tyvi`（38.247.128.121:7035），目标为 SSH `vmi`（77.216.157.56:22）。未改 Cloudflare DNS，旧机仍在线；目标业务服务全部停止且容器自动重启关闭，防止重复处理订单、刷新 OAuth、发信或运行同步。

快照时间为北京时间 **2026-12-01 00:00:06**。两台机器的私密快照目录均为 `/opt/vmi-migration-20261130-tyvi-vmi/`；包含文件校验、原镜像、容器/网络/卷配置、数据库计数及业务文件。旧机约 124 秒停写后恢复。历史大型回滚目录保留在旧机，不复制未运行的旧版本；GiftDock 使用当前发布版本。

已覆盖三套 Sub2API（main/a1/3dbooks）、两个同步消费者、LobeHub/PostgreSQL/Redis/RustFS/Gateway、GiftDock 前后端及数据、Caddy、3x-ui/Xray、WARP。已有程序和镜像原样搬迁，没有在 VPS 构建。

运行脚本为 `bash deploy/vmi-migration/build.sh <阶段>`，阶段包括 `prepare`、`snapshot`、`transfer`、`restore`、`verify`、`cleanup_key`；`all` 用于初次部署，**当前已完成的目标不可重复运行 all 或 snapshot**。`permissions` 是本次根目录权限修正的恢复操作。

`verify` 先确认全部业务服务已停，再从保留的快照重置目标的可变数据，短暂启动验收，最后停止并再次还原数据。它不能在已经接管生产流量的新机上运行。验收会阻止外网访问并暂停 WARP，避免复制来的 OAuth 凭据刷新和外部副作用。`origin.giftdock.date` 的直接访问 403 与旧机一致，是访问保护；`giftdock.date` 为 308 跳转。

验收发现并修复两项迁移兼容问题：目标服务账户 UID/GID 与源不同，按用户名重新映射 GiftDock 文件；复制快照时必须将根目录权限保持为 0755。Sub2API 启动会自动清理过期用量记录，因此验收后必须还原快照。

验证回执见 `verification.json`。没有执行真实支付、邮件发送或模型推理；同步消费者仅核验了镜像、程序和配置，没有运行其业务写入。

新机 3x-ui 面板入口配置为 `http://tmi.upit.top/`，根路径跳转到原面板路径；普通、JSON、Clash 订阅的公开地址均使用该 HTTP 域名，节点地址使用新机 IP `77.216.157.56`。JSON 订阅保持原来的关闭状态，REALITY 节点原有“不加入订阅”设置保持不变。账号、客户端标识、密钥、配额和端口均保留。配置与隔离验收通过 `bash deploy/vmi-migration/xui-domain/build.sh` 执行，回执见 `xui-domain/verification.json`；3 个有效客户端的普通及 Clash 订阅已验证，只有隐藏节点的 1 个客户端继续返回 404。没有开放公网端口或启动常驻业务服务，HTTP 不提供传输加密。

`reset_data` 会重新应用目标机上的 `xui-domain.py`，避免验收还原快照时覆盖域名与节点 IP。正式增量同步后、启动 x-ui/Caddy 前也必须运行 `python3 /opt/vmi-migration-20261130-tyvi-vmi/xui-domain.py apply /opt/vmi-migration-20261130-tyvi-vmi`；该操作要求二者停止，并校验客户端数据未改变。

**正式切换前必须暂停旧机写入并进行最后一次增量数据同步，再启用新机业务服务和必要的公网端口。不能仅更改 DNS 后直接使用此快照，否则会遗漏快照后的订单、用户、会话和用量。** 当前迁移脚本不负责 DNS 切换，也没有自动修改本机部署命令的默认 SSH 目标。
