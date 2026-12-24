# sjtu-pan-authd

通过 WebDAV 访问[交大云盘](https://pan.sjtu.edu.cn/)的个人空间，方便用 rclone 备份和同步文件。

用交我办扫码登录一次，多台设备就能共用登录状态。每台设备直连云盘传输文件，登录服务负责鉴权和协调双向同步。

| 子命令 | 在哪里运行 | 做什么 |
| --- | --- | --- |
| `authd` | 一台常在线的可信设备 | 保存登录状态，按需续期，向授权设备提供短期令牌和同步锁 |
| `dav` | 每台需要访问云盘的设备 | 获取短期令牌，在本机提供 WebDAV 服务，直接与云盘和对象存储传输文件 |
| `bisync` | 每台需要同步文档的设备 | 临时启动本机 WebDAV 桥，调用 rclone 同步一次后退出 |
| `watch` / `status` | Windows 或 macOS 客户端 | [自动同步普通根和加密子目录](#统一目录自动同步)或查看最近结果 |

可以在[单台电脑上运行](#单机使用)，也可以[通过 Tailscale 共用登录](#多台设备通过-tailscale-共用登录)。只需要离线编辑和[按需双向同步](#按需双向同步)时，登录后直接使用 `bisync` 即可。

## 安装

需要 Go 1.26 或更高版本。将 Go 的可执行文件安装目录加入 `PATH`，然后在每台设备上执行以下命令。

```sh
go install github.com/ChrAlpha/sjtu-pan-authd@latest
sjtu-pan-authd --help
```

## 单机使用

在第一个终端启动登录服务。

```sh
sjtu-pan-authd authd
```

打开 [http://127.0.0.1:8765/_auth](http://127.0.0.1:8765/_auth)，用交我办扫码并在手机上确认。页面显示「已连接个人空间」后，可以关闭网页。

如需让其他应用访问 WebDAV，在第二个终端启动 `dav`。使用期间保持两个进程运行。

```sh
sjtu-pan-authd dav
```

## 多台设备通过 Tailscale 共用登录

如果已经部署了 `authd`，直接[配置客户端](#配置客户端)即可。

### 部署登录服务

在一台常在线的设备上启动 `authd`，把 `alice@example.com` 换成获准访问云盘的 **Tailscale 登录名**。如果先前在这台设备上启动了单机模式，请先停止原来的 `authd`。

```sh
sjtu-pan-authd authd alice@example.com
```

在同一台设备的另一个终端运行 [Tailscale Serve](https://tailscale.com/docs/features/tailscale-serve)，通过 Tailnet 提供 HTTPS 访问。

```sh
tailscale serve --bg --https=8443 http://127.0.0.1:8765
```

记下 Serve 输出的 HTTPS 地址。假设地址是 `https://authd.example.ts.net:8443`，在授权设备上打开 `https://authd.example.ts.net:8443/_auth`，按页面提示扫码。已经登录时可以直接使用。

### 配置客户端

在每台客户端上使用获准的 Tailscale 账号连接 Tailnet。所有授权设备都能读写同一个个人空间。带有 Tailscale 标签的设备无法通过这项用户身份检查。

把示例地址换成 Serve 输出的实际地址，保留端口，省略 `/_auth`。需要常驻 WebDAV 服务时运行下面的命令。

```sh
sjtu-pan-authd dav https://authd.example.ts.net:8443
```

使用 WebDAV 期间，保持 `dav` 运行。每台客户端都需要能直接访问 `pan.sjtu.edu.cn` 和交大云盘的对象存储。上面的 HTTPS 地址不提供文件访问。

## 统一目录自动同步

适合一个普通根目录加若干**已有密文**的子目录。Windows 和 macOS 都要安装 rclone 1.76.1，并使用相同版本的客户端。下载本仓库源码，在仓库根目录用 `go build -o sjtu-pan-authd .` 构建，Windows 输出名用 `sjtu-pan-authd.exe`。把程序、rclone 和配置放在同步树外的固定位置，程序目录加入用户 PATH。首次使用先按[迁移和回滚](#迁移和回滚)操作。

复制 [sync.example.toml](sync.example.toml) 到用户私有目录，替换本地绝对路径和 authd 地址。macOS 例如 `/Users/example/Sync`，Windows 使用 TOML 单引号保留反斜杠。云端路径相对个人空间，分隔符用 `/`。本机 authd 可省略 `authd_url`。

| 示例位置 | 云端和本机的处理 |
| --- | --- |
| 根文件、PCDoc、Rime、以后新增的普通目录 | 一对普通 [bisync](https://rclone.org/bisync/) 根，按相同相对路径双向同步 |
| Recovery | 本机明文，云端为 `Sync/Recovery` 中原有的 [rclone crypt](https://rclone.org/crypt/) 文件，每个加密目录独立建清单 |
| Recovery-previous-* | 保留历史副本。普通区在两端自动排除，大小写变体也排除 |

每个 `[[encrypted]]` 写一个路径和一个独立的凭据引用，至少一项。路径用实际大小写和 Unicode 拼写，不允许绝对路径、通配符、重复、嵌套或规范化后相同的目录。额外的 `exclude` 只支持根级名称和末尾的 `*`。普通阶段用根锚定的 [过滤规则](https://rclone.org/filtering/) 和 `--ignore-case`，还限制临时 DAV 请求范围。即使漏写历史规则也会排除历史副本，未声明的 Recovery 同样保留。树内的符号链接、junction、重解析点和多硬链接文件会阻断同步。外部应用指向树内的链接可保留。

**保护取决于位置。** 主动把一份文件复制到普通区，该副本就会按普通文件上传。不要直接改名或跨区移动。客户端会核对本地目录身份、已有文件身份、个人空间、映射和过滤文件。已登记的目录及重叠路径即使丢失 TOML，也不能用本程序的位置参数命令绕开。该登记只在同一个系统用户的状态目录内有效。应用配置、清单、重建备份、系统临时文件和缓存都应在树外，并由当前用户独占。清单含文件名，加密阶段的本地备份也是明文。

### 凭据准备

- **Windows** 用当前用户 [DPAPI](https://learn.microsoft.com/en-us/windows/win32/api/dpapi/nf-dpapi-cryptprotectdata) 解封。`sjtu-pan-recovery` 对应现有 `%LOCALAPPDATA%\SJTU-Pan-Tools\Recovery\Recovery.dpapi`。其他引用对应 `%LOCALAPPDATA%\SJTU-Pan-Tools\Credentials\<引用>.dpapi`。支持原 64 字节格式和 `SJTU-Recovery-rclone-manual-v1` JSON 密封格式。前者将前后各 32 字节分别转成大写十六进制文本作为口令和盐。只读取已准备好的密封文件。
- **macOS** 在“钥匙串访问”的登录钥匙串中新建两个通用密码项目，名称均为 `sjtu-pan-authd`。账户分别填引用名和引用名加 `.salt`。用安全的本地输入方式分别录入相同的主口令和独立盐，保留大小写。先在前台验证访问权限。Windows 密封文件仅限原设备和用户。
- 引用使用小写英文字母、数字、下划线或短横线，以字母或数字开头。口令和盐都必需。程序用标准文件名加密、目录名加密、base32 编码和内容加密。清除继承的 `RCLONE_*`，只给对应 crypt 子进程注入所需设置。请勿在 TOML、命令行、日志或工单中放入原值或可逆混淆值。本机须可信，同一用户的其他进程可能读取子进程环境。

### 操作和状态

以下在配置所在目录演示。登录任务自行解析绝对路径。前台 `watch` 可用 Ctrl+C 停止。

```sh
sjtu-pan-authd bisync --config sync.toml --dry-run
sjtu-pan-authd bisync --config sync.toml
sjtu-pan-authd status --config sync.toml
sjtu-pan-authd watch --config sync.toml
```

- 首次预演会模拟新基线。首次正式运行须显式 `--resync`。预演使用独立临时清单，可更新本机校验缓存，保留已发布的清单和双方文件。预演只按配置顺序报告数量，避免输出私密文件名。第 0 阶段是普通区，其余依次对应加密目录。`Upload`、`Download`、`Conflict`、`Delete` 是内容差异计数。重建时同名差异按云端优先处理。具体文件须在本机安全核对。
- `watch` 启动即同步，约每秒扫一次本地元数据，默认稳定 10 秒后同步，连续写入最多等待 60 秒。默认每 5 分钟补扫远端，睡眠唤醒后检查逾期任务。扫描不依赖事件队列。写回和同步中的编辑合并为一次补跑。补跑期间的新变化、大小和时间都未变的编辑最迟在下一次内容轮询检查。修改调度时间后重启进程。
- 每轮持本机锁和同一 authd 的 WebSocket 锁。忙碌时手动命令返回非零。断网、服务忙、断锁或传输故障从 5 秒起指数退避，最长 5 分钟。身份、路径和清单问题需人工复核。错误合并通知，`status` 返回最近尝试、各阶段结果、上次成功和计划重试时间。后台收到相同错误只通知一次。凭据或解密失败时，边界可信的其他阶段仍可执行，整轮报告部分失败。目录丢失、身份变化、映射或规则失配时整轮停止。
- 锁只约束同一 authd 上的受管任务。网页、普通 DAV、直接运行的 rclone、旧 Recovery 脚本及其他 authd 不受约束。网络分区要到心跳失败才能识别，已提交的写入不会撤销。可用时核对云端目录的 inode 和创建时间，缺少时依赖个人空间、精确路径、标记和上次已验证的密文记录。并发外部写入或相同内容的整树替换无法获得存储端隔离。目录调整前先暂停各端。客户端在扫描时记录受保护文件和目录的身份，凭据不可用也保留记录。两次扫描之间新建又移出的文件、跨卷复制后删除原件等操作无法和主动复制可靠区分。
- 双方离线修改同一文件时云端保留原名，本机另存 `笔记.local1.md` 等编号副本。加密区两份都经 crypt。默认删除阈值为 0。确需传播删除或改名，先分端备份，再用 `bisync --config sync.toml --dry-run --max-delete 10` 预演，仅在核对全部删除后移除 `--dry-run`。示例 10 为每端允许的百分比。后台不会放宽阈值、强行覆盖或重建清单。
- 普通区复用大小、CRC64 和完整传输得到的 MD5。加密区先核对原始对象和解密列表，回读标记。只有密文路径和缓存的密文 MD5 与之前一致时才复用明文 SHA-256。缺少 CRC64 时重新读取。初始化、`--verify`、加密区有变化并完成传输时会全量校验该区，实际 bisync 还会下载计算哈希。大目录先评估流量和本地扫描开销。只读深检用 `bisync --config sync.toml --dry-run --verify`。

### 登录自启动

先完成手动验收，退出前台 watch。**install 和 resume 会立即启动并允许同步写入**。安装前用相同配置预演和检查状态。暂停和卸载前等状态离开 `running`。登录任务不保存凭据。

Windows 用 PowerShell 在仓库根目录构建无控制台的后台程序，和命令行程序放在同一个固定的 PATH 目录中。rclone 也须在登录时的持久 PATH 中。任务名为 `SJTU Pan Watch <当前用户 SID>`，以当前用户交互式登录权限运行。先构建并放好两个程序，再从仓库执行安装脚本，把示例配置路径换成实际路径。

```powershell
go build -o sjtu-pan-authd.exe .
go build -ldflags=-H=windowsgui -o sjtu-pan-watch.exe .
.\scripts\watch.ps1 install C:\Example\sync.toml
```

macOS 使用当前用户的 `~/Library/LaunchAgents/io.github.ChrAlpha.sjtu-pan-authd.watch.plist`。从已配置程序和 rclone 的 PATH 的终端运行。

```sh
./scripts/watch.sh install /Users/example/Config/sync.toml
```

| 操作 | Windows PowerShell | macOS |
| --- | --- | --- |
| 暂停及禁用登录启动 | `.\scripts\watch.ps1 pause` | `./scripts/watch.sh pause` |
| 恢复并立即运行 | `.\scripts\watch.ps1 resume` | `./scripts/watch.sh resume` |
| 移除本次登录任务，保留配置和数据 | `.\scripts\watch.ps1 uninstall` | `./scripts/watch.sh uninstall` |

### 迁移和回滚

1. **冻结旧写入。** 各设备暂停旧云盘任务和网页写入。独立备份两端数据、旧程序、配置、密封文件及旧清单。Windows 旧普通清单在 `%APPDATA%\sjtu-pan-authd\bisync`，旧 Recovery 的 `state`、`last-ok.json` 在旧脚本目录。保留原 `Rime Sync` 和 `WeaselDeployer.exe /sync`，文件同步不会导入输入法词库。
2. **先收敛差异。** 用旧客户端和旧清单的独立副本重新预演 PCDoc、Rime。特别核对本地待上传的词库。用原有清单正常同步，或分别保存双方版本再人工复核。用原兼容工具只读核验 Recovery 的密文、解密路径、数量、标记和内容。任何一项异常都停止，保留历史密文和原凭据。
3. **核准新根。** 确认两端根和加密目录真实存在。分别在普通根顶层准备空文件 `RCLONE_TEST`，核对原 PCDoc 和 Rime 子目录标记。每台新设备第一次预演前，也要在本地预先放好和云端相对路径完全相同的所有嵌套标记，例如 `PCDoc/RCLONE_TEST` 和 `Rime/RCLONE_TEST`，等待首次同步下载这些标记会被访问检查拦截。每个加密目录两端的明文视图也必须有自己的根级标记。云端加密标记必须已通过原 crypt 写入。不能用子目录标记代替根标记，也不要向密文目录上传明文标记。
4. **先预演。** 运行 `sjtu-pan-authd bisync --config sync.toml --dry-run --resync --verify`。确认排除范围、各阶段数量、冲突和备份，特别核对尚未上传的同名文件。**正式建基线**仅在核准后执行 `sjtu-pan-authd bisync --config sync.toml --resync --verify`。该操作会写入两端，云端同名版本优先，替换的本地文件进入各阶段独立备份。全程使用过滤后的新清单。不要把旧入口换成整根裸跑 `--resync`。重建清单不会轮换密钥或主动重加密旧数据。
5. **逐台接入。** Windows 新状态在 `%APPDATA%\sjtu-pan-authd\managed`，macOS 在 `~/Library/Application Support/sjtu-pan-authd/managed`。其中 `roots/<配置路径摘要>/` 保存映射、过滤文件、受保护对象身份记录 `protected.json`、各阶段原子检查点 `stage-N.json` 和 `backups-N/`。先单机检查状态和备份，再验证两轮自动运行和另一设备的反向下载，核对密文未重传后再停用旧入口。每台机器独立建基线。
6. **中断和恢复。** 暂停自启动，备份当前两端和状态。检查身份、目录、规则及各阶段结果，恢复原配置、映射和目录后先普通预演。若仅清单损坏，核对差异后按第 4 步显式重建。不要删除锁、清空密文、补建同名空目录或生成替代口令。增删保护目录、迁移位置或明文转加密需停机，分端保全、核对旧明文残留并在隔离的新用户状态下重新审批整套映射。
7. **回滚。** 执行对应的 `pause` 和 `uninstall`，保留新旧状态、日志和备份。逐项核对切换后两端新增或更新的内容，先收敛或分别备份。用原版客户端和旧清单副本在隔离用户配置下预演，确认兼容后才恢复旧程序和任务。过期清单不能直接运行。新增加的普通目录恢复旧入口后需另行保全，已写入的数据需按备份逐项恢复。

## 按需双向同步

在 Windows 和 macOS 上安装 [rclone](https://rclone.org/)，确保终端能运行 `rclone version`（实测 1.76.1）。更新并重启共用的 `authd`，所有设备都指向同一个实例。`bisync` 自己在随机回环端口启动 WebDAV，无需另开 `dav` 或配置 rclone remote。单机使用时省略下面的 HTTPS 地址。

1. 先备份重要资料。准备本机目录 `./PCDoc` 和个人空间内的 `Documents/PCDoc`。在**两个目录的顶层**各放一个没有扩展名的空文件 `RCLONE_TEST`，可以通过云盘网页上传。不要把整个用户目录或程序配置目录用于同步。
2. 每台设备第一次使用这对目录时，先预览。核对路径和变更后再执行第二行。Windows PowerShell 和 macOS 终端使用相同的命令。

```sh
sjtu-pan-authd bisync --dry-run --resync "./PCDoc" "Documents/PCDoc" https://authd.example.ts.net:8443
sjtu-pan-authd bisync --resync "./PCDoc" "Documents/PCDoc" https://authd.example.ts.net:8443
```

**`--resync` 会重建清单**，把单端独有的文件补到另一端。同名内容不同时云端优先，被替换的本地文件移到终端打印的独立备份目录。每次重建都使用新目录，请自行核对并清理备份。

平时可以离线编辑。联网后在编辑过的设备上执行同步，再到另一台设备执行同一条命令。保持本地路径、云端相对路径不变。

```sh
sjtu-pan-authd bisync "./PCDoc" "Documents/PCDoc" https://authd.example.ts.net:8443
```

- **两边都改了同一个文件**时，云端版本保留原名 `笔记.md`，本地版本另存为 `笔记.local1.md` 等编号副本并同步。先同步的设备再运行一次即可取回副本。
- **删除和重命名**默认会触发 `--max-delete 0` 保护。确实要传播时，先加 `--dry-run --max-delete 30` 核对，再去掉 `--dry-run`。这里的 30 是允许每一端删除的最大百分比（0–100），会放行范围内的所有删除，按实际情况尽量调低。误删时暂停其他设备，从备份或云盘回收站恢复。
- **另一台设备正在同步**时，本次直接退出，等对方结束再试。锁覆盖扫描和传输，断锁后会停止本次任务。网络中断的检测有延迟，已完成的写入不会回滚。不要同时通过网页、普通 `dav`、手动 `rclone bisync` 或其他 `authd` 写入同一目录。
- **异常退出**后先检查两端目录、标记文件和网络，再重试普通命令。rclone 本地锁可能需约 2 分钟过期。刚初始化就中断时，可能还没有可恢复的上一轮清单。如果重试仍提示缺少清单，先备份两端，按上面的步骤预览和执行 `--resync`。它会重新复制单端独有的文件，包括另一端已删除的文件。重建后检查备份目录，找回需要保留的本地修改。

同步按大小和内容校验值比较，能识别大小、时间都没变的修改。桥在完整下载或确认上传时计算 MD5，按个人空间、文件大小和云端 CRC64 在本机缓存。命中后无需为了比对再下载正文。首次运行、缺少 CRC64 或未命中时仍会下载计算，预览和重建也可能多次读取文件。

同步清单和重建备份位于系统用户配置目录下的 `sjtu-pan-authd/bisync`。本地同步目录包含本程序的配置目录时，任务会在连接前停止。系统缓存目录下的 `sjtu-pan-authd/md5` 可以清除。如果缓存位置在同步范围内，本次同步会停用缓存。

## 连接 WebDAV

单机和多机使用相同的客户端配置。**WebDAV 客户端始终连接本机的 `dav`**。

| 配置项 | 值 |
| --- | --- |
| 地址 | `http://127.0.0.1:8766/` |
| 类型 | WebDAV |
| 服务商（rclone vendor） | `other` |
| 用户名、密码 | 均留空 |

安装 [rclone](https://rclone.org/) 后，可以先用下面的命令列出根目录。此操作只读，无需保存配置。

```sh
rclone lsf :webdav: --webdav-url http://127.0.0.1:8766/ --webdav-vendor other --max-depth 1
```

确认能列出目录后，可以保存为 `sjtu-pan:`。如果已有同名配置，请换一个名称。

```sh
rclone config create sjtu-pan webdav url http://127.0.0.1:8766/ vendor other
rclone lsf sjtu-pan: --max-depth 1
```

## 使用注意事项

- **只在可信设备上运行。** 能连接 `dav` 或 `bisync` 回环端口的本机进程都能读取、覆盖和删除云盘文件。请勿将这些端口转发给其他设备。
- **保护登录凭据。** `authd` 启动时会打印会话文件路径。请勿分享或同步这个文件。自动续期失败时，回到 `/_auth` 用原 jAccount 重新扫码即可。
- **留意本机临时空间。** 如果客户端没有提供上传文件的大小，`dav` 会先将整个文件写入本机临时目录。
- **同步前先预览。** `rclone sync` 可能删除目标端多余的文件。建议先加上 `--dry-run` 核对变更。
- **关闭共享入口。** 在运行 Serve 的设备上执行 `tailscale serve --https=8443 off`。客户端已缓存的短期令牌在过期前仍可能有效。

更多客户端配置和故障排查见 [WebDAV 接入说明（英文）](HANDOFF.md)。

## 许可证

[MIT](LICENSE)
