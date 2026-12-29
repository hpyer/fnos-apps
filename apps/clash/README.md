# Clash for fnOS

fnOS 原生的 mihomo 托管应用。管理服务、Core 和订阅任务均以专用 `clash_for_fnos` 包用户运行；内置 x86_64 与 ARM64 的 MetaCubeX mihomo 稳定版 Core。系统代理和增强模式（TUN）通过一次受控的管理员授权准备 root helper，之后管理服务仍保持非 root。

应用面向 fnOS 管理员提供概览、代理提供商与策略组、配置和订阅、连接、日志、外部数据、Core 版本管理，以及系统代理和 TUN 控制。

## 功能概览

- **概览**：下载/上传实时速率与累计流量（跨内核和应用重启保留）；流量分布（今日/本月，按代理与直连统计）、近 12 个月流量热力图，以及热门提供商/热门策略组/热门节点 Top 20（热门提供商仅在有提供商流量数据时显示）（默认展示前 5，点击「查看更多」查看）；内存、连接数、运行时长、监听端口；当前策略组快捷切换与一键测速；模拟第三方应用的网址连通性测试。
- **代理**：按配置中的 `proxy-providers` 展示提供商、用量、到期时间、订阅更新时间和节点数，支持展开和逐个更新；直接写在 `proxies` 中的节点单独展示为「配置节点」（默认收起，可展开查看）；策略组展开、切换出口、搜索和批量测速。
- **配置**：顶部「配置源」将默认配置与 HTTP/HTTPS 订阅同级展示，支持一键启用、弹窗编辑、更新与自动重应用；下方仅展示只读「运行配置」（呈现叠加应用接管设置后的最终配置）。本地默认配置弹窗保留「恢复默认配置」「导入文件」与配置备份恢复/删除；订阅弹窗编辑仅修改本地缓存，下次更新订阅后会覆盖所做修改。保存或切换配置源前执行 `mihomo -t` 校验，失败自动回滚。首次准备外部数据时页面显示分步下载进度。
- **规则**：上半部分管理自定义规则（新增、编辑、删除、启停、上移/下移），支持常用域名、IP、来源、端口、进程、网络协议与 `RULE-SET` 规则类型，代理策略可选内置策略（直连/拒绝/拒绝·丢弃/跳过）以及当前配置中的全部策略组（含隐藏策略组）；修改后立即校验并通过热重载生效，失败自动回滚。下半部分只读展示内核当前加载的运行规则列表（含类型、内容、规则集数量、策略与命中次数），并高亮标注本应用注入的自定义规则。
- **连接与日志**：查看活动连接、关闭单条或全部连接；日志通过 SSE 实时推送，敏感字段自动脱敏；支持点击查看单条日志详情、显示本地日志文件总大小，以及按全部、7 天前或 15 天前清除日志。
- **设置**：混合/HTTP/SOCKS 端口、allow-lan、自动启动、崩溃自动重启、系统代理、TUN、定时测速、统一延迟、TCP 并发、GitHub 加速、日志级别、日志保存天数（默认 30 天）和 Core 渠道。
- **外部数据**：GeoIP、GeoSite、Country MMDB、ASN 和 Smart 模型（Model.bin）的下载、自动更新、地址编辑和立即同步。
- **Core 版本**：稳定版、测试版、Smart 版；支持检查、安装、启用、回滚和删除，安装前后均校验摘要/架构/版本。

## 安装与首次使用

1. 安装对应架构的 FPK。应用依赖飞牛 Node.js 24；管理页面通过统一网关仅向管理员开放。
2. 首次打开时应用会选中内置 mihomo 并自动启动 Core（可在设置中关闭自动启动）。默认配置已包含 `proxy-providers`、`节点选择 / 自动选择` 分组和基础分流规则，在「默认订阅」的 `url`（默认留空，注释提示「填入你的订阅链接」）填入机场的「Clash 提供商 / 节点列表」链接后保存即可使用；已有配置可点「载入模板」获取该模板。
3. 首次启动 Core、校验或保存配置时，应用会检查 GeoIP / GeoSite 数据；缺失时通过 jsDelivr 镜像自动下载 GeoIP、GeoSite、Country MMDB 和 ASN 数据，Smart 渠道还会通过 GitHub 加速地址准备 `Model.bin`。下载期间右下角的进度浮窗显示当前步骤、文件大小和百分比；网络较慢时可能需要数分钟，请保持页面打开。
4. 首次使用系统代理或增强模式时，界面会弹出管理员密码框。密码经 ECDH(P-256) + AES-GCM 加密通道提交，应用通过 `su` 切换到当前登录的 fnOS 管理员，再用其 sudo 权限完成一次性 helper 初始化。
5. 初始化完成后，管理服务仍是包用户；helper 位于 `/usr/local/lib/clash-for-fnos`，sudoers 规则只允许包用户执行受限 helper。

也可以手工完成一次服务模式初始化（仅在信任该安装包时）：

```sh
sudo install -d -m 0755 -o root -g root /usr/local/lib/clash-for-fnos
sudo install -m 0755 -o root -g root /vol1/@appcenter/clash-for-fnos/target/bin/setup-privileges /usr/local/lib/clash-for-fnos/setup-privileges
sudo /usr/local/lib/clash-for-fnos/setup-privileges /vol1/@appcenter/clash-for-fnos/target
```

如果实际安装路径是 `/var/apps/clash-for-fnos/target` 或其它卷下的 `@appdata` 路径，请把上面的 target 路径替换为实际值。不要直接 `sudo` 执行应用目录中由包用户拥有的脚本。

## 界面与适配

- 主要界面按 fnOS PC 窗口 `1100 × 640`（内容可视约 `1100 × 596`）设计；概览使用三列指标，统计区第一行是「流量分布 + 流量热力图」，第二行是「热门提供商 / 热门策略组 / 热门节点」（无提供商数据时隐藏热门提供商，另两项平分宽度），窄屏时逐行堆叠。
- 首次准备外部数据时，右下角浮动显示进度卡片：包含准备阶段步骤、当前文件大小、百分比和已用时间，可收起；卡片不占用页面布局，切换页面或编辑配置时仍然可见。侧边栏仍只显示原有的运行状态。
- 移动端使用底部运行状态卡、其右侧独立的代理模式下拉和底部导航，表格与表单按窄屏收敛。
- 应用主体不重复显示 fnOS 窗口已有的应用图标和标题。
- 「设置」页的“外部数据”、诊断和 Core 版本区域较长，按正常页面滚动使用。

## 使用说明

### 概览

- 顶部指标每 3 秒刷新一次；「下载流量 / 上传流量」大字为实时速率，小字为累计流量；流量单位统一显示为 KB / MB / GB / TB / PB / EB。
- 累计流量、每日流量和榜单统计保存在 `var/stats.json`，重启内核、重启应用或升级后不会归零；统计从安装本版本后开始。
- 「流量分布」可在今日/本月之间切换，按代理与直连分别统计；今日对比昨日，本月对比上月同期。
- 「流量热力图」展示最近 365 天每日流量，按周一开头排列；悬停单元格可查看当天的下载/上传明细，右上角为近 12 个月上传 + 下载的合计流量。
- 「热门提供商 / 热门策略组 / 热门节点」按全量累计流量排序，卡片默认展示前 5 项；点击右上角「查看更多」弹窗查看前 20 项。供应商来自配置中的 `proxy-providers`。
- 统计只覆盖经 Core 转发的流量；relay 链只归因到一个节点。统计卡片每 10 秒刷新。
- 「当前代理组」可直接切换规则模式下的出口；「一键测速」会更新所有节点延迟。
- 「连通性测试」把输入 URL 当作支持系统代理的第三方应用执行：
  - 系统代理开启时通过 `127.0.0.1:<mixed-port>` 访问；
  - 系统代理关闭时直连；
  - 默认地址为 `https://www.google.com`。
- TUN 开启后，应用进程自身 UID 被 TUN 排除，直连测试会显示“跳过”；此时请在终端用 `curl` 验证 TUN。

### 代理

- 提供商来自配置 `proxy-providers`；点击提供商可展开全部节点，右侧「更新」按钮可单独重新下载该提供商的订阅内容。
- 策略组列表支持搜索、展开、切换出口和单独测速。
- 左侧状态框下方可切换规则/全局/直连。全局模式全部流量走 GLOBAL 组；若 GLOBAL 指向 DIRECT，则不会经过代理节点。
- 延迟测试使用设置页中的测速网址和并发数。

### 配置与订阅

- 默认配置与订阅配置为同级配置源：默认配置独立保存在 `config/default.yaml`，订阅内容保存在 `subscriptions/`；切换配置源不会互相覆盖，当前正在使用的订阅不能直接删除。
- 保存、切换或更新应用前先执行 `mihomo -t` 校验，通过后写入并重启 Core；校验或启动失败会自动恢复，保持原配置与联网不中断。
- 默认配置提供 `proxy-providers → 默认订阅`、`节点选择`（手动选择）、`自动选择`（url-test）以及局域网/国内直连、其余走 `节点选择` 的基础规则。只会使用机场的「Clash 提供商 / 节点列表」链接；完整配置链接请走订阅。
- 「载入模板」把默认配置读入编辑器（不会立即保存），已有配置可借此套用新的分组和规则。
- 「导入文件」读取当前浏览器所在设备的配置文件，导入后进入默认配置编辑器，仍需点击保存；配置上限 2 MiB。
- 订阅支持 HTTP/HTTPS；HTTP 为明文传输，建议使用 HTTPS。默认拒绝回环、RFC1918、链路本地和 CGNAT 地址，防止 SSRF；单条订阅可在新增或编辑时手动开启「允许访问本机或内网地址」以兼容自建或局域网解析服务（由用户自行承担风险）。内容上限 8 MiB，配置上限 2 MiB。
- 默认配置与订阅配置均可在顶部「配置源」中点击「编辑」弹窗修改：
  - **编辑默认配置**：保留「恢复默认配置」「导入文件」和「默认配置备份（恢复/删除）」功能。
  - **编辑订阅配置**：仅修改本地缓存；若该订阅当前正在使用则自动校验并重新应用，**下次手动或自动更新该订阅后会覆盖所做修改**。
- 订阅添加时立即下载一次；非当前订阅更新后仅更新本地缓存；**当前正在使用的订阅**在手动或自动更新成功后，会自动校验并重新组合运行配置（保留应用接管的 TUN、代理模式和端口等设置），若校验失败则保留旧缓存和运行中 Core。
- 如果订阅内容只有 `proxies`（机场的「节点列表」格式）而没有策略组和规则，「启用」时会在内存中自动补充 `节点选择 / 自动选择` 分组和基础规则，并给出提示。
- 代理页的「配置节点」展示直接写在当前配置源 `proxies` 中的节点；没有策略组时可切到「全局」模式，在 GLOBAL 组中选择这些节点。
- 订阅地址在列表与状态接口中只显示掩码，点击「设置」时按需读取完整地址并回填到输入框。

### 规则

- **自定义规则**全局保存一份于 `custom-rules.json`，对所有配置源生效；生成运行配置时按列表顺序插入到配置文件 `rules` 最前面，优先级高于原配置规则。
- 支持的规则类型包括域名类（`DOMAIN-SUFFIX`、`DOMAIN`、`DOMAIN-KEYWORD`、`DOMAIN-WILDCARD`、`DOMAIN-REGEX`、`GEOSITE`）、IP 类（`IP-CIDR`、`IP-CIDR6`、`IP-SUFFIX`、`IP-ASN`、`GEOIP`，支持 `no-resolve`）、来源/端口类（`SRC-IP-CIDR`、`SRC-PORT`、`DST-PORT`、`IN-PORT`）、进程类（`PROCESS-NAME`、`PROCESS-PATH`）及 `NETWORK`、`RULE-SET`。
- 代理策略除内置的 `DIRECT`（直连）、`REJECT`（拒绝）、`REJECT-DROP`（拒绝·丢弃）、`PASS`（跳过）外，还可选择当前生效配置源中定义的全部策略组（包括 `hidden: true` 的隐藏策略组）。
- 切换配置源或订阅更新后，若某条已启用的自定义规则引用的策略组或 `rule-providers` 在当前配置中不存在，系统会自动跳过该规则并在列表中标记「未生效」，不影响其余规则和内核启动；切回包含该策略组的配置后自动重新生效。
- 每次新增、编辑、删除、启停或调整顺序后，先执行 `mihomo -t` 校验，再通过 Controller `PUT /configs?force=true` 热重载运行配置（热重载失败时回退为重启内核）；校验或应用失败会自动回滚到修改前的规则。
- **运行规则**采用虚拟列表只读展示 mihomo 当前加载的全部规则，支持按类型、内容或策略筛选，并标注由本应用注入的自定义规则；命中数来自内核 `/rules` 接口，旧内核不返回时显示「—」。

### 设置

- **端口**：混合端口必填，HTTP/SOCKS 可设为 `0` 关闭；端口和 `allow-lan` 由应用接管，写入运行时配置时覆盖配置文件中的同名字段。
- **定时测速**：间隔 `0` 表示关闭，默认 30 分钟；测速网址可修改；并发数限制 1–20。
- **统一延迟测速**：对应 mihomo `unified-delay`。
- **TCP 并发连接**：对应 mihomo `tcp-concurrent`。
- **GitHub 加速**：可从 `https://ghproxy.io`、`https://ghproxy.net` 中选择，也可手动输入自定义地址（留空则直连）；保存后对所有 GitHub 资源请求生效，加速地址失败时自动回退直连。
- **User-Agent**：前半部分由系统按当前内核版本和应用版本生成（如 `Mihomo/v1.19.34; ClashForFNOS/v1.0.1`），设置页只读展示；后半部分可自定义，默认 `clash.meta; clash`，拼接时自动补 `; `。最终值应用于订阅下载、数据下载、Core 版本检查/下载和应用更新检查的所有出站请求。
- **日志级别**、**日志保存天数**和**更新渠道**：日志级别同时影响 Core 与界面；日志保存天数默认 30 天（范围 1–365 天），启动、修改设置与定时任务会自动清理过期日志；渠道包括稳定版、测试版和 Smart 版。

### 外部数据

| 数据 | 文件 | 默认来源 |
|---|---|---|
| GeoIP | `GeoIP.dat` | `MetaCubeX/meta-rules-dat` release |
| GeoSite | `GeoSite.dat` | 同上 |
| Country MMDB | `Country.mmdb` | 同上 |
| ASN | `ASN.mmdb` | 同上 |
| Smart 模型 | `Model.bin` | `vernesong/mihomo` 的 `LightGBM-Model` release |

- GeoIP / GeoSite / Country MMDB 不随 FPK 内置；首次启动或保存配置时会自动补齐（支持 jsDelivr 多节点与 GitHub 加速自动回退）。
- ASN（配置包含 `IP-ASN` 规则时自动补齐）、Smart 模型按需下载。
- 自动更新可设置间隔（小时）；每项可单独编辑更新地址和立即同步。
- Smart 模型支持标准、中等、大型三个版本，对应 `Model.bin`、`Model-middle.bin`、`Model-large.bin`，下载后统一保存为 `Model.bin`。
- 同步完成且 Core 正在运行时，应用会自动重启 Core 以加载新数据。

### 系统代理与增强模式

- **系统代理**维护 `/etc/environment` 中的 `http_proxy`/`https_proxy`/`all_proxy` 标记块，只影响之后登录的会话，不改变当前 shell、已运行服务或容器。
- **增强模式**对应 `tun.enable`；开启时实际检查 TUN 网卡、`/dev/net/tun` 和 Core 的 `CAP_NET_ADMIN`，未生效会回滚配置和 Core。
- 停止 Core 时会移除系统代理标记块，TUN 网卡和路由随 Core 停止释放；设置页中的开关状态保留。再次启动 Core 时会按设置自动恢复。
- 停用应用或卸载时也会清理系统代理；TUN 随 Core 停止而消失，不会残留影响 NAS 网络。
- 系统代理不是透明代理。要使直接 `curl` 也走代理，需要使用增强模式（TUN）。

验证 TUN 时请使用：

```sh
curl -I https://www.google.com
curl -I https://1.1.1.1
```

不要用 `ping` 作为判断依据：fnOS 普通登录用户通常没有 `CAP_NET_RAW`，`ping` 会因 raw socket 权限失败，与 TUN 是否生效无关。

### Core 版本

- 支持 MetaCubeX 稳定版、`Prerelease-Alpha` 测试版和 `vernesong/mihomo` Smart 版。
- x86 内置 Core 和在线稳定版优先使用 `amd64-compatible` 构建，兼容不支持 x86-64-v3 的旧款 CPU；ARM64 使用标准 arm64 构建。
- 在线安装需要 GitHub API 提供的 SHA-256 和大小；API 限流时使用 releases Atom/资产页面，下载后计算 SHA-256、校验 gzip、ELF 架构和版本输出。
- 启用前重新校验文件哈希和配置；失败恢复旧版本和旧配置。

## 配置托管字段

以下字段由应用接管并保存在 `state.json` 中，写入运行时配置 `runtime/config.yaml` 时会在当前配置源基础上统一叠加并覆盖同名字段：

- `external-controller` / `external-controller-*`（统一改写为私有 Unix Socket `external-controller-unix`）
- `secret`
- `log-level`
- `mixed-port` / `port` / `socks-port` / `allow-lan`
- `external-ui` / `external-ui-url` / `external-ui-name`（忽略）
- `unified-delay` / `tcp-concurrent`
- `mode`（规则 / 全局 / 直连）
- `tun`（增强模式开启时启用 TUN 并补齐必要 DNS；关闭时强制关闭订阅自带的 `tun.enable`）

Controller 只监听私有 Unix Socket `${TRIM_PKGVAR}/runtime/controller.sock`，不开放 TCP Controller 端口。

## 安全说明

- 订阅地址支持 HTTP/HTTPS；HTTP 会明文传输订阅地址和内容，建议使用 HTTPS。默认在下载前解析域名并拒绝回环、内网、链路本地和 CGNAT 地址；只有用户为单条订阅显式开启「允许访问本机或内网地址」时才跳过该检查，风险由用户自行承担。
- Controller secret、常规状态接口中的订阅地址和敏感日志字段不会返回给前端；订阅地址在列表与状态接口中掩码显示，仅在编辑单条订阅时按需读取以回填输入框。
- 管理员密码只在内存中用于一次 sudo 认证，不保存、不写入日志；提交使用 ECDH + AES-GCM 加密通道。
- 服务模式 helper 必须由 root 拥有且不可被其他用户写入；应用目录中的同名脚本只作为安装源，不会通过 sudo 执行。
- TUN 只对当前生效的 Core 二进制设置 `CAP_NET_ADMIN,CAP_NET_RAW`；不会修改其他程序。
- 若 Core 所在文件系统为 `nosuid`，file capabilities 会被忽略，TUN 无法工作；网络诊断会提示挂载参数。

## 服务模式权限

初始化后，`/etc/sudoers.d/clash-for-fnos` 只允许包用户执行 `/usr/local/lib/clash-for-fnos` 中的：

- `system-proxy enable|disable <port>`
- `core-caps apply <data-dir> [<core>]`

helper 安装目录必须由 root 拥有且不可被组/其他用户写入。

## 数据目录

运行数据位于 `${TRIM_PKGVAR}`（通常是 `/vol*/@appdata/clash-for-fnos` 或 `/var/apps/clash-for-fnos/var`）：

```text
var/
├── state.json              # 运行设置（端口、mode、TUN、外部数据地址、secret，0600）
├── custom-rules.json       # 全局自定义规则（0600）
├── stats.json              # 累计/每日流量、代理直连分布与榜单统计（0600）
├── config/default.yaml     # 本地默认配置
├── config/meta.json        # 当前激活配置源与默认配置元数据
├── backups/                # 最近 10 份默认配置备份
├── subscriptions.json      # 订阅元数据（0600）
├── subscriptions/          # 已下载的订阅内容
├── cores/embedded/         # 从 FPK 释放的内置 Core
├── cores/installed/        # 已安装 Core 版本
├── runtime/                # Controller Socket、运行配置、外部数据、暂存目录
├── logs/manager.log        # 应用与 Core 结构化日志（脱敏、轮转）
└── logs/stdout.log         # 管理进程标准输出
```

不要手工编辑 `runtime/`、`cores/` 和 `stats.json`；配置和订阅请通过管理页修改。

## 卸载与数据

卸载时应用中心提供数据选择：

- **保留配置、订阅、日志、流量统计和已安装内核（默认）**：只删除应用运行文件，保留应用数据目录（含 `custom-rules.json` 自定义规则）。
- **删除全部应用数据（不可恢复）**：`uninstall_callback` 校验目标路径确实属于本应用后，删除配置、自定义规则、订阅、日志、外部数据、流量统计和已安装 Core。

卸载前会清理系统代理标记块并停止 Core；TUN 随 Core 停止释放。具备 root 权限时，卸载脚本还会移除 `/etc/sudoers.d/clash-for-fnos` 和 `/usr/local/lib/clash-for-fnos`。

## 开发与验证

```sh
pnpm install
pnpm run dev clash
pnpm test
pnpm run build clash
pnpm run pack clash --all
```

本机预览地址为 `http://127.0.0.1:3085/app/clash-for-fnos/`。macOS 只能预览界面和配置编辑；启动 Core、订阅更新、端口冲突等与 Linux 二进制相关的路径必须在 fnOS 上验证。

构建需要访问 GitHub 下载锁定的 Core，缓存位于 `apps/clash/.local/cores/`（已忽略提交）。`pnpm run pack clash --all` 生成 x86 与 arm 两个 FPK；每个包只携带对应架构的 Core（x86 约 22 MB、ARM 约 20 MB），不包含其它架构内核和 GeoIP/GeoSite/ASN/Model 数据。

见 [架构](docs/architecture.md) 和 [验收清单](docs/acceptance.md)。License：应用代码随仓库发布；内置 mihomo 为 GPL-3.0，许可证随 FPK 的 `app/cores/` 分发，版本与 SHA-256 记录在 `core-versions.lock`。
