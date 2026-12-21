# SJTU Pan WebDAV for Tailscale devices

Each device runs one local `dav` process. It requests a short-lived grant from the central `authd` service over Tailscale HTTPS and transfers files directly to and from SJTU Pan and its object storage. All authorized devices access **the same personal space**.

Replace `https://authd.example.ts.net:8443` throughout with the HTTPS origin from the service operator. Keep the port. Use the DNS name so the certificate matches.

| Setting | Value |
| --- | --- |
| Tailscale device owner | The login configured on the server |
| Authentication service for `dav` | `https://authd.example.ts.net:8443` |
| WebDAV URL for apps on this device | `http://127.0.0.1:8766/` |
| WebDAV vendor | `other` |
| WebDAV username and password | Leave both empty |

## 1. Connect the device

Connect Tailscale using the authorized owner account. Use an untagged device so Tailscale Serve can supply the user identity. Open [the sign-in page](https://authd.example.ts.net:8443/_auth) in a browser. If it shows **已连接个人空间**, continue. If a QR code appears, have the owner scan it with 交我办 and confirm using the original jAccount.

The server keeps the long-lived login. Never copy session files, cookies or tokens into a client configuration. The device must also reach `pan.sjtu.edu.cn` and the SJTU object storage hosts directly.

## 2. Run the local bridge

On Linux, macOS or Windows, install Go 1.26 or newer and put its binary installation directory on `PATH` (usually `$HOME/go/bin` on Linux and macOS or `$HOME\go\bin` in PowerShell). Install the client once, then start it in a terminal. These commands also work in PowerShell.

```sh
go install github.com/ChrAlpha/sjtu-pan-authd@f874057
sjtu-pan-authd dav https://authd.example.ts.net:8443
```

Keep this process running while using WebDAV. After a reboot, rerun the second command. For unattended jobs, launch that command at sign-in or under a local service manager before starting rclone. Use the origin alone, without `/_auth`.

**Any process on this device that can reach the loopback port can read, overwrite and delete files.** Use a trusted device and keep port 8766 private. A phone or other client that cannot run the bridge cannot use the central login URL as a WebDAV share.

## 3. Configure and verify WebDAV

For a WebDAV app, use the table above. With rclone installed, open a second terminal and run this read-only test before saving any configuration.

```sh
rclone lsf :webdav: --webdav-url http://127.0.0.1:8766/ --webdav-vendor other --max-depth 1
```

A successful command lists the root entries and exits with code 0. An empty space produces no entries. This check exercises the login, the local bridge and the Pan directory API. Keep the listing private.

To save a remote, check `rclone listremotes` first. Choose another name if `sjtu-pan:` already exists. Use the chosen name in all commands below. Run the create command once per device.

```sh
rclone config create sjtu-pan webdav url http://127.0.0.1:8766/ vendor other
rclone lsf sjtu-pan: --max-depth 1
```

Use `sjtu-pan:` as the remote root. To preview a download of one folder, replace `Documents` with an existing folder and run the following command. Remove `--dry-run` only after checking the destination. Copy can overwrite files at the same path. Sync can also delete destination files.

```sh
rclone copy "sjtu-pan:Documents" "./SJTU-Documents" --dry-run
```

## Troubleshooting and removal

Check the central session without displaying a token. On Windows use `curl.exe` in place of `curl` and `NUL` in place of `/dev/null`.

```sh
curl -sS -o /dev/null -w '%{http_code}\n' https://authd.example.ts.net:8443/_auth/status
```

| Symptom | What to check |
| --- | --- |
| Status 204 | The central session is ready. Run the rclone listing to verify this device's direct Pan access. |
| Status 401 | Open the sign-in page and renew the login. Retry the listing. |
| Status 403 | Check the device owner and tags in Tailscale. Tailnet membership alone does not grant access. |
| Timeout or certificate error | Check Tailscale connectivity, DNS and the full HTTPS origin including the port. Keep TLS verification enabled. |
| Connection refused on 8766 | Start `dav` on the same machine and in the same network namespace as the app. |
| WebDAV 502 | Check the central status first. If it is 204, check local DNS, proxy routing and connectivity to Pan and object storage. |
| Large uploads fail | Check local temporary disk space. Uploads without a known length are buffered on this device. |

Stop transfers before pressing Ctrl+C in the bridge terminal. If you created the remote above, `rclone config delete sjtu-pan` removes only that local configuration. Other devices and cloud files are unaffected.
