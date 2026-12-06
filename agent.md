# AGENT.md — fn-hdmi-tv 工程协作指南

> 面向 AI 助手与开发协作者。修改代码前请先读完本文件；细节以 `README.md` 为准。

## 1. 项目是什么

- 飞牛 fnOS「HDMI 投屏」应用（`.fpk` 包名 `hdmi-tv`）的**可编译 Go 源码复原工程**。
- 功能：把 fnOS Web 主界面通过「自带 Xorg + Chromium 运行时」投到 HDMI 电视/显示器；
  用 USB/蓝牙遥控器当电视遥控（方向键移动虚拟光标、确认键点击、返回键后退）；
  声音默认走 HDMI；内置 iframe 控制面板（网关前缀 `/app/hdmi-tv`，20 个 API 路由 + 模拟预览）。
- 约束：**纯 Go 标准库，零第三方依赖**（`go.mod` 只有 module + go 1.23）。
  新增代码**不得引入第三方模块**；手写 WebSocket/CDP/X11 协议客户端。

## 2. 构建与校验（必须全绿才算完成）

```powershell
# Windows（本机开发环境）
$env:GOOS='linux'; $env:GOARCH='amd64'; $env:CGO_ENABLED='0'
go build -o bin/hdmi-tv ./cmd/hdmi-tv
go build ./...          # 全量编译通过
go vet ./...             # 通过
gofmt -l ./cmd ./internal   # 无输出
```

目标平台是 Linux amd64（fnOS 底层 Debian），交叉编译，`CGO_ENABLED=0`。
`go run` 本机（Windows）跑不起来，代码里大量 `/dev/*`、evdev ioctl、ALSA 操作。

## 3. 目录结构与职责

| 路径 | 说明 | 修改时的注意 |
|---|---|---|
| `cmd/hdmi-tv/` | 守护进程入口。两种模式：守护模式（`--app-dest/--var-dir/--tmp-dir`）与向导模式（`--apply-install-config`，写完配置即退出） | 保持两种模式的 CLI 契约不变，`_fpk_work/cmd/*` 脚本依赖它 |
| `internal/session/` | 投屏会话编排核心（`Manager`），链路：prepareDisplay→startXorg→startChrome→attachCDP→loginNow→startInput→prepareAudio→startKeepalive | 各文件职责见 README 三节表格；改 `launch.go`/`keepalive.go` 时注意 1.0.11 zoom 修复与 1.0.17 xkbcomp 兜底逻辑 |
| `internal/` 其余 | `logger` 分级日志、`config` config.json、`audio` ALSA/ELD、`cdp` 手写 WebSocket+CDP、`fnos` 飞牛登录（md5+nonce+SignAuthx）、`remote` evdev 遥控、`x11` 裸 X11+RandR、`web` 控制面板（unix socket + 内嵌 `panel.html`） | `web` 的 API 路由与 `panel.html` 前端约定成对，改路由必须同步前端 |
| `_fpk_work/` | **唯一权威打包源**：`manifest`、生命周期脚本 `cmd/`、`config/privilege`、`wizard/`、`ui/`、图标、二进制 `bin/hdmi-tv`、`app.tgz`、`runtime/`（Xorg/Chromium/字体/amixer）、`runtime_xkbcomp/`（1.0.17 真 xkbcomp 全套 + `deploy.sh`） | `pack_fpk.py` 与 `scripts/build_fpk.py` 都直接读它；更新脚本/运行时内容时**只改这里**。历史参考副本 `fpk/` 已删除 |
| `_fpk_src/hdmi-tv/` | `pack_fpk.py` 组装出的 fnpack 源目录，**每次打包会被删掉重建** | 不要手工改，改动放 `_fpk_work` |
| `dist/` | 发布产物 `hdmi-tv_<版本>_x86.fpk`，旧版本全部保留 | 不要删旧版本；它只提供 changelog 历史基线，**不决定版本号**（版本唯一来源 = `tools/version.txt`，当前 `1.0.69`） |
| `tools/fnpack.exe` | 官方 fnpack 1.2.3，打包用 | 保持可用；`pack_fpk.py` 依赖它 |
| `tools/note*.txt` | 出包说明**临时文件**（长中文经 cmd 传参会被截断时才写，用完即删） | 已加入 `.gitignore`，不要入库；changelog 历史从 dist 旧包或 `tools/changelog.txt` 读，不依赖这些文件 |
| `scripts/version.py` | 版本维护 CLI：`show` / `bump [patch\|minor\|major]` / `set X.Y.Z` / `check` | **每次打包前**用它把版本改到目标值（本地打包与 git 发布打包都要）；打包脚本只读不写回 |

## 4. 出包流程（唯一推荐方式）

> **只有用户明确说「打包 / 出包 / 构建新版本」时才执行出包。**
> 日常改代码只跑编译校验（`go build ./...` + `go vet ./...` + `gofmt -l`），
> 不要自动递增版本、不要生成 dist 包、不要写 note 文件。

```powershell
# 0) 打包前先升级版本（本地打包和 git 发布打包都要）：
python scripts/version.py bump
# 1) 短说明直接传参：
python pack_fpk.py "一句话说明"
# 长中文说明经 cmd 传参会被引号截断，写临时文件传路径（用完删掉，不入库）：
python pack_fpk.py tools/note_tmp.txt
```

脚本固化的五步：读 `tools/version.txt`（只读不写回）→ `go build` 交叉编译 → 按原包布局组装 `_fpk_src`（manifest 升版并前插 changelog，历史从 dist 累积）→ `fnpack build` 出包 → 校验（版本号/MD5/包内二进制大小一致）后发布到 `dist/`。

规则：
- **任何打包配置——生命周期脚本（`cmd/`）、`manifest`、图标（`ICON*.PNG`）、
  `config/privilege`、`wizard/`、`ui/`——只改 `_fpk_work/`。** `fpk/` 历史副本已删除，
  `_fpk_src/hdmi-tv/` 每次打包会被清空重建、`dist/` 是产物，都不要直接改；
- **版本唯一来源是 `tools/version.txt`（写啥发啥）**：本机 `pack_fpk.py` 与 CI
  `scripts/build_fpk.py` 共用 `scripts/version_util.py` 的 `read_release_version()` /
  打包前由开发者用 `scripts/version.py` 手动升级到目标版本，**打包脚本只读不写回**。
  `dist/` 只提供 changelog 历史基线，**不参与版本决定**；CI `release.yml` 的 tag 仅作触发，
  版本必须与 version.txt 一致否则报错。**不要在任一脚本另写版本号逻辑或加 `--version` 覆盖**；
  出包前若 dist 已有同版本会直接拒绝；升级用 `python scripts/version.py bump [minor|major]`；
- changelog 前缀「`<版本>：`」由脚本自动加，note 里**不要自带**；
- note 结尾的句号脚本会处理；
- 校验失败脚本会 `sys.exit`，包不会进 dist，**不得手动绕过**；
- 若往包里加新运行时文件，参考 1.0.17 xkbcomp 的做法（`_fpk_work/runtime_xkbcomp/` + 在 `assemble()` 里并入 `app/runtime/`）。
- **卸载保留数据约定**：`_fpk_work/wizard/uninstall` 的 `wizard_delete_data` 默认必须是字符串 `"false"`；
  `uninstall_callback` 只在值等于 `"true"` 时清理 `TRIM_PKGVAR`/`TRIM_PKGHOME`。
  安装向导 `wizard/install` 中的 `wizard_keep_config` 默认 `"true"`：已有 `config.json` 时保留旧配置；
  只有用户选择「使用向导值重新配置」（值为 `"false"`）才应用账号/密码/分辨率/缩放/自动启动。
  三个向导/脚本分支必须联动，不能只加向导不加 `install_callback` 判断。

## 4.1 GitHub Actions 自动构建 / 发布

- 唯一工作流：`.github/workflows/release.yml`（`build-fpk.yml` 已删，避免 push/PR 触发构建）。
  配套 `scripts/build_fpk.py`、`scripts/make_runtime_bundle.py`、`tools/changelog.txt`、`tools/version.txt`、`.gitignore`。
- **本机约定不变**：只有用户明确说「打包 / 出包」才跑 `pack_fpk.py`；CI 只在打 tag 时构建，
  不等价于「助手擅自打包」。
- `scripts/build_fpk.py` 不依赖 Windows `fnpack.exe`，可在 Linux Runner 构建：
  逐项复刻版本/changelog/`checksum=md5(app.tgz)`/包内二进制大小校验；产物同级写 `.sha256`。
  **FPK 外层必须是 gzip 压缩 tar（文件头 `1f8b08`，与 `fnpack.exe` 一致）**，
  裸 tar 会被飞牛判为「不是有效的 fpk 文件」；改打包代码后务必验证文件头。
- GitHub 仓库必须先手动创建 `runtime-assets` Release 并上传 `runtime-assets.tar.gz`
  （本机 `python scripts/make_runtime_bundle.py` 生成，`app.tgz` 约 190MB 超过单文件限制，不能入库）。
  可用仓库变量 `RUNTIME_ASSET_TAG` / `RUNTIME_ASSET_REPO` 指向别的 tag/仓库。
- `release.yml` 由 `vX.Y.Z` tag 或手动输入 tag 触发，版本号以 tag 为准（须与 version.txt 一致）；
  一次构建后同时创建/更新 Release 上传 `.fpk`/`.sha256`，并把同一份文件上传为 Actions 产物。
  changelog 基线优先从上一版 Release 的 FPK manifest 读，发布说明取手动 note 或 `git log`。
- 改 FPK 组装逻辑时，本机 `pack_fpk.py` 与 CI `scripts/build_fpk.py` 必须同步；
  两处都改完再做一次同版本对照构建（版本、changelog、校验和、包内二进制大小）。

## 5. 代码约定

- Go 1.23，module `fnos-hdmi`；只 import 标准库；
- `gofmt` 必须干净；错误信息用中文，日志分级用 `internal/logger`；
- 子进程统一走 `session/proc.go` 的封装（启动、存活探测、SIGTERM→SIGKILL 整组回收），不要裸 `exec.Command`；
- 运行时路径一律经 `session.Paths`（AppDest/VarDir/TmpDir），默认值取自 `TRIM_*` 环境变量，不要写死 `/var/apps/...`；
- `config.json` 字段与默认值见 README 六节；新增字段要给默认值并处理旧配置缺失的情况（向导合并语义：空值保留旧值）；
- 面板前端 `panel.html` 是内嵌单文件：顶部 sticky 导航 + Tab（总览/操控/预览/诊断/设置/日志），当前页放 `location.hash`，新增功能按此风格扩展；
- API 白名单读日志等接口有路径穿越防护，新增文件读取接口必须同样防护。

## 6. 已知坑（改动前先读）

1. **VT 权限**（最常见启动失败）：Debian 系 `/dev/tty*` 默认 0620 只有写权限，Xorg 需 `O_RDWR`；
   修复 = `fix-vt-perms.sh` 逻辑（0660 + udev 规则）。改启动链路时别依赖「tty 可读」。
2. **缺 xkbcomp**（1.0.17 起解决）：无头 NAS 没 `xkeyboard-config`，包内 Xorg 硬编码调 `/usr/bin/xkbcomp`；
   依赖 `_fpk_work/runtime_xkbcomp/deploy.sh` 在 root 期落地 wrapper（带标识 `hdmi-tv-xkbcomp`，卸载按标识清除）。
   不要删 wrapper 标识逻辑。
3. **指针 zoom 偏移**（1.0.11 修复）：虚拟光标坐标要除以根节点实际 zoom；iframe 内用 clientX/Y + frame 偏移。
   改 `pointer.go`/`keymap.go`/`keepalive.go` 注入 JS 时保持该修复。
4. 权限：privilege `run-as: root`（飞牛官方支持的 root 模式；username/groupname 保持 hdmitv 作为数据身份，**绝不能写成 root**，否则安装器创建已存在用户报错）。root 下设备/TTY/声卡权限不受限；回退 package 模式时靠 `join-groups video/tty/audio/input` 与终端权限修复兜底。Xorg 日志路径按身份分流：root 传 `-logfile` 固定到 `xorg/xorgN.log`（该选项仅 root 可用），非 root 读 Xorg 默认 `$HOME/.local/share/xorg/Xorg.99.log`（stderr 非 tty 不镜像到 stdout，stdout 重定向抓不到详细日志）；root 运行 Chromium 必须带 `--no-sandbox`。
5. 启动失败排障入口：面板「上次启动尝试」（2 次 Xorg 尝试 + 日志尾）与「日志」卡片（xorg/xorg1/xorg2/chrome/daemon/app/install）。

## 7. 常用检查清单（改动完成后）

- [ ] `GOOS=linux GOARCH=amd64 CGO_ENABLED=0`：`go build ./...` + `go vet ./...` 通过，`gofmt -l` 无输出
- [ ] 未引入 `go.mod` 之外的依赖
- [ ] 涉及 `_fpk_work/cmd` 脚本接口的改动已核对生命周期脚本
- [ ] 出包前：先 `python scripts/version.py bump` 升级版本，再 `python pack_fpk.py "说明"` 成功且 dist 校验通过
- [ ] README 若与现状不符，同步更新
