# SJTU Pan WebDAV for Tailscale devices

Each device uses a local WebDAV bridge on demand with `bisync`, during scheduled rounds with `watch`, or continuously with `dav`. For a managed root with encrypted subtrees see the [configuration, migration and rollback guide](README.md#统一目录自动同步). The positional examples below apply only to unmanaged folders. It requests a short-lived grant from the central `authd` service over Tailscale HTTPS and transfers files directly to and from SJTU Pan and its object storage. All authorized devices access **the same personal space**.

Replace `https://authd.example.ts.net:8443` throughout with the HTTPS origin from the service operator. Keep the port. Use the DNS name so the certificate matches.

| Setting | Value |
| --- | --- |
| Tailscale device owner | The login configured on the server |
| Authentication service for `dav` and `bisync` | `https://authd.example.ts.net:8443` |
| WebDAV URL for apps while `dav` is running | `http://127.0.0.1:8766/` |
| WebDAV vendor | `other` |
| WebDAV username and password | Leave both empty |

## 1. Connect the device

Connect Tailscale using the authorized owner account. Use an untagged device so Tailscale Serve can supply the user identity. Open [the sign-in page](https://authd.example.ts.net:8443/_auth) in a browser. If it shows **已连接个人空间**, continue. If a QR code appears, have the owner scan it with 交我办 and confirm using the original jAccount.

The server keeps the long-lived login. Never copy session files, cookies or tokens into a client configuration. The device must also reach `pan.sjtu.edu.cn` and the SJTU object storage hosts directly.

## 2. Install the client

On Linux, macOS or Windows, install Go 1.26 or newer and put its binary installation directory on `PATH` (usually `$HOME/go/bin` on Linux and macOS or `$HOME\go\bin` in PowerShell). Install or update the client on each device. These commands also work in PowerShell.

```sh
go install github.com/ChrAlpha/sjtu-pan-authd@latest
sjtu-pan-authd --help
```

**Any local process that can reach an active bridge can read, overwrite and delete files.** Use a trusted device and keep all loopback ports private. The central login URL cannot be used as a WebDAV share.

## 3. Sync a working folder on demand

Install [rclone](https://rclone.org/) on `PATH` (tested with 1.76.1). Use the same updated, running `authd` for every device. The `bisync` command starts a temporary bridge on a random loopback port, runs rclone once and exits. It ignores your rclone configuration and `RCLONE_*` variables. Skip section 4 if you only need this mode.

Back up important files. Create a dedicated local folder and a folder in the personal space. Place an empty file named `RCLONE_TEST` with no extension at the top of **each** folder. You can upload the cloud marker through the web UI. Avoid syncing your home or the application configuration directory. Use a relative Pan path with forward slashes.

On each device, preview the initial merge, review the changes, then run the second command. **Resync prefers cloud files on name collisions.** It moves replaced local files to a fresh backup directory printed on stderr. Check and retain these copies until you no longer need them. Files present on just one side are copied to the other, including previously deleted files.

```sh
sjtu-pan-authd bisync --dry-run --resync "./PCDoc" "Documents/PCDoc" https://authd.example.ts.net:8443
sjtu-pan-authd bisync --resync "./PCDoc" "Documents/PCDoc" https://authd.example.ts.net:8443
```

For routine syncs, keep the same paths and omit `--resync`. Local files remain usable offline. Run this on the edited device, then on the other device.

```sh
sjtu-pan-authd bisync "./PCDoc" "Documents/PCDoc" https://authd.example.ts.net:8443
```

- If both versions change, the cloud version keeps its name and rclone syncs a numbered local copy such as `notes.local1.md`. Run again on the first device to pick it up.
- Deletions, including the removal involved in a rename, normally stop the run. To approve them for one run, add `--dry-run --max-delete 30`, inspect **all** proposed changes, then remove `--dry-run`. Choose the lowest suitable percentage per side (0–100, default 0). Stop syncing and restore accidental deletions from a backup or the Pan recycle bin.
- The server admits one managed run at a time, including previews. Retry after the other job exits. Lock loss cancels the job, but detection can lag and completed writes remain. Avoid concurrent writes from the web UI, plain WebDAV, manual rclone jobs or a separate `authd`.
- The bridge computes MD5 during complete downloads and confirmed uploads. It reuses results for matching size and CRC64 in the same personal space. Rclone compares size and checksum to detect edits with unchanged size and timestamps. It downloads files with unknown hashes even during previews and may read them more than once.
- Keep the listings and resync backups under `sjtu-pan-authd/bisync` in the user configuration directory private. The command rejects a local folder containing the application configuration directory. The disposable `sjtu-pan-authd/md5` cache under the user cache directory is disabled if it would be written inside the synced folder.

## 4. Run a persistent bridge for WebDAV apps

```sh
sjtu-pan-authd dav https://authd.example.ts.net:8443
```

Keep this process running while using WebDAV. After a reboot, rerun the `dav` command. For unattended jobs, launch it at sign-in or under a local service manager before starting rclone. Use the origin alone, without `/_auth`.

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
| Bisync lock denied or lost | Check that `authd` was updated and restarted, the identity is authorized, and the HTTPS proxy supports WebSocket upgrades. Check both folders before retrying. A stale local rclone lock may take about two minutes to expire. |
| Access test failed or listings missing | Verify both folders and their `RCLONE_TEST` files. Retry normally first. After an interruption just after initialization, rclone may have no prior listings to recover. If listings are still missing, back up both sides, preview and resync, then check the printed backup directory for any unsynced local edits. |
| WebDAV 502 | Check the central status first. If it is 204, check local DNS, proxy routing and connectivity to Pan and object storage. |
| Large uploads fail | Check local temporary disk space. Uploads without a known length are buffered on this device. |

Stop transfers before pressing Ctrl+C in the bridge terminal. If you created the remote above, `rclone config delete sjtu-pan` removes only that local configuration. Other devices and cloud files are unaffected.
