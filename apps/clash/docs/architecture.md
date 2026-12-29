# 架构

## 组成

```text
fnOS 桌面 / 统一网关
        │  app.sock (0660) + X-Trim-* 管理员头
Go 静态管理服务（clash_for_fnos，app/bin/<arch>/clash-manager）
├── server.go            静态页面、REST API、SSE（复用 packages/go/gateway、privilege、versioncheck）
├── manager*.go          Core 生命周期、版本槽位、配置应用、系统代理/TUN、订阅调度
├── config_service.go    配置备份/校验/原子写入、订阅下载与掩码
├── config_template.go   默认配置模板与纯节点列表订阅的补齐
├── progress.go          首次准备/配置应用的分步进度与字节进度
├── controller_client.go mihomo Controller 客户端（Unix Socket）
├── core_process.go      受控子进程与日志转发
├── repository.go        渠道/发布资产解析与 SHA256 元数据
├── download.go          带重试的校验下载
├── archive.go           gzip 解压与 ELF 架构检查
├── log_hub.go           日志环形缓冲与 SSE 扇出
└── traffic_stats.go     流量采样聚合：累计、日桶、榜单与热力图
        │
mihomo 子进程（当前激活槽位）
├── mixed/http/socks 代理端口
├── external-controller-unix（私有 Socket）
└── 外部数据（GeoIP / GeoSite / Country / ASN / Model）
```

## 进程与生命周期

- `native/cmd/main` 按架构直接启停静态编译的 Go 管理二进制 `TRIM_APPDEST/bin/<arch>/clash-manager`（不依赖飞牛 `nodejs_v24`），通过 PID 和 `/proc/<pid>/cmdline` 匹配确认身份；`stop` 先发送 SIGTERM，超时后 SIGKILL。卸载/升级前先停止管理服务，管理服务退出时停止 Core。
- `clash-manager` 只接受应用用户运行（非 dev 模式下拒绝 root），从 `TRIM_PKGVAR` 读取私有数据目录，通过 `TRIM_APPDEST/app.sock` 暴露页面。
- `CoreProcess` 使用 `spawn(binary, args, { shell: false })` 启动 mihomo，参数固定为 `-d <runtime> -f <runtime/config.yaml>`。标准输出/错误按行进入日志中心；意外退出时按 `autoRestart` 设置退避重启，最多 5 次，成功启动后计数清零。
- 启动前依次：读取当前 Core 槽位 → 校验文件哈希和 ELF 架构 → 执行 `-v` 版本探测 → 检查代理端口占用 → 写入注入 Controller 的运行时配置 → 补齐 GeoIP/GeoSite/Smart 模型 → `mihomo -t` 校验 → 启动并轮询 Controller `/version`（最长 15 秒）。任一步失败都会保留原状态并返回明确错误。
- 首次启动、校验或应用配置时，`progress.mjs` 记录「校验内核 / 准备外部数据 / 校验配置 / 启动内核」等阶段，下载外部数据时按 `content-length` 上报已接收字节；`GET /api/preparation` 与 `status.preparation` 暴露快照，页面在长操作期间按约 1 秒轮询，并在右下角浮动显示进度卡片（移动端位于底部导航上方），避免只看到「启动中」，同时不挤占配置页布局。同一时刻只有一条准备会话，嵌套调用（应用配置里的校验、启动）复用外层步骤，步骤只前进不回退。
- 概览内存优先读取 Controller `/memory`，不可用时读取 Core 进程 `/proc/<pid>/status` 的 VmRSS，避免只显示“—”。
- 所有出站请求（订阅下载、外部数据下载、Core 版本检查/下载、应用更新检查）统一经过 `manager.githubFetcher()`/repository 的 fetch 包装：`withUserAgent()` 移除调用方自带的 `user-agent`，写入由 `Mihomo/<内核版本>; ClashForFNOS/<应用版本>` 前缀加用户自定义后缀（默认 `clash.meta; clash`）组成的完整 User-Agent；前缀随内核切换和启动自动刷新，设置页展示生成的前缀。
- 覆盖安装（不卸载旧版本）时 fnOS 会先停止应用，依次执行 `upgrade_init` → 替换 target → `upgrade_callback`，再重新启动应用。`upgrade_init` 在解包前运行、拿不到新包内容，因此不做文件校验（内置 Core 由管理进程启动时校验并在页面报错）；生命周期脚本一旦失败，原因必须写入 `TRIM_TEMP_LOGFILE`，否则应用中心只显示「执行脚本出错且原因未知」。
- 日志中心对 Controller secret、`secret/password/token` 字段和 URL 查询参数脱敏；`logs/manager.log` 达到 2 MiB 时按时间戳轮转为归档文件（最多保留 50 份），并按 `logRetentionDays`（默认 30 天，范围 1–365 天）在启动、修改设置和定时任务中自动清理过期日志，同时支持通过 `POST /api/logs/clear` 按全部、7 天前或 15 天前手动清除。生命周期脚本另将管理进程标准输出写入 `logs/stdout.log`，避免与结构化日志并发写同一文件，统计大小与清理时一并纳入管理。

## 流量统计

- `traffic-stats.mjs` 负责聚合，`manager.mjs` 负责采样：Core 运行时每 3 秒读取 Controller `/connections`，用 `uploadTotal/downloadTotal` 的会话差分累加持久化累计；按连接 id 的增量把流量归因到代理/直连、策略组、节点和 `proxy-providers` 供应商。判断策略组不看链顺序，而是看 `/proxies` 中该项是否带 `all`；节点归属供应商来自 `/providers/proxies`，拓扑每 60 秒刷新。
- 每日桶按 NAS 本地日期记录 up/down 与代理/直连拆分，保留 400 天。`GET /api/stats` 返回累计、今日/本月分布、最近 365 天热力图（周一开头的 53/54 列、月份标签）与三类 Top 20 榜单（页面默认展示前 5 项，「查看更多」弹窗展示前 20 项）；今日对比昨日，本月对比上月同期，榜单为全量累计，每类实体最多保留 200 条。界面流量单位统一按 1024 换算并显示为 KB/MB/GB/TB/PB/EB。
- 统计写入 `var/stats.json`（`0600`，原子写入）：有变化时最多每 30 秒落盘一次，停止内核、Core 崩溃、关闭管理服务和停止应用时强制写入。文件损坏、超过 2 MiB 或版本不支持时只记录 warning 并从空统计开始，不阻塞启动。
- `status.core.cumulative` 返回持久化累计；连接页仍显示本次 Core 会话的 `uploadTotal/downloadTotal`。采样定时器与页面是否打开无关，页面关闭时仍累计。
- 两次采样之间关闭的短连接会计入会话总量但无法归因，因此「累计/热力图」可能略高于「代理 + 直连」的合计；统计只覆盖经 Core 的流量，relay 链只归因一个节点。

## Core 版本槽位

- 应用包内置 `cores/x86_64/mihomo.gz` 与 `cores/arm64/mihomo.gz`，以及 `cores/geo/`。构建脚本按 `core-versions.lock` 下载并校验后写入构建目录的 `app/cores/`；打包时 `fnos.archPrune` 让每个 FPK 只携带目标架构的 Core，构建目录仍保留两份架构，任意构建机都能出包。
- fnOS 把 FPK 的 payload 解到 `target/` 根目录，所以运行期和生命周期脚本看到的都是 `TRIM_APPDEST/cores/...`、`TRIM_APPDEST/bin/...`、`TRIM_APPDEST/bin/<arch>/clash-manager`；`app/` 前缀只存在于构建目录，不能写进 `cmd/` 脚本。
- 首次启动时按设备架构校验 gzip SHA256、大小、解压后 ELF 架构，释放到 `var/cores/embedded/<version>-<arch>/`，并记录二进制哈希；旧内置版本目录自动清理。
- 用户安装的版本位于 `var/cores/installed/<渠道-版本-架构>/`，`metadata.json` 记录来源、渠道、版本、架构、压缩包与二进制 SHA256、大小、发布时间和许可证。`cores/active.json` 是唯一生效指针，同时记录上一版本供回滚。
- 版本安装是异步任务：下载到 `runtime/staging`。API 条目校验上游 SHA256/大小；GitHub 限流时从 releases Atom/`expanded_assets` 页面取资产，下载后计算 SHA256 并记录为 `verified=false`，再校验 gzip/ELF 并运行 `-v` 识别版本，通过后原子移动到正式目录。同一时刻只允许一个 Core 操作。
- 启用版本：停止旧 Core → `mihomo -t` 校验目标 Core 与当前配置 → 更新指针 → 启动并健康检查；失败恢复旧指针，并在原先运行的情况下重启旧 Core。删除禁止作用于当前版本；内置 Core 由 FPK 管理，不能删除。
- 代理页的「代理提供商」以配置中的 `proxy-providers` 为数据源，节点、`subscriptionInfo` 与 `updatedAt` 通过 Controller `/providers/proxies` 合并；单提供商更新使用 `PUT /providers/proxies/<name>`。
- `GLOBAL` 是 mihomo 内置 Selector 组，始终存在于 `/proxies` 响应；它只在全局模式下承载流量。界面在规则/直连模式下隐藏该组，切到全局模式时自动选中并显示当前出口，`DIRECT` 出口会明确提示不会经过代理节点。模式切换通过 Controller `PATCH /configs` 即时生效，并回读 `/configs` 校验运行态。

## 配置与订阅

- 默认配置与订阅配置为同级配置源：默认配置独立保存在 `config/default.yaml`（备份目录 `backups/` 仅备份默认配置，保留最近 10 份），订阅内容保存在 `subscriptions/<id>.yaml`，当前激活配置源记录在 `config/meta.json`（`activeKind`、`activeSubscriptionId`）。旧版 `config/config.yaml` 在首次启动时无损迁移至 `config/default.yaml` 并一次性同步其端口、`mode`、`tunEnabled` 到 `state.json`。
- 默认配置（`config-template.mjs`）包含占位的 `proxy-providers → 默认订阅`、`节点选择`（select）与 `自动选择`（url-test）分组，以及私网/国内直连、`MATCH,节点选择` 规则；provider 的 `url` 默认留空，空链接通过结构校验、启动时立即本地失败而不会发起真实下载。`GET /api/config/template` 返回同一模板，供「载入模板」。
- 启用或读取激活订阅时，如果内容只有 `proxies` 而没有 `proxy-groups` 或 `rules`（机场的「节点列表」格式，空的 `[]` 也视为缺失），`augmentSubscriptionConfig()` 会在内存中非破坏性地补充同样的分组和基础规则，并在返回结果中标记 `augmented`；完整配置不会改写，订阅原始缓存保持原样。
- 运行时配置不直接使用配置源文件：`yaml.go` 的 `ComposeRuntimeConfig()` 只解析顶层字段，删除 `external-controller*`、`external-ui*`、`secret`、`log-level`、`mode` 以及托管的端口/`allow-lan`/`unified-delay`/`tcp-concurrent`，再统一叠加私有 Unix Socket、随机 secret、日志级别、`mode`、网络参数、延迟/并发参数以及 `tun`（增强模式开启时启用 TUN 并补齐 DNS；关闭时若原配置带 `tun` 则强制设为 `enable: false`）；最后按当前配置源过滤启用的自定义规则（跳过当前配置中不存在的策略组或 `rule-providers`），并注入到 `rules` 列表最前面（支持 YAML 块列表、流式列表、缺失 `rules` 与 JSON 配置，规则标量统一 JSON 双引号转义防注入）。嵌套结构不做解释，语法语义仍由 `mihomo -t` 判定。
- 自定义规则保存在 `custom-rules.json`（`0600`，含乐观锁 `revision`）。`GET /api/rules` 返回规则列表、每条生效状态及当前配置解析出的全部策略组（含 `hidden: true`）与 `rule-providers`；`GET /api/rules/runtime` 代理 Controller `GET /rules` 并标记前置自定义规则；`POST /api/rules/save` 校验后原子写入并通过 Controller `PUT /configs?force=true` 热重载（失败回退重启内核），任一步失败完整回滚规则文件与运行配置。
- 订阅支持 HTTP/HTTPS（HTTP 为明文，建议 HTTPS），默认在下载前解析域名并拒绝回环、RFC1918、链路本地和 CGNAT 地址（SSRF 防护），重定向逐跳复核；`198.18.0.0/15`（benchmark/fake-ip 保留段）不视为内网服务。单条订阅支持显式配置 `allowPrivateNetwork`（默认 `false`），开启后下载及重定向阶段跳过私网/回环地址检查。非当前订阅的手动/定时更新仅更新缓存；当前激活订阅在手动或定时更新成功后会自动校验并重新组合应用运行配置，校验或重启失败时保留旧缓存与旧运行配置，不中断联网；下载失败按间隔退避重试（记录 attemptedAt）。当前正在使用的订阅禁止直接删除。
- 配置备份、订阅内容和 Core 元数据均为 `0600`，目录为 `0700`；GeoIP/GeoSite 等外部数据由设置页下载到 `runtime/`；首次启动自动补齐 Core 所需数据。
- 配置页下方只读展示叠加后的「运行配置」（`secret` 脱敏）；默认配置与各订阅均通过顶部「配置源」列表的「编辑」弹窗修改。默认配置弹窗保留「恢复默认配置」模板载入与 `backups/` 备份管理；订阅弹窗保存至 `subscriptions/<id>.yaml`（当前激活订阅同步校验并重启应用），下次下载更新时覆盖本地修改。
- 卸载向导 `wizard/uninstall` 提供保留/删除数据单选，默认保留；`uninstall_callback` 仅在用户明确选择删除时清理 `TRIM_PKGVAR`，并校验路径属于本应用。

## 安全边界

提权基础设施复用 workspace 公共包 `@fnos/privilege`。该包提供管理员凭据的 ECDH + AES-GCM 通道、root helper 权限检查、sudo 执行和 capability 调用；Clash 仍独立维护 `system-proxy`、`core-caps` helper 及其参数和路径校验。构建时公共包会复制进 FPK，安装后不依赖 workspace。

- 统一网关注入管理员身份；开发模式只监听回环地址并校验 Host。写操作额外要求 JSON、`X-Fnos-Request: 1` 和同源请求，请求体上限 3 MiB，部分响应限制大小。`GET /api/diagnostics` 只读汇总 Core 状态、allow-lan/bind-address、端口、本机网卡地址和本机到代理端口的 TCP 可达性，用于区分监听、防火墙与虚拟机网络问题。
- Controller 仅使用 Unix Socket，不监听 TCP；即使配置中原本包含 `external-controller: 0.0.0.0:9090` 也会在运行时配置中移除。
- 不实现任意外部命令或路由修改。增强模式由应用状态 `state.json` 持久化，生成运行配置时通过 `composeRuntimeConfig()` 叠加 `tun.enable` 与必要 DNS，通过既有配置校验/重启流程生效，并在重启后检查 TUN 网卡、`/dev/net/tun` 和内核 `CAP_NET_ADMIN`；未检测到网卡则恢复原开关状态/原 Core 并报错。`curl -x <mixed-port>` 只能验证代理端口，不能验证 TUN。
- NAS 系统代理通过 root 拥有的 `/usr/local/lib/clash-for-fnos/system-proxy` 维护 `/etc/environment` 中的标记块；helper 只接受 `enable|disable` 和 1–65535 端口，直接执行失败时尝试 `sudo -n`（服务模式已初始化后的 NOPASSWD 规则）；首次初始化或需要管理员密码时，通过 `su` 切换到当前登录管理员并执行 `sudo`，helper/脚本必须是 root 拥有或受控的应用初始化脚本，且不可被组/其他用户写入。权限不足、提权失败或回读状态不一致都会返回错误，由界面把开关恢复为实际状态。
- API 来源的 Core 要求 SHA256 与大小一致；备用来源没有上游摘要时明确标记，下载后计算并记录 SHA256，界面安装确认中提示。

## 构建与打包

- `scripts/cores.mjs` 读取 `core-versions.lock`，把 mihomo 压缩包和许可证下载到 `.local/cores/`（git 忽略），校验 SHA256/大小；gzip 完整性、解压大小和 ELF 架构在构建时检查。
- `build.mjs` 复制 `native/`、服务端源码、`@fnos/version-check` 运行代码、内置 Core 资源和浏览器端 esbuild 产物到 `dist/clash-for-fnos`，并写入 `app/version`。
- `pnpm run pack clash --all` 由通用脚本为 x86/arm 分别写 `platform` 并生成 FPK；FPK 的 `manifest`、`package.json` 与 `app/version` 版本必须一致。
- 测试使用 `test/fixtures/fake-core.mjs` 在 macOS/Linux 上模拟 Controller、流量、日志和崩溃，验证完整生命周期；真实 mihomo 只在 fnOS Linux 上运行。

## 已知限制

- 首次启动释放内置 Core 需要约 60 MB 临时磁盘；每个 FPK 只包含目标架构的 Core，GeoIP/GeoSite/ASN/Model 在安装后下载。
- `api.github.com` 未认证请求受 IP 速率限制；内置 Core 和已安装版本不受影响。
- 默认配置中的 provider `url` 默认为空，未填入时该提供商为空、`节点选择` 仍可直接使用 DIRECT；首次准备外部数据的耗时取决于 GitHub 与加速地址的实际速度，界面只展示进度，不能预先估算总时长。
- 订阅只有节点列表时自动补齐的分组和规则是通用模板，不会根据机场节点做筛选或测速排序。
- 流量统计从安装本版本后开始，不能回填升级前的历史；累计值超过约 8 PB（按 1024 换算）会超出 JS 安全整数（实际不可达）；relay 链只归因一个节点，短连接归因存在极小残差。
- 升级会替换 `cores/`，但不会删除私有数据；`cores/active.json` 指向已不存在的内置版本时自动回退到新内置版本。
- 应用停止时是否保留资源链接、升级/卸载清理顺序、端口占用、跨账户访问和资源占用必须在 x86_64、ARM64 实机验收。
