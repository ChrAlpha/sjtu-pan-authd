# sjtu-pan-authd

通过 WebDAV 访问[交大云盘](https://pan.sjtu.edu.cn/)的个人空间，方便用 rclone 备份和同步文件。

用交我办扫码登录一次，多台设备就能共用登录状态。每台设备直连云盘传输文件，登录服务只负责鉴权。

| 子命令 | 在哪里运行 | 做什么 |
| --- | --- | --- |
| `authd` | 一台常在线的可信设备 | 保存登录状态，按需续期，向授权设备提供短期令牌 |
| `dav` | 每台需要访问云盘的设备 | 获取短期令牌，在本机提供 WebDAV 服务，直接与云盘和对象存储传输文件 |

两个子命令都包含在 `sjtu-pan-authd` 里。可以在[单台电脑上运行](#单机使用)，也可以[通过 Tailscale 共用登录](#多台设备通过-tailscale-共用登录)。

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

在第二个终端启动 WebDAV 服务。使用期间保持两个进程运行。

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

把示例地址换成 Serve 输出的实际地址，保留端口，省略 `/_auth`。

```sh
sjtu-pan-authd dav https://authd.example.ts.net:8443
```

使用 WebDAV 期间，保持 `dav` 运行。每台客户端都需要能直接访问 `pan.sjtu.edu.cn` 和交大云盘的对象存储。上面的 HTTPS 地址只提供鉴权，无法运行 `dav` 的设备不能直接用它访问文件。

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

- **只在可信设备上运行。** 能连接 `127.0.0.1:8766` 的本机进程都能读取、覆盖和删除云盘文件。请勿将这个端口转发给其他设备。
- **保护登录凭据。** `authd` 启动时会打印会话文件路径。请勿分享或同步这个文件。自动续期失败时，回到 `/_auth` 用原 jAccount 重新扫码即可。
- **留意本机临时空间。** 如果客户端没有提供上传文件的大小，`dav` 会先将整个文件写入本机临时目录。
- **同步前先预览。** `rclone sync` 可能删除目标端多余的文件。建议先加上 `--dry-run` 核对变更。
- **关闭共享入口。** 在运行 Serve 的设备上执行 `tailscale serve --https=8443 off`。客户端已缓存的短期令牌在过期前仍可能有效。

更多客户端配置和故障排查见 [WebDAV 接入说明（英文）](HANDOFF.md)。

## 许可证

[MIT](LICENSE)
