# sjtu-pan-authd

通过 WebDAV 访问[交大云盘](https://pan.sjtu.edu.cn/)的个人空间，方便用 rclone 备份和同步文件。

用交我办扫码登录一次，多台设备就能共用登录状态。每台设备直连云盘传输文件，登录服务负责鉴权和协调双向同步。

| 子命令 | 在哪里运行 | 做什么 |
| --- | --- | --- |
| `authd` | 一台常在线的可信设备 | 保存登录状态，按需续期，向授权设备提供短期令牌和同步锁 |
| `dav` | 每台需要访问云盘的设备 | 获取短期令牌，在本机提供 WebDAV 服务，直接与云盘和对象存储传输文件 |
| `bisync` | 每台需要同步文档的设备 | 临时启动本机 WebDAV 桥，调用 rclone 同步一次后退出 |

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
