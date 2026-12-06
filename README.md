# fnos-hdmi —— 飞牛 fnOS「HDMI 投屏」应用源码复原工程

本工程是从飞牛 fnOS 应用包 `hdmi-tv_1.0.11_x86.fpk` 的 Go 二进制（`bin/hdmi-tv`，
Go 1.23.4、CGO_ENABLED=0、未混淆）复原出的**完整可编译 Go 源码工程**，并原样保留了
整个 .fpk 应用包的全部明文资产（生命周期脚本、安装向导、UI、图标）。

- 目标验证：`GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...` ✅ 通过
- 依赖：**纯标准库，零第三方依赖**（与原版一致）

---

## 一、应用是做什么的

「HDMI 投屏」把飞牛 NAS 的 Web 主界面直接输出到 HDMI 显示器或电视：

- 应用自带 **Xorg + Chromium 运行时**（打包在 `runtime/` 里），不需要改动 NAS 的系统环境；
- 通过 CDP（Chrome DevTools Protocol）自动登录飞牛页面、注入虚拟光标；
- 用 USB/蓝牙遥控器当电视遥控器用：方向键移动红色光标、确认键点击、返回键后退；
- 声音默认从 HDMI 送出（电视/显示器扬声器）；
- 内置控制面板（飞牛桌面 iframe，经网关 `/app/hdmi-tv` 访问），可一键启停/重启投屏、
  调分辨率/缩放/音量、做环境自检与排障。

## 二、投屏链路（核心原理）

`internal/session` 的 `Manager` 是整条链路的编排者，`Start()` 的完整顺序：

```
prepareDisplay → startXorg → prepareAudio → startChrome → attachCDP
     → loginNow → startInput → startKeepalive
```

| 步骤 | 做什么 |
|---|---|
| 1. prepareDisplay | 预检 `/dev/dri/card*`：必须存在显卡节点且最好有已连接输出 |
| 2. startXorg | 清理残留 Xorg → 准备 fontconfig → 把虚拟终端切到图形模式（`VT_SETMODE VT_PROCESS`；VT 只能写时改用包内 `lib/libvtopen.so` LD_PRELOAD 只读兼容钩子）→ 最多 2 次尝试：生成 modesetting `xorg.conf` + Xauth Cookie，起 `:99`，轮询直到 X 可握手 |
| 3. prepareAudio | 枚举 ALSA 声卡/PCM，优先挑 ELD 有效（真接了显示器）的 HDMI 输出，写 `asound.conf`（`hdmiout` 走 plug + default 重定向），套配置音量并解除静音。**必须在 Chromium 之前**，否则浏览器启动时加载不到 `hdmiout` |
| 4. startChrome | 拉起 Chromium：隔离 profile、`--remote-debugging-port=9222`、`--force-device-scale-factor`、`--alsa-output-device=hdmiout`（仅当配置存在）、全屏/自动播放策略等参数，等 DevTools 端点就绪；透传守护进程的 `http_proxy/https_proxy/all_proxy`（含大写），并把回环地址、本机 LAN IP、`targetUrl` 主机强制加入 `no_proxy`，避免飞牛主界面被代理；这样飞牛影视「原生直连」云盘也能复用 NAS 的出网代理 |
| 5. attachCDP | 手写 WebSocket 连 9222，`Target.activateTarget` 把投屏页切前台后 attach，`Page.enable`（1.0.29 起不再开 auto-attach，避免顶掉手动会话） |
| 6. loginNow | 启动时优先恢复 `savedCookies`（保活巡检检测到登录成功后自动写入，总览页「保存登录状态」可立即保存，不依赖登录 API）；没有则校验缓存 token（检查 HTTP 状态**和**业务 `code`，飞牛业务失败也可能返回 200），再失败才 API 登录（md5 + nonce + SignAuthx 签名，`/v/api/v1/login`）并写 Cookie；写 Cookie 后刷新当前页让已加载文档重新鉴权；API 不通时回落表单填写；最后套用页面缩放（1.0.37 起改用 CDP 设备像素比模拟，见第七节第 8 条） |
| 7. startInput | evdev 监听全部 `/dev/input/event*`（遥控器/键盘/鼠标，支持热插拔），按键转 CDP 注入；虚拟光标红圈每 60ms 刷新，坐标夹取在显示区域内（1.0.40 恢复边界限制） |
| 8. startKeepalive | 每 30s 巡检浏览器进程 / CDP 连接 / 页面状态，异常自动重连或重新导航 |

`Stop()` 逆序回收：保活 → 预览 → 输入 → CDP → Chromium（杀进程组）→ Xorg（杀进程组 + 控制台切回文本模式）。
每一步都有超时上限（输入/光标/预览的等待、子进程 SIGTERM 宽限），任何一步卡住都不会把整个停止流程拖死；
启动流程持有与 Stop 互斥的锁，并在各个轮询点检查停止信号，所以「启动中点停止」也能立刻收敛。

## 三、工程结构

```
fn-hdmi-tv/
├── go.mod                     module fnos-hdmi，go 1.23，零第三方依赖
│
├── cmd/hdmi-tv/
│   ├── main.go                入口：守护模式 + --apply-install-config 向导模式
│   └── wizardconfig.go        把安装/设置向导值合并写入 config.json
│
├── internal/
│   ├── logger/                分级日志（同时写文件与 stderr）
│   ├── config/                config.json 读写、默认值、本机局域网 IP
│   ├── audio/                 ALSA 声卡/PCM 枚举、HDMI ELD 检测、amixer 音量
│   ├── cdp/                   手写 WebSocket + Chrome DevTools Protocol 客户端
│   ├── fnos/                  飞牛 Web 登录客户端（md5 + nonce + SignAuthx）
│   ├── remote/                evdev ioctl 扫描输入设备、识别遥控器、键码映射
│   ├── x11/                   裸 X11 协议客户端 + RandR（查/切分辨率）
│   ├── session/               投屏会话编排（Xorg→Chromium→CDP→输入→音频→保活）
│   └── web/                   控制面板：unix socket 监听 + 20 个 HTTP 路由（/api/input 含拖动动作）+ 内嵌 panel.html
│
└── _fpk_work/                 唯一权威打包源：manifest / cmd 生命周期脚本 /
                               config/privilege / wizard / ui / 图标 / bin/hdmi-tv /
                               app.tgz / runtime 依赖（Xorg/Chromium/字体/amixer）
```

`internal/session` 各文件职责（A/B/C 三组）：

| 文件 | 职责 |
|---|---|
| `manager.go` | 类型契约：Manager 与各共享类型、状态机骨架 |
| `launch.go` | 启动链：Xorg/Chromium 拉起与回收、VT 控制台切换、残留清理 |
| `proc.go` | 受管子进程封装（启动、存活探测、SIGTERM→SIGKILL 整组回收） |
| `xorgconf.go` | 生成 modesetting `xorg.conf` |
| `x11probe.go` | `:99` 就绪探测、DevTools WebSocket 端点获取 |
| `display.go` | DRM 卡探测、RandR 模式选择与切换、DisplayInfo 快照 |
| `doctor.go` | 环境自检（显卡/虚拟终端/输入设备/运行时）、Xorg 崩溃日志归类、通用小工具 |
| `fonts.go` | fontconfig 配置生成 |
| `audio.go` | 音频准备/状态缓存/音量/测试音 |
| `keepalive.go` | 保活巡检、页面异常自动恢复、注入的页面 JS（虚拟光标） |
| `login.go` | 飞牛自动登录（API 令牌 + Cookie + 表单兜底）、缩放注入 |
| `input.go` | 输入中枢：设备扫描、evdev 监听、按键语义分发 |
| `keymap.go` | 键码表、CDP 按键/文本注入、修饰键状态 |
| `pointer.go` | 虚拟光标：移动/点击（含双击 clickCount）/双击拖动（buttons=1）/滚轮（含 1.0.11 zoom 偏移修复） |
| `remote.go` | CDP 接入（attachCDP）、面板调用的指针/遥控/设备入口方法 |

## 四、构建

工程是纯标准库，Windows / macOS 上直接交叉编译出 Linux 产物：

```powershell
# Windows PowerShell
$env:GOOS='linux'; $env:GOARCH='amd64'; $env:CGO_ENABLED='0'
go build -o bin/hdmi-tv ./cmd/hdmi-tv
```

```bash
# Linux / macOS
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/hdmi-tv ./cmd/hdmi-tv
```

全量检查（本工程当前状态）：

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...   # 通过
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go vet ./...     # 通过
gofmt -l ./cmd ./internal                                # 无输出
```

## 五、部署到 fnOS 与启动介绍

### 5.1 打包为 .fpk（打包前改版本）

用官方 `fnpack`（1.2.3，`tools/fnpack.exe`）打包，并配 `pack_fpk.py` 一键工具：
**版本号唯一来源 `tools/version.txt`（写啥发啥）；打包前先手动升级到目标版本，
打包脚本只读不写回**，产物按版本命名放进 `dist/`，旧版本全部保留，方便在 fnOS 上对照调试。

版本维护命令（`python scripts/version.py`）：

```powershell
python scripts/version.py                 # 当前版本（本次要发布的）
python scripts/version.py bump            # patch+1（每次打包前先执行）
python scripts/version.py bump minor      # minor+1 且 patch 归零，如 1.0.52 → 1.1.0
python scripts/version.py bump major      # major+1 且后两位归零，如 1.0.52 → 2.0.0
python scripts/version.py set 1.2.3       # 直接设为指定版本
python scripts/version.py check           # 校验格式 + 检查 dist/ 是否已有同版本包
```

日常流程：改完代码 → **打包前先用 `version.py bump`（或 `bump minor/major` / `set`）
把版本改到目标值** → 再执行本地打包（`pack_fpk.py`）或 git 发布打包（tag 需与版本一致）。
打包脚本不会改 version.txt；下次打包前需再次手动升级。
出包前若 `dist/` 已有同版本包会被拒绝，避免覆盖已发布版本。

```powershell
# 一条命令：重编二进制 + 组包 + fnpack + 校验 + 发布（版本取 version.txt，不自动改）
python pack_fpk.py "本次改动的一句话说明"
# 例：
python pack_fpk.py "Xorg 配置加 XkbDisable 修复键盘初始化；面板移动端适配"
# 输出：dist/hdmi-tv_<新版本>_x86.fpk
```

`pack_fpk.py` 做这几件事：
1. 版本只读 `tools/version.txt`（写啥发啥，打包前由开发者手动升级，脚本不写回）；
   `dist/` 只用于读 changelog 历史，不参与版本决定（本机与 CI 共用 `scripts/version_util.py`）；
2. `go build` 出 `bin/hdmi-tv`（`GOOS=linux GOARCH=amd64 CGO_ENABLED=0`）；
3. 按原包布局组装源目录（`manifest` 升版并前插 changelog 段、`cmd/`/`config/`/`wizard/`/图标原样、`app.tgz` 解出 `app/` 并替换新二进制）；
4. 调 `fnpack build` 出包（`manifest` 的 `checksum` 由 fnpack 自动重算）；
5. 校验版本号 / MD5 / 包内二进制一致后，发布为 `dist/hdmi-tv_<版本>_x86.fpk`。

> **改任何打包配置（生命周期脚本 `cmd/`、`manifest`、图标 `ICON*.PNG`、`config/privilege`、
> `wizard/`、`ui/`）都只改 `_fpk_work/`。** `fpk/` 历史副本已删除；`_fpk_src/hdmi-tv/`
> 每次打包会被清空重建，`dist/` 是发布产物，都不要直接改。

安装到设备：应用中心 → 手动安装 → 选对应版本的 `.fpk`；同一 `appname` 会直接覆盖旧版，
但 **`config.json` 与运行目录保留**，只清掉旧二进制与运行时。

`.fpk` 本质是 tar：`manifest` 在根，`app.tgz` 里再装 `bin/`、`lib/`、`runtime/`（Xorg/Chromium/字体/amixer）
等。手工打包与脚本等价，但脚本已把版本与校验固化，日常用脚本即可。

### 5.2 fnOS 生命周期（由 `_fpk_work/cmd/` 脚本驱动）

| 阶段 | 脚本 | 动作 |
|---|---|---|
| 安装前 | `install_init` | 预检 DRM 节点、HDMI 接口状态、输入设备（只记录不修改系统） |
| 安装后 | `install_callback` | 建运行目录、运行时自检、把运行用户加进 input 组、修正虚拟终端权限（`/dev/tty*` 0620→0660 + udev 规则固化）、写初始 `config.json`；已有配置时安装向导默认保留，选择「使用向导值重新配置」才以 `--apply-install-config` 覆盖账号/密码/分辨率/缩放/自动启动 |
| 启动 | `main start` | 拉起守护进程 `bin/hdmi-tv --app-dest --var-dir --tmp-dir`，维护 PID 文件，**等到 `app.sock` 就绪才算启动成功** |
| 停止 | `main stop` | SIGTERM 有序停止（守护进程内先 Stop 投屏链路），超时补 SIGKILL |
| 设置变更 | `config_callback` | 再次 `--apply-install-config` 写向导值 |
| 卸载前 | `uninstall_init` | 先调 `main stop` 有序停止守护进程与 Xorg/Chromium |
| 卸载 | `uninstall_callback` | 删除 udev 规则、`/dev/tty*` 还原 0620；按卸载向导 `wizard_delete_data` 决定是否清理应用数据 |

卸载向导默认选择「保留现有文件」：`config.json`（含账号/密码/登录令牌）、`chrome-profile/`、日志都会留在
`${TRIM_PKGVAR}`；只有显式选择「清除所有应用数据（不可恢复）」才会删除。重新安装时安装向导仍然会显示，
默认选择「保留现有配置」，不会用向导默认值覆盖旧配置；如需改分辨率/缩放/账号等，在向导里选择
「使用向导值重新配置」后填写即可。

### 5.3 守护进程两种模式（`cmd/hdmi-tv/main.go`）

```text
# 模式 1：守护进程（生命周期脚本 cmd/main 这样调用）
bin/hdmi-tv --app-dest /var/apps/hdmi-tv/target \
            --var-dir /var/apps/hdmi-tv/var \
            --tmp-dir  /tmp/hdmi-tv
  → 加载 config.json → 监听 app.sock（控制面板）→ AutoStart=true 时自动开始投屏
  → 收到 SIGTERM/SIGINT 时有序停止

# 模式 2：向导配置（install_callback / config_callback 这样调用）
bin/hdmi-tv --apply-install-config --username admin --password ... \
            --resolution 1920x1080 --scale 1.2 --autostart false \
            --config /var/apps/hdmi-tv/var/config.json
  → 把非空向导值合并进配置（空值保留旧值）后立即退出
```

### 5.4 控制面板

- 飞牛桌面「HDMI 投屏」图标打开 iframe，网关以 `/app/hdmi-tv` 前缀把请求转发到 `app.sock`；
- 路由（20 个）：`/`（面板页）、`api/status`、`api/start`、`api/stop`、`api/restart`（重启投屏）、
  `api/config`（GET/POST）、`api/diagnose`、`api/input`（move/click/dragStart/dragMove/dragEnd/key/back/scroll/text）、`api/devices`、
  `api/logs`（白名单读日志，防路径穿越）、`api/audio`、`api/audio/volume`、`api/audio/test`、
  `api/preview`（模拟预览状态 JSON，含当前画质档位）、`api/preview/stream`（WebSocket 推流）、
  `api/preview/frame`（HTTP 轮询取帧，网关拦 WS 时兜底）、`api/preview/start`、`api/preview/stop`、
  `api/preview/quality`（切换低/标准/高清画质，立即生效）；
- 面板布局：顶部 sticky 导航 + Tab 滑块（总览 / 操控 / 预览 / 诊断 / 设置 / 日志）划分区域，
  当前页记录在 location.hash，切页带淡入上移动画、卡片错峰入场、状态点呼吸脉冲；
- 面板主题：支持浅色 / 深色两套配色，顶栏与「设置 → 界面主题」都能切换；三态选择为
  「跟随飞牛 / 浅色 / 深色」，默认跟随飞牛。自动模式优先读同源飞牛桌面 `<html>` 上的
  `data-theme`/class（也接受父页面 postMessage 通知），读不到再回落系统 `prefers-color-scheme`；
  选择写入 `config.json` 的 `panelTheme`，并在 localStorage 留一份供首屏防闪；
- 面板功能：启停/重启投屏、运行信息、遥控/触控（触控板滑动=鼠标移动，轻点=单击，双击第二下按住滑动=拖动滚动条/滑块，
  右侧滚轮条/▲▼ 按钮=页面滚动）、模拟预览（无 HDMI 时 canvas 实时画面）、环境自检、上次启动尝试与 Xorg 日志尾、
  投屏/声音/预览设置、日志查看；停止预览或停止投屏会立刻把 canvas 恢复成占位提示，不再残留最后一帧。

#### GitHub Actions 自动构建 / 发布

- `.github/workflows/release.yml`：**唯一的 CI 工作流**。推送 `vX.Y.Z` tag 或手动指定 tag 触发，
  一次构建后同时做两件事：① 创建/更新 GitHub Release 并上传 `.fpk` 与 `.sha256`；
  ② 把同一份文件作为 Actions 产物上传（产物名 `hdmi-tv-<版本>`）。普通 push / PR 不触发构建；
  发布说明优先取手动输入的 note，否则用上一 tag 到当前 tag 的提交标题；
  manifest 的 changelog 优先从上一个 Release 的 FPK 读取，避免仓库内基线过期；
- `scripts/build_fpk.py`：纯 Python 标准库构建器，复刻 `pack_fpk.py` + `fnpack.exe` 的组装/校验逻辑
  （版本、changelog 前缀、`manifest.checksum = md5(app.tgz)`、包内二进制一致性），可在 Linux Runner 上跑；
  FPK 外层输出为 **gzip 压缩 tar**（文件头 `1f8b08`，与本机 `fnpack.exe` 一致），裸 tar 无法在飞牛安装；
  本机的 `pack_fpk.py` 仍是手动出包入口，两者不会互相触发；
- 运行时资产不入库：先在本机执行 `python scripts/make_runtime_bundle.py` 生成
  `build/runtime-assets.tar.gz`，再手动上传到名为 `runtime-assets` 的 GitHub Release
  （`_fpk_work/app.tgz` 约 190MB，超过 GitHub 单文件 100MB 限制）。
  资产所在 tag / 仓库可用仓库变量 `RUNTIME_ASSET_TAG`、`RUNTIME_ASSET_REPO` 覆盖；
- 版本号：唯一来源是 `tools/version.txt`（写啥发啥），本机与 CI 统一读取，都只读不写回。
  `release.yml` 的 tag 仅作触发，必须与 `tools/version.txt` 一致，否则直接报错。
  **本地打包和 git 发布打包前，都必须先用 `scripts/version.py` 改到目标版本并提交。**

### 5.5 关键目录约定（运行时）

| 路径 | 内容 |
|---|---|
| `${TRIM_APPDEST}` | 应用安装目录：`bin/hdmi-tv`、`runtime/xorg`、`runtime/chrome`、`runtime/fonts`、`runtime/bin/amixer`、`lib/libvtopen.so`、`app.sock` |
| `${TRIM_PKGVAR}` | 持久化目录：`config.json`、`app.log`、`install.log`、`chrome-profile/`、`xorg/`（xorg.conf、Xauthority、xorg*.log）、`fontconfig/`、`logs/` |
| `/tmp/.X11-unix/X99` | 私有 X 显示（`:99`），避开系统已有 X 会话 |
| `127.0.0.1:9222` | Chromium DevTools 端点 |

## 六、配置项（`config.json`）

| 字段 | 默认 | 说明 |
|---|---|---|
| `targetUrl` | 空（自动用本机 IP:5666） | 投屏打开的地址 |
| `httpPort` / `httpsPort` / `useHttps` | 5666 / 5667 / false | 飞牛 Web 访问参数 |
| `resolution` / `refreshRate` | `1920x1080` / 60 | 输出分辨率；刷新率 0=显示器默认 |
| `scaleFactor` | 1.0 | 页面缩放：`1.0`=与电脑一致的桌面布局；`1.2~1.5`=电视字号优先，网站会切窄屏布局；通过设备像素比模拟实现 |
| `fullscreen` | true | Chromium 无界面全屏（`--kiosk`：不渲染工具栏/书签栏，鼠标移到顶部也不会浮出浏览器 UI；关掉则用普通窗口） |
| `username` / `password` / `autoLogin` | 空/空/true | 飞牛账号密码，自动登录 |
| `savedToken` / `savedTokenAt` | — | 登录令牌缓存（不参与面板展示） |
| `savedCookies` | — | 浏览器 Cookie 快照，启动时优先恢复；保活巡检自动写入，总览页「保存登录状态」可立即保存 |
| `remoteDevice` / `remoteGrab` | 空（自动识别）/ true | 遥控器设备与抓取 |
| `cursorSpeed` / `pointerSpeed` | 24 / 1.6 | 方向键每步像素 / 鼠标灵敏度倍数 |
| `audioEnabled` / `audioDevice` / `audioVolume` | true / `auto` / 100 | HDMI 声音开关、输出设备（auto=优先已连接 HDMI）、音量。设置页把这三项分两段：「音量 + 试听」拖动即生效并写回配置；开关与设备归「保存设置」管辖，运行中保存会自动重启投屏一次使其生效 |
| `autoStart` | false | 应用启动时自动开始投屏 |
| `keepAlive` | true | 页面异常时自动恢复 |
| `previewMode` | `auto` | 模拟预览：`auto` 未接 HDMI 时启用 / `on` 强制 / `off` 关闭 |
| `previewQuality` | `high` | 预览画质：`low` 省流（1/2 分辨率）/ `standard`（3/4）/ `high` 原分辨率 |
| `panelTheme` | `auto` | 控制面板主题：`auto` 跟随飞牛桌面 / `light` 固定浅色 / `dark` 固定深色 |
| `debug` | false | 输出 DEBUG 级日志 |
| `ignoreCertErrors` | false | 证书校验诊断（仅当前 CDP 会话）：排查 `ERR_CERT_AUTHORITY_INVALID` 时临时开启，不建议长期使用 |

## 七、排障要点

1. **「虚拟终端只能写不能读」（最常见）**：Debian 系 `/dev/tty1` 默认
   `crw--w---- root:tty`（0620），tty 组只有**写**权限，而 Xorg 需要 `O_RDWR`
   打开 VT。面板「一次性修复」卡片会给出一行 `sudo` 命令（等价 `_fpk_work/bin/fix-vt-perms.sh`）：
   把 `/dev/tty*` 放到 0660 并写 udev 规则固化；执行后面板点「重新检测」变绿即可。
2. **显卡设备**：`/dev/dri/card0` 属组没有读写权限时会失败，需运行用户属于 `video` 组
   （`_fpk_work/config/privilege` 已声明 `join-groups: video/tty/input`）。
3. **遥控器不可用**：需要 `input` 组（安装时自动 `usermod -aG input`）；系统没有
   input 组时需在面板设置里手动指定 `/dev/input/eventN`。
4. **启动失败时看什么**：面板「上次启动尝试」直接摊开 2 次 Xorg 尝试的结果与日志尾；
   完整日志在「日志」页——以文件列表形式展示全部 7 份日志（名称/大小/更新时间/查看/下载）。
   查看器带 **ERROR/WARN 级别着色**、级别与关键字过滤（浏览器/Xorg 是原生日志无级别标记，
   级别下拉自动禁用）、刷新与「下载全文」（`/api/logs?name=x&download=1` 流式回传，
   浏览器走下载对话框不占面板内存）；`?tail=NNN`（KB，8~2048）可临时调大回传量。
   **维护**：`app.log` 超过 8MB 由 logger 自动轮转保留一份 `.1`；`chrome/xorg/install`
   日志跨启动追加，守护进程启动时把超过 16MB 的归档为 `.1`——不会再无限增长。
5. **鼠标指针偏移**：1.0.11 已修复——虚拟光标红圈坐标除以根节点实际 zoom，
   与 CDP 真实点击落点重合；iframe 内坐标改用 clientX/Y + frame 偏移。
6. **核心键盘初始化失败（缺 xkbcomp）**：无头 NAS 上没装 `xkeyboard-config`，
   而包内 Xorg 启动时硬编码调用 `/usr/bin/xkbcomp`，找不到就 fatal
   （`sh: 1: /usr/bin/xkbcomp: not found` → `Failed to activate virtual core keyboard`）。
   1.0.17 起确定性修复：随包带来 Debian bookworm 真 xkbcomp（仅依赖包内已有的
   libX11 与随包的 libxkbfile.so.1），安装/升级期由 root 执行包内
   `runtime/xkbcomp/deploy.sh` 落地 `/usr/bin/xkbcomp` wrapper：优先用真 xkbcomp
   （xkb 数据同步到 `/usr/share/X11/xkb`、编译缓存 `/var/lib/xkb`）编译真实
   keymap，失败自动退化为最小 keymap 兜底。wrapper 带标识 `hdmi-tv-xkbcomp`，
   卸载按标识清除、绝不误删系统自带真 xkbcomp。1.0.16 及更早版本的
   `xorg.conf` `Extensions` 区禁用 `XKEYBOARD` 扩展保留（部分 Xorg 构建有效，
   对 bookworm 21.1.7 无效但无害）。本应用不发 X11 键盘输入（遥控/键鼠走
   `/dev/input/event*` + CDP 注入），keymap 内容对投屏无影响。若手动解锁：
   `sudo sh <应用目录>/runtime/xkbcomp/deploy.sh`。
   面板「环境自检」有 xkbcomp 检查项，「上次启动尝试」可归类出「核心键盘初始化失败」。
7. **点了「停止投屏」没反应、画面还在**（1.0.27 修复）：旧版 `Stop()` 会卡死在输入链路的
   `inputHub.stopAll()`——关闭监听器后，读协程把「被关闭」当成「设备被拔掉」，立刻重扫并
   把设备全部重新打开，`wg.Wait()` 永不返回，后面的 Chromium/Xorg 回收根本执行不到；
   生命周期脚本 15s 后 SIGKILL，Xorg/Chromium 因独立进程组成孤儿，继续占着 `:99` 和 `9222`。
   现在：输入链路先置 stopping 标志（读协程不再重扫）、所有等待都有超时上限、
   子进程整组 SIGTERM→SIGKILL 宽限 4s、`/api/stop` 立即回「停止中」并在后台回收；
   下次启动还会按 profile 目录清理残留 Chromium。旧版本上遇到时，可 `kill -9` 守护进程后
   手工清掉残留的 Xorg（`:99`）与 Chromium。
8. **画面右侧/底部被裁、比例和实际不一致**（1.0.37 修复）：旧版用 CSS `zoom` 缩放页面，
   `100vw/100vh` 仍按未缩放的视口计算、再整体放大——1.2 倍时满宽元素实际宽 120%，
   右边和下边各被裁掉约 17%~20%。现在改用 CDP 设备像素比模拟
   （`Emulation.setDeviceMetricsOverride`）：CSS 视口 = 物理像素 ÷ 缩放，`vw` 不再溢出、
   整屏铺满；`scaleFactor=1` 会清除模拟恢复原生渲染。
9. **接了 HDMI 仍然没有声音**：这条链路上有两层独立的根因，都要过了才出声——
   - **权限层（1.0.53 修复）**：`/dev/snd/*` 是 `root:audio 0660`，而运行用户 `hdmitv` 在
     1.0.52 及之前的 `config/privilege`/安装脚本里**根本没有加入 audio 组**——Chromium 连
     `controlC0` 都打不开，ALSA 配置写得再对也没用。1.0.53 起 `privilege` 带 `audio` 组，
     安装/升级回调还会幂等补组；已装环境手动执行 `sudo usermod -aG audio hdmitv` 后重启应用。
   - **配置层**：`ALSA_CONFIG_PATH` 是**替代**系统 `alsa.conf` 的语义（官方文档明确），一旦
     设置，系统配置里 `pcm.hw` 等基础定义全部丢失，`asound.conf` 中 `slave.pcm "hw:0,3"`
     会被当成未知 PCM，chrome.log 里表现为 `ALSA lib ... Unknown PCM hw:0,3` 与
     `PcmOpen: hdmiout, No such file or directory`。现在生成的 `asound.conf` 首行会
     include 系统主配置（`/usr/share/alsa/alsa.conf` 或 `/etc/alsa/alsa.conf`，存在才写）。
   - **同批加固**：自动选设备改为**按 device 匹配 ELD**（一张 HDMI 卡常有多个 PCM，只有接了
     显示器那个的 ELD 有效；旧逻辑只看「该卡有任一 ELD」，多 PCM 时会选错）；音量/静音对
     前 3 个控件都执行一遍（音量控件与 `Playback Switch` 常常是两个）。
   - **验证**：面板「环境自检」新增「声音输出」项（选中设备、ELD、`asound.conf` 是否 include、
     `/dev/snd` 权限）；点「播放测试音」后看 `app.log`，出现
     「测试音确认从 hw:N,M 输出（PCM state=RUNNING）」即端到端证据，出现
     「声卡 PCM 状态 … 不是 RUNNING」则声音没送到声卡。

## 八、模拟预览（未接 HDMI 时在前端看画面）

架构上渲染层（Chromium 渲染在 `:99`）与输出层（HDMI）是解耦的，没插 HDMI 时
Xorg 仍可起来，画面照样渲染。`xorg.conf` 会写入与 `resolution` 一致的 `Virtual W H`，
虚拟帧缓冲不再落到 Xorg 的小默认模式；面板「实际输出」也会按配置分辨率回显，并标注「模拟」。
`preview.go` + `previewws.go` 把这张画面推给面板：

- **原理**：预览循环按画质档位周期（默认 350ms）通过 CDP `Page.captureScreenshot` 截一帧，
  按帧哈希去重——画面静止时完全静默，动态时约 2~3fps（本机 unix socket 带宽无压力）。
- **画质档位**（`previewQuality`，面板「清晰度」下拉框可即时切换，无需重启预览）：
  `low` 省流 = 0.5 倍分辨率 + JPEG 45 + 900ms 周期；`standard` 标准 = 0.75 倍 + 62 + 550ms；
  `high` 高清（默认）= 原分辨率 + 82 + 350ms。降分辨率用 `clip.scale` 让 Chromium 原生缩图，
  不额外消耗 NAS CPU；远程/弱网建议省流，局域网看文字用高清。
- **协议**：`GET /api/preview/stream` 是手写服务端 WebSocket（RFC 6455 握手 + 二进制帧
  直推 JPEG，15s 文本心跳 `"tick"`）；`GET /api/preview` 返回
  `{active, hdmiConnected, reason, quality}` 状态。首个连接触发截图循环，末个连接断开时停止。
- **面板**：「画面预览」卡片显示 canvas 画面 + 帧率 + 「未接 HDMI」角标；
  遥控器/触控板操作走原有 `/api/input` 注入 CDP，**直接作用到预览画面上**，
  等效一台「软件电视」，适合开发联调、演示。预览里只显示页面内注入的那一个红圈
  （与 HDMI 输出同一个，圆心即点击落点）；操作指针后 1.5s 内截图周期临时降到 100ms，
  让红圈跟手，停手后回到画质档位周期。点击前会先发 `mouseMoved`，悬停才展开的菜单也能正常点。
- **会话自愈**：页面目标被替换会导致旧 CDP 会话失效（日志里是
  `-32000 Not attached to an active page`）。预览/指针/点击在下一次调用时检测到该错误，
  会自动重建连接并重新附加页面（3s 冷却，避免风暴）后重试一次；页面探测连续两次失败
  才会重新导航，不会把正在加载/登录的页面反复打断。
- **输出/截图/光标口径**：面板同时显示「输出分辨率 / 截图分辨率 · 视口」。输出来自
  `/api/status` 的 `display.screenW×screenH`，截图帧来自 `/api/preview` 的
  `frameW×frameH`，光标坐标用 CSS 视口 `viewW×viewH`。缩放 1.2 时后两者可能分别是
  1001×744 与 834×620；鼠标悬停帧率处还能看到截图/视口比。
  低/标准档用 `clip` 降分辨率时，裁剪坐标带上当前 `scrollX/scrollY`——`clip` 用文档坐标，
  页面滚动后若仍写 `0,0` 会采到视口外的空白，表现为「顶部被裁、光标却越界」。
- **预览与 HDMI 的差异**：预览是 CDP 截图，天然不含浏览器 UI 和 X 原生指针；HDMI 端是真实 Xorg 画面。
  为此启动时用 XFixes `HideCursor` 对 root 隐藏原生指针（页面脚本再注入 `cursor:none` 兜底），
  Chromium 用 `--kiosk` + `--disable-features=Translate,TranslateUI,...` + `--lang=zh-CN`
  去掉工具栏与翻译气泡。若电视上仍看到黑箭头或翻译图标，先查 `app.log` 里
  「已隐藏 X 原生鼠标指针 / 隐藏原生鼠标指针失败」两行。
- **物理鼠标 = 红圈**：原生箭头始终隐藏，红圈是唯一光标。物理鼠标的位移由 Xorg 自己驱动指针，
  本应用每 60ms 用 `QueryPointer` 读 X 指针坐标（屏幕像素 ÷ 页面缩放）把红圈挪到同一位置；
  不在 evdev 层累加，因为那样红圈按应用灵敏度走、X 指针按系统加速走，页面 hover 与红圈会错位。
  鼠标按键仍走 CDP 注入，落点正好是红圈。红圈静止 3 秒自动隐藏，任何操作（遥控器/触控板/鼠标）都会重新画出。
  启动时首次拿到视口尺寸会把 X 指针 `WarpPointer` 到红圈所在的画面中心——否则指针对从左上角起步，
  用户第一次动鼠标时红圈会「跳」过去而不是就地接管。
- **黑屏兜底**：CDP 偶发返回纯黑帧（页面尚未绘制/合成器未出图）时丢弃并短暂等待重取一次，
  不用黑帧覆盖上一帧好画面；日志按 5s 节流记「预览截图是黑屏」。
- **停止语义**：`POST /api/preview/stop` 清空服务端缓存帧与序号；`POST /api/preview/frame`
  只读帧、不再隐式启动截图循环，避免停止后的在飞轮询把预览复活。浏览器退出自停时同样清帧。
- **配置**：`previewMode`（`auto`/`on`/`off`，默认 `auto`）——`auto` 表示未检测到已连接
  HDMI 输出时才启用；`on` 强制启用；`off` 禁用。面板「模拟预览」下拉框可改。

## 九、1.0.11 版本要点（来自 manifest changelog）

修掉「鼠标箭头和点击落点对不上」：页面缩放（默认 1.2）给根节点加 `style.zoom`，
根节点里固定定位的虚拟光标跟着整体放大，用 `translate(x,y)` 画出来落在
`x×缩放、y×缩放`，而真实点击落点仍是 `x、y`，指针总是朝右下偏、偏的倍数正好
等于缩放系数。本版本：

- 画指针前先把根节点实际缩放系数除掉，红圈与落点完全重合；
- 子窗口（iframe）坐标换算从 screenX/Y 改为 clientX/Y 加 frame 偏移；
- 去掉指针的边界夹取，鼠标可以移出画面（面板指针坐标会跑到画面外），移回来即恢复。
