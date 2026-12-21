# 全量发布

## 四站双主机发布准备

当前发布脚本计划按 a1、3dbooks、sub2api.upit.top、主站顺序更新：a1、3dbooks 和主站后端位于 `tvi`，`sub2api.upit.top` 使用 `51tokens` 上独立后端及内嵌前端。两台主机接收本机生成的同一 Linux 镜像，`tvi` 使用免交互 sudo；每套服务备份数据库及配置、健康检查和登录条款核对通过后才进入下一套，退休的 test 不发布。登录条款不一致时停止，不覆盖线上数据。最终仍须核对实际线上路由、迁移、订阅同步和四个公开入口。本文是发布方案，不代表已经上线。

2026-11-22 已发布 `cf7f72b0b` / v0.2.24：镜像 `sub2api:subapi-cf7f72b0b-all-20261122213727`，三套后端按 a1 → 3dbooks → main 完成；Pages 为 `3c9f9692`、`5da489ca`、`d7169f10`。原脚本在主站 Pages 公开配置 fetch 临时失败后停止；确认恢复后仅补发主站 Pages 和消费者，没有重复切换后端或覆盖备份。三容器 healthy，实际镜像/二进制匹配，六个 health 正常，三库各 315 条迁移 checksum 匹配。备份 `/opt/sub2api-release-backups/20261122213727/{a1,3dbooks,main}/`；消费者 `/opt/a1-sync-release/20261122215548/a1-user-sync` active/running，两套目标各 27 条回执匹配。状态恢复后复验通过，test 保持退役；完整测试、两轮复核与失败边界详见 NF-20261122-02。全部本地构建，未 push。

2026-11-19 已发布 `a577c0906` / v0.2.23：镜像 `sub2api:subapi-a577c0906-all-20261119225350`，按 a1 → 3dbooks → main 完成；Pages 分别 `66b35163`、`2c90de81`、`76a36a8b`。三容器 healthy、实际二进制和镜像 ID 匹配；状态恢复后六个 health 正常，三库各 315 条迁移 checksum 全匹配。备份 `/opt/sub2api-release-backups/20261119225350/{a1,3dbooks,main}/`；消费者 `/opt/a1-sync-release/20261119230927/a1-user-sync` active/running，两套目标各 27 条同步回执匹配。旧验收脚本的永久取消假设改为比较当前请求/回执，不改用户数据。全部本地构建，未 push，test 保持退役；完整验证及失败复验边界见 NF-20261119-02。

2026-11-13 已发布 `991f6dd61`（独立到期用卡开关）：镜像 `sub2api:subapi-991f6dd61-all-20261113123728`，三容器实际二进制版本一致且 healthy，六个公网 health 正常。Pages a1 `70d1d718`、3dbooks `dbccbb8c`、main `f7638a20`；备份 `/opt/sub2api-release-backups/20261113123728/`，消费者 `/opt/a1-sync-release/20261113125218/a1-user-sync` active，主环境/3dbooks 各 27 条回执匹配。未修改账号用卡设置、未 push、未恢复 test，详见 NF-20261113-02。

2026-11-11 已按 a1 → 3dbooks → main 发布 `0d03a0114` / v0.2.21：镜像 `sub2api:subapi-0d03a0114-all-20261111140508`，三容器 healthy，镜像 ID 与实际二进制 commit 均匹配；Pages 为 `94ca0650`、`bec0d8a7`、`af89930f`，Production/subapi Source 均为 `0d03a01`。备份根目录 `/opt/sub2api-release-backups/20261111140508/`，每套归档切换前验证。消费者 `/opt/a1-sync-release/20261111142313/a1-user-sync` active/running，主环境/3dbooks 各 27 条回执匹配 a1。状态恢复后六个 health 正常，三库各 312 条迁移 checksum 全匹配。首轮本地 Docker metadata 超时未触及线上，拉取基础镜像后原脚本重试成功。构建全部本地完成，test 仍退役，未 push；完整验证边界见 NF-20261111-02。

2026-11-10 已按 a1 → 3dbooks → main 发布 `251b6fd0d`：镜像 `sub2api:subapi-251b6fd0d-all-20261110100505`，三容器 healthy 且实际二进制 commit 一致；Pages 分别 `5d60cb83`、`a04f2e54`、`22ef9add`。备份根目录 `/opt/sub2api-release-backups/20261110100505/`，每套归档均通过读取验证。消费者 `/opt/a1-sync-release/20261110101902/a1-user-sync` active，主环境/3dbooks 各 27 条执行回执匹配 a1。恢复非 Git 状态后六个 health 均 ok，三库各 311 条迁移 checksum 全匹配。所有构建在本地完成，test 保持退役，未 push。详细验证边界见 `docs/fork-maintenance/2026-11.md` 的 NF-20261110-02。

2026-10-11 21:16 已发布订阅执行状态修复：三个活动后端均为 `sub2api:subapi-9fddec9ff-all-20261011205921` 且 healthy；Pages a1 `12f86d50`、3dbooks `ade8039b`、main `9cf57ccc`；消费者二进制 `/opt/a1-sync-release/20261011211529/a1-user-sync`。`bash deploy/verify-subscription-sync.sh` 验证主环境和 3dbooks 各 26 条映射回执与 a1 一致，用户 24/41/71 的取消请求已执行。Edge 核验 a1 #595 显示未同步且没有取消按钮，#734 显示已同步且只有取消按钮。

上传后中断时，可在相同已验证提交下使用 `PREBUILT_IMAGE=<原镜像> UPLOADED_RELEASE=<原时间戳> npm run deploy` 重试。脚本先核验本机镜像的提交号，再重新上传两台主机；同一时间戳下保留第一次备份。压缩包校验失败会在替换服务前停止。

订阅同步状态修复发布还会调用 `deploy/a1-sync-release.sh --apply`：在本地测试/编译同步消费者，上传并替换现有服务的二进制挂载。消费者读取真实执行回执，按 `lower(trim(email))` 将状态映射到主环境与 3dbooks，并转发这些环境的新请求回 a1。未找到对应用户的环境不创建用户。旧配置用户只在实际复制成功后补回执；取消不删除已复制的数据。test 保持退役。

同步消费者配置更新依赖 VPS 的 Python3 / PyYAML；缺失时会在修改 unit/config 前停止。配置以 YAML 语义重写，保留值与文件 owner/mode，但移除注释；两个文件的更新可在异常时回滚，不保证断电事务性。

回归检查：`bash deploy/check-subscription-sync.sh`。当前构建固定使用 Go 1.27.5，不再使用旧 Go 1.26 jsonv2 / 临时 modfile 降级路径。应用构建由 `deploy/build.sh` 执行，同步消费者由 `services/a1-user-sync-service/build.sh` 执行；两个脚本均在本地清理 Go build cache 与各自项目 `.artifacts` 后测试、构建。

在仓库根目录执行 `npm run deploy`，或先用 `npm run deploy -- --dry-run` 查看目标；`npm run deploy:check` 检查脚本。

脚本先在本机验证 Pages 测试和后端 admin/server 包，构建前端、Linux amd64 Go 二进制和 Docker 镜像，再分块上传至 SSH 别名 `tvi` 和 `51tokens`。VPS 只加载镜像并启动应用。前端 a1 开启 CPU 面板，main/3dbooks 关闭；Pages 环境分别注入公开 settings。

发布顺序为 a1 → 3dbooks → sub2api.upit.top → main，每套后端和对应前端健康通过后才进入下一套。`tvi` 的 a1、3dbooks、main 端口分别为 8082、8083、8081；`51tokens` 的 sub2api.upit.top 使用 8081 及内嵌前端。test 已退役，不得重新创建其服务或 Pages 项目；旧 `local-gzip-binary-deploy.sh --deploy` 已禁用。

每套使用自动加载的 `docker-compose.override.yml` 指定应用镜像和重启策略，原有 Compose、数据库和 Redis 不重建。切换前在 `/opt/sub2api-release-backups/<时间戳>/<环境>/` 保存 Compose/override 与经 `pg_restore --list` 验证的数据库归档；备份失败即停止，同次重试不覆盖首次备份。既有 override 还会保留 `.bak-<时间戳>`。后续手动 Compose 操作也会加载该 override。

发布前检查应用不能挂载 `/app/sub2api`，否则挂载文件会覆盖新镜像的程序。2026-10-11 a1 的订阅同步 POST 返回 404，原因是旧 `/opt/a1-sync-release/20261011015401/sub2api` 挂载仍在；通过 `bash deploy/fix-a1-binary-mount.sh` 备份并移除后，a1 实际运行镜像中的 `50119f2e2`，健康检查通过，公网订阅同步接口未登录响应为 401。备份为 `/opt/sub2api-ap1-deploy/docker-compose.yml.bak-binary-mount-20261011202450`。修复脚本仅适用于该旧挂载，重复运行会拒绝修改。

需要本机 Node/npm、Go、Docker buildx（本地 unix socket）、SSH、Python3，以及已登录且有三套 Pages 发布权限的 Wrangler。脚本通过 npx 固定使用 pnpm 9.15.9，并以冻结锁文件安装依赖，防止新版 pnpm 忽略安全覆盖配置。默认使用 `subapi` Pages 生产分支。失败即停止，已发布环境保留新版本，不自动回滚数据库迁移。

2026-10-11 实际发布成功：镜像 `sub2api:subapi-847e4dad4-all-20261011102511`；Pages 部署 test `3e14318b`、a1 `9496907c`、3dbooks `06dee190`、main `e4eed946`。

回退应用时恢复旧 override（首次部署则移走新增 override），在该目录执行 `docker compose up -d --no-deps <应用服务>`；Pages 使用 Cloudflare 旧部署回滚。回退 test 入口时恢复对应 Caddy 备份并 validate/reload。不要回改数据库迁移。
