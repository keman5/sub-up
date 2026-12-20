# 3x-ui 定制需求

## 版本显示（2026-11-30，优先于历史记录）

运行程序、页面和 API 只显示官方版本号 `3.12.0`，不追加 `custom`、构建日期或其他后缀。
定制内容和构建时间单独保存在 manifest.json 与补丁中。新 VPS 的公网 IP 与订阅设置以实时数据库为准，不恢复下文历史快照。

## 弹窗加载布局（2026-11-27）

| 编号 | 必须保留的行为 | 当前涉及文件 |
| --- | --- | --- |
| LOADING01 | 日志、访问日志、配置、备份和恢复、系统历史、Xray 指标等首次加载期间，loading 不作为横向布局列挤窄页面；使用固定定位浮层 | `frontend/src/components/utility/LazyMount.tsx` |
| LOADING02 | 保留按需加载、关闭后保持挂载和自定义 fallback；桌面与移动端均不因 loading 新增横向溢出 | `LazyMount.tsx` 与线上浏览器验证 |

以下行为是下次升级的验收标准。实现文件可以随上游重构而迁移，用户可见行为应保留。

## 去广告

| 编号 | 必须保留的行为 | 当前涉及文件 |
| --- | --- | --- |
| ADS01 | 登录页不显示赞助广告位 | `frontend/src/pages/login/LoginPage.tsx` |
| ADS02 | 系统状态页不显示赞助横幅 | `frontend/src/pages/index/IndexPage.tsx` |
| ADS03 | 桌面侧栏与移动端抽屉不显示广告位和捐赠按钮 | `frontend/src/layouts/AppSidebar.tsx` |
| ADS04 | 菜单和命令搜索均没有赞助商入口 | `routes/panelRoutes.tsx`、`CommandPalette.tsx` |
| ADS05 | 旧 `/panel/sponsors` 页面跳转系统状态页 | `frontend/src/routes.tsx` |
| ADS06 | 公开 `/sponsors` 接口返回成功与空数组，无推广联系链接；图标接口返回 404；不拉取远程广告资源 | `internal/web/controller/index.go` |
| ADS07 | API 文档不再列出赞助接口；构建包不包含 SponsorSlot、SponsorsPage 广告组件及赞助、捐赠资源域名 | `frontend/src/pages/api-docs/endpoints.ts`、生成的 OpenAPI 文档 |

文档、GitHub 版本链接和实际代理管理功能继续正常工作。MTProto 的代理协议设置不属于此处的项目广告清理范围。

## 定制版本识别

| 编号 | 必须保留的行为 | 当前涉及文件 |
| --- | --- | --- |
| VERSION01 | 比较升级版本时忽略 `+custom` 等构建元数据；本地 3.11 定制版与官方 3.11 视为相同版本，不反复提示升级；真正的新版本仍可识别 | `frontend/src/lib/panel-version.ts`、`internal/util/version/version.go` |

3.11 保留新版侧栏固定、文档、主题功能，以及新版 CSRF 中间件的 getRemoteIp 参数。所有语言的赞助、捐赠菜单键已移除。

## YAML 订阅下载

| 编号 | 必须保留的行为 | 当前涉及文件 |
| --- | --- | --- |
| YAML01 | 客户端信息显示完整 Clash/Mihomo YAML 订阅 URL，支持复制、下载和二维码 | `frontend/src/pages/clients/ClientInfoModal.tsx` 及 CSS |
| YAML02 | 客户端二维码弹窗有 YAML 区域，展示同一个完整 URL、二维码、复制和文件下载动作 | `frontend/src/pages/clients/ClientQrModal.tsx` |
| YAML03 | 下载链接使用 `view=raw`，通过 URL/searchParams 设置参数，保留已有查询参数及 fragment | `frontend/src/lib/subscription-download.ts` |
| YAML04 | 使用现有内置 Clash/Mihomo 订阅端点，不引入外部转换服务；关闭订阅或 Clash 格式时隐藏相关入口 | 客户端弹窗与已有订阅服务 |
| YAML05 | QrPanel 支持 URL 文件下载，原有文本配置下载及标准、JSON 等订阅能力保持可用 | `frontend/src/pages/inbounds/qr/QrPanel.tsx` |
| YAML06 | HTTPS 下载响应为可解析 YAML，包含有效 proxies，Content-Type 为 application/yaml，附件名 subscription.yaml | 订阅端点与 Caddy 路由 |
| YAML07 | 现有本地入站的代理 server 使用服务器公网 IP，通过自定义分享地址配置，避免回退到 Cloudflare 面板域名 | 入站 share_addr_strategy 与 share_addr 配置 |

## 线上配置

2026-10-14 留档时，面板端口为 `15045`，面板路径为 `/J5h8lH0lYYDayM51D/`；订阅端口为 `2096`。`subClashEnable=true`，`subClashPath=/f81m25omzc76ybri/`，`subClashURI=https://3x-ui.upit.top/f81m25omzc76ybri/`。

Caddy 中此域名的订阅路径转发必须位于面板兜底转发之前，且保持原路径：

```caddyfile
3x-ui.upit.top:443 {
    tls internal
    redir / /J5h8lH0lYYDayM51D/ temporary
    reverse_proxy /f81m25omzc76ybri/* 127.0.0.1:2096
    reverse_proxy 127.0.0.1:15045
}

http://3x-ui.upit.top {
    redir https://3x-ui.upit.top{uri} permanent
}
```

上面的路径是当时配置，不应在后续升级中强制覆盖用户新配置。每次从线上设置读取实际路径和端口，再核对对应的 HTTPS 转发。

保留账户、API 令牌、客户端、入站关系、自动格式识别、路由和其他订阅设置。留档时用户已确认 47681 入站保持关闭，31982 入站开启；后续以最新用户设置为准，不把历史状态当作默认值重新写入。

2026-10-14 14:44 起，入站 1 和 2 使用 `share_addr_strategy=custom`、`share_addr=89.116.220.139`。YAML 中代理的 server 使用此 IP，HTTPS 订阅下载网址仍使用面板域名；现有端口、WebSocket Host 和路径保持不变。此官方配置也作用于标准订阅和分享链接，不需要源码补丁或重启。后续服务器 IP 变化时更新该地址；新增入站按实际连接方式配置，避免覆盖远端节点或刻意配置的 CDN 入口。

此配置改动的最新快照和验证记录位于 `/opt/3x-ui-customizations/changes/20261014-share-server-ip-applied/`。本版本目录中的 `runtime/` 是此前归档快照，早于此次 IP 调整，不能用它覆盖最新生产数据。
