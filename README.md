# logitech-switcher (mxkeysd)

> **非 Logitech 官方项目**：本项目为第三方个人作品，与 Logitech 公司及其
> Logi 品牌无任何关联、赞助或认可。"Logitech""MX Keys""Logi"等名称与标志
> 均为其各自权利人的商标，仅在描述兼容目标时引用。详见下方"素材与商标"。

在多台主机之间自动切换 Logitech MX Keys 的 Easy-Switch 信道，使键盘始终跟随当前正在使用的设备。

典型场景：一台 Windows 游戏主机（连接有线鼠标）与一台 macOS 主机（使用触控板）共用同一把 MX Keys。当鼠标产生活动时，键盘自动切换到 Windows 主机；当触控板产生活动时，键盘自动切换回 macOS 主机。整个过程无需手动按压键盘上的信道按键。

## 项目状态

本项目为**个人项目**，作者仅在一个固定的双机环境（MX Keys + 有线鼠标 + 触控板）上进行了完整验证。代码公开以供学习、审计与自行构建，但**不提供针对其他设备组合的支持承诺**。详见下方"适用范围与限制"。

## 核心约束

HID++ 协议只能"推"不能"拉"：`setCurrentHost` 命令只能由键盘**当前所在**的主机发出。因此"鼠标活动 → 键盘切到 Windows"这一动作，实际上是由 macOS 上的代理进程把键盘推给 Windows 执行的。每台主机各部署一个代理进程，谁持有键盘谁负责执行切换。

这一物理约束决定了整体架构：切换请求由"想要键盘的一方"发起，由"当前持有键盘的一方"执行。

## 产出方式与权利声明

本项目为人机协作产物：人负责设计与验证，本地部署的大语言模型负责代码实现与迭代修复，并在本地双机环境中长期运行验证。

本项目不主张任何商业秘密或专利技术；代码按"现状"提供（详见 LICENSE）。若认为某部分侵犯您的权利，请提 GitHub Issues，会及时处理。

## 架构

### 拓扑

全对等（peer-to-peer），无中心服务器。希望获得键盘的主机向所有已知对端广播 `give` 请求，只有当前持有键盘的主机能够响应 `ack` 并执行切换。物理约束天然保证任一时刻只有一台主机持有键盘，因此不存在仲裁竞争。

### 成员发现

使用组播 `239.23.77.1:5357` 进行存在性通告（announce）。遵循 SSDP 纪律：节点主动自宣存在，收到 `who` 查询时才单播回应，避免组播风暴。发现完成后组播降级为低频自宣（带抖动），稳态下全部通信为点对点 TCP 长连接加事件驱动应答。

跨 VLAN 或组播不可用时，可在配置中写入静态 peer 地址作为兜底（见"配置"）。

### 仲裁

仲裁逻辑位于 `internal/arbitrate`，为纯函数加计时器，可独立测试。优先级规则：

- **触发器优先级**：触控板（100）高于鼠标（50）。
- **本地 recently-used 抑制**：若对端主机在冷却窗口内刚产生过本地触发，低优先级请求会被拒绝。
- **冷却**：切换后 1.5 秒内不再接受新的切换请求。
- **去抖**：仅在"空闲 ≥ 1 秒后的第一个活动边沿"触发，且要求非零位移（过滤游戏光标锁定产生的零位移报告）。
- **被动切换**：用户手动按压键盘实体键（键盘出现在某主机）视为最高优先级切换，短暂压制所有本地边沿以防回弹。
- **不对称规则**：触控板边沿无视冷却强制让出；鼠标边沿要求对端本地触发闲置 ≥ 1.5 秒。
- **热重试**：边沿只消耗一次——若请求被冷却或锁窗口拒绝，只要触发器仍在活动（样本间隔 ≤ 2×Idle），每 750 毫秒自动重发 `give`，用户停止活动即止。

### 认证

每一帧均携带 HMAC-SHA256(PSK) 签名与时间戳，防止重放攻击，并防止陌生人借由广播发现对主机发号施令。PSK（预共享密钥）在首次启动时随机生成，所有节点必须配置为同一密钥。

### 实现语言

Go，零第三方运行时依赖。Windows 侧为纯 Go 实现（RawInput + hid.dll syscall，无 cgo，可在 macOS/Linux 上交叉编译）；macOS 侧使用 cgo 调用 IOHIDManager，需要 Input Monitoring 授权。

## 协议

二进制帧（非 JSON），全部大端序：

```
"MXKY" | ver 1B | bodyLen 2B | body | HMAC-SHA256(psk)[:8]
body: type 1B | chan/trig/tcp/target/prio 各2B | on 1B | ts 8B | nonce 16B | nameLen+name | rLen+r
```

帧类型：`give` / `ack` / `reject` / `hello` / `kb` / `who` / `bye` / `ping`。

读取端按 magic + 长度 + HMAC 三重校验，对不上的字节逐个丢弃并在下一个 magic 处重新同步——垃圾帧只丢帧，绝不断开连接。`give` 以 1 毫秒频率持续重发直到收到 `ack`/`reject` 或拿到键盘（10 秒上限），重连也按 1 毫秒重试；nonce 去重保证对端收到一千遍也只执行一次切换。

## 适用范围与限制

### 已验证环境

- 键盘：Logitech MX Keys（Easy-Switch 三信道）
- 触发器：有线鼠标（Windows，RawInput）+ 触控板（macOS，MultitouchSupport）
- 拓扑：双机（N=2）

### 已知限制（物理定律级）

- **目标主机睡眠时无法接收切换**：键盘会停在或切向死信道，只能唤醒该主机或按键盘实体键回来。
- **BLE 切换约 1~2 秒**：期间键盘对新主机不可用（HID 重关联），代理会等待"键盘出现在本机枚举"确认，失败重试一次。
- **同网段要求**：跨 VLAN 时组播发现失效，需使用 `[[peers]]` 静态兜底。

### 未验证 / 不支持

- **其他键盘型号**：仅 MX Keys 经过验证。其他 Logitech 键盘（MX Master、K 系列等）的 HID++ 行为可能不同，未做适配与测试。
- **其他触发器设备**：触发器通过通用输入 API（RawInput / MultitouchSupport）读取，理论上任意鼠标/触控板可用，但除上述两类外未做验证。
- **N > 2 拓扑**：设计上支持多节点，但仅在双机环境下测试过。
- **Linux**：macOS 侧依赖 IOHIDManager，Windows 侧依赖 hid.dll，Linux 支持未实现。

### 所需权限

**macOS**：
- **Input Monitoring（输入监控，TCC）**：读取触控板活动作为切换触发源。
  首次启动时系统弹窗请求，需手动允许；授权绑定到 .app 本体（从终端运行
  诊断命令会记给终端 App，见"排障"）。
- **HID 设备访问**：通过 IOHIDManager 枚举键盘并发送 HID++ setCurrentHost
  报告（随 Input Monitoring 一并授权，无独立弹窗）。
- **登录项**：通过 SMAppService 注册开机自启（可在托盘菜单关闭）。
- **网络**：组播 UDP 5357（成员发现）+ TCP 5358（节点间命令通道），
  仅局域网内，无对外连接。

**Windows**：
- **RawInput**：通过消息窗口读取鼠标活动作为触发源（系统级 API，无需
  特殊授权）。
- **HID 访问**：通过 hid.dll（HidD_SetOutputReport）发送 HID++ 切换报告，
  免管理员权限。
- **计划任务**：更新脚本安装一个用户级 keepalive 任务（每分钟检查进程
  存活），无需管理员权限。
- **网络**：同上，仅局域网。

### 误报与安全信任

- **二进制未签名/自签名**：Windows 上可能触发 SmartScreen 警告或防病毒
  软件（含 Windows Defender）启发式告警——Go 编译的 syscall 密集型常驻
  程序是常见误报对象。缓解：自行从源码构建、校验哈希后添加信任，或
  在防病毒软件中排除安装目录。
- **macOS Gatekeeper**：从网络下载的二进制带 quarantine 属性，首次运行
  需右键打开或 `xattr -d com.apple.quarantine`。自行构建无此问题。
- **网络行为透明**：本软件**无任何遥测、云端或对外连接**，全部流量限于
  局域网内节点间通信（组播发现 + TCP 命令通道），可用防火墙审计。
- **通信安全**：帧级 HMAC-SHA256(PSK) 认证 + 时间戳防重放，但实现**未经
  第三方安全审计**，请勿在不可信网络环境（公共 Wi-Fi 等）中使用。

## 构建

```sh
# macOS（需 Xcode Command Line Tools，cgo）
go build ./cmd/mxkeysd

# Windows（任何机器均可，无 cgo）
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o mxkeysd.exe ./cmd/mxkeysd
```

## 安装

### macOS

标准 `.app`，全程无需 sudo：

```sh
./scripts/install-macos.sh
```

脚本编译 `mxkeysd.app` → 拷入 `/Applications` → 自动打开。第一次启动时系统会弹出「mxkeysd 想要接收来自其他 App 的输入」，点击**允许**即完成授权；app 随即通过 SMAppService 注册登录项。菜单栏图标实时显示信道与键盘归属，下拉菜单可开关开机自启、查看 peer 在线状态、重新弹出授权、打开日志、退出。

首次运行自动生成配置（含随机 PSK），需将该 PSK 同步到 Windows 机器。

```sh
scripts/tcc-mac.sh status         # 查看 app 实测权限 + 最近日志
scripts/tcc-mac.sh grant          # 重新打开 app（触发授权弹窗）
scripts/tcc-mac.sh revoke         # tccutil 按 bundle id 撤回授权
scripts/install-macos.sh --uninstall
```

> 注意：从终端运行 `-probe`/`-grant` 的授权会记给终端 App（TCC 责任进程归因），与 app 本体的授权互不相干——正式授权只认从 Finder/登录项启动的 app。

### Windows

单个 exe，免安装免管理员：

```sh
./scripts/build-exe-windows.sh        # 在 macOS/Linux 上交叉编译
```

将 `out/mxkeysd.exe` 拷贝到 Windows 直接**双击**：无控制台黑框（GUI 子系统），常驻托盘，图标/菜单与 macOS 版一致（信道、键盘归属、Peers、开机自启开关）。首次运行自动生成配置（随机 PSK）到 `%LOCALAPPDATA%\mxkeysd\config.toml`，日志同目录。开机自启 = 托盘勾选「Launch at login」（schtasks ONLOGON）。

### 配置同步

两端 `psk` 必须一致（首次启动自动生成，把两边抄成同一个）。组播不通时（日志出现 `announce failed`）两边配置加静态 peer：

```toml
[[peers]]
host = "对端 IP"
port = 5358
```

`channel = -1` 时若键盘当前在本机则自动探测 Easy-Switch 信道，否则显式写 0/1/2（0=F1）。

诊断用 `mxkeysd-cli.exe -probe`（在 cmd 里运行，控制台版；GUI 版 exe 从 cmd 启动不附着控制台，stdout 丢弃）。

## 配置

配置文件位置：

- macOS：`~/Library/Application Support/mxkeysd/config.toml`
- Windows：`%LOCALAPPDATA%\mxkeysd\config.toml`

字段说明见 `config.example.toml`。核心字段：

| 字段 | 说明 |
|---|---|
| `name` | 本机唯一名字（日志/仲裁中标识身份） |
| `channel` | 本机对应的 Easy-Switch 信道（0-based，0=F1）；`-1` 为启动时自动探测 |
| `trigger` | `mouse`（任意鼠标活动，优先级低）或 `trackpad`（触控板，优先级高） |
| `psk` | 认证密钥，所有节点必须一致；生成：`openssl rand -hex 16` |
| `device_name` | 键盘 HID 产品名匹配子串（默认 `MX KEYS`） |
| `[[peers]]` | 静态 peer 兜底（同网段时不需要，组播自动发现） |

## 排障

- 日志出现 `IOHIDManagerOpen kr=0xe00002e2` = 输入监控未授权给 app：运行 `scripts/tcc-mac.sh status` 查看实测状态；若曾 denied，先 `scripts/tcc-mac.sh revoke` 再 `open /Applications/mxkeysd.app` 重新弹窗。重编译 app 后 ad-hoc cdhash 会变，授权需要重新点击一次「允许」。
- 日志出现 `push failed err="SetReport kr=0xe00002cd"` = 设备句柄未打开：要么输入监控没授权（看启动行 `input-monitoring tcc state`，非 0 即未授权/被拒），要么 BLE 键盘重连后句柄失效——当前构建会在每次收发前显式 `IOHIDDeviceOpen`，重启 daemon 即可恢复，无需重启电脑。
- 从终端跑的 `-probe` 授权记给终端 App（TCC 责任进程），与 app 无关。
- 日志路径：macOS `~/Library/Application Support/mxkeysd/mxkeysd.log`；Windows `%LOCALAPPDATA%\mxkeysd\mxkeysd.log`。
- 旧「root LaunchDaemon」形态残留会占用 tcp 5358 导致 app 起不来：`./scripts/install-macos.sh` 开头会自动检测并引导清理（仅此一次要密码）。
- 键盘不动：看日志里 `give requested / rejected / yielding` 链条断在哪一环。`not-holding` = 没人持有（对方睡了/信道错了），`local-recent` = 对方 1.5 秒内有人在用，`cooldown` = 刚切过。

## 素材与商标

本项目的应用图标（`cmd/mxkeysd/assets/` 下的 `mxkeysd.icns`、`mxkeysd.ico`、
`tray.png` 及 `icon.iconset/`）使用了 Logitech 的品牌标志图形，由 `scripts/mkicon`
将标志合成到深色圆角背景上生成。

**为什么使用该标志**：本项目专门针对 Logitech MX Keys 这款键盘适配，该标志
既是 MX Keys 的品牌标识，也能让使用者在菜单栏/托盘中快速辨认出"这是控制
MX Keys 切换的工具"，本地使用辨识度较高。

**商标归属与处理**："Logitech""MX Keys""Logi" 名称及标志均为 Logitech 国际
公司的商标。本项目仅作描述性、指示性使用（说明兼容目标），不暗示赞助或
认可，不主张任何权利。若权利人认为项目名称或图标构成侵权，请通过 GitHub
Issues 联系，将**及时更名并/或移除替换相关素材**。

另有 `assets/` 目录存放品牌素材源文件（`brand-mark.svg`、`brand-mark-white.svg`、
`brand-mark-1024.png`、`tray-64.png`），**均不被代码引用**，已在 `.gitignore`
中排除、不随仓库分发，仅供本地构建参考。`scripts/mkicon` 以 `brand-mark-1024.png`
为输入合成上述应用图标。

## 许可

本项目采用 [Apache License 2.0](LICENSE) 许可，按"现状"提供，不作任何明示或暗示的担保。图标涉及的 Logitech 商标不在授权范围内（详见"素材与商标"）。
