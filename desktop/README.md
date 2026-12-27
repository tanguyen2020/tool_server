# Server Dashboard (desktop)

A desktop app for monitoring many Debian + Docker servers over **SSH, with no agent to install**.
Built with Go + Wails; the plain-JS UI is embedded in a single `.exe` (~12 MB) and uses the WebView2 runtime that ships with Windows 10/11.

## Features

- **Overview** in three views, switched with *Cards / List / Host map*: compact cards of equal height (issues on one line with "+N"),
  a dense sortable list (one row per server: status, CPU / RAM / fullest disk, load, uptime, containers, issues),
  or a **host map** (one tile per server filled green → red by CPU, RAM, fullest disk or load per core; hover for details).
  The app connects to a server **when you open it**; the others show *Not connected*. Closing its tab stops the monitoring after about
  4 minutes, and the SSH connection closes once nothing uses it (terminal, log, port forward, transfer, backup, clone).
  Turn on **Always monitor** (right-click a server, or its form) for the ones to watch from the start of the app, with alerts and history
  even while their tab is closed.
  With no server yet it shows a short welcome with *Add server* and *Import from file*; servers still connecting show
  placeholder bars until their first metrics arrive.
  Sort by *Problems first* (unreachable servers, alerts, container issues, expiring certificates, then reboot / updates),
  name, CPU, RAM, disk or load; group by group; the stat tiles (Online, Unreachable, Need attention, Reboot required)
  filter the list. The choices are saved in settings.json, like the other view preferences.
- **Tabs, one per opened server** (like a browser): Overview is always the first tab; click a server card to open/switch,
  Ctrl+Click, middle click or right-click → *Open in new tab* to open it in the background. Each tab keeps its own sub-tab,
  time range, filters, scroll position and log panel (log streams keep running in hidden tabs). Tabs show a status dot
  and a count of alerts/container issues; hidden tabs don't render. Ctrl+Tab / Ctrl+Shift+Tab, Ctrl+W, Ctrl+1…9;
  at most 10 server tabs (the least recently used one without terminals closes). Closing a tab that has open terminals
  asks first. Every start begins with the Overview tab only, in a maximized window.
- **Server page** with an always-visible summary (CPU, RAM, fullest disk, containers), a **Refresh** button that collects
  new metrics at once (shows *Refreshing…*, then *✓ Updated* and highlights the updated time) and three tabs:
  **Server**, **Containers** (the table, for day-to-day operations) and **Container metrics** (charts and Docker disk usage).
- **Servers:** online/offline; CPU split into user / system / I/O wait / steal; load average vs core count; memory used / cache / available,
  swap activity and OOM kills; disk I/O (throughput, IOPS, latency and utilization per disk); disk space and inode usage; network; per-core CPU;
  **pressure stall (PSI)** for CPU / memory / I/O (`/proc/pressure`, Linux 4.20+); **disk latency** (ms per request) and
  **utilization** of the busiest disk; **TCP connections** (open and TIME_WAIT, `/proc/net/sockstat`); **disk space over time**;
  charts with a time picker: **Past 30 minutes · Live** (5-second samples) or **1 hour / 6 hours / 1 day / 7 days** from the on-disk history.
- **History** stored in `%AppData%\ServerDashboard\history.db` (bbolt): 1-minute averages, kept 7 days, survives restarts.
  Data is only recorded while the app is running; gaps show as breaks in the charts.
- **Disk full forecast:** a straight-line trend of each mount over the last 3 days (needs 6 h of history) says how fast
  it grows and when it will be full (*Full in ~6 days · growing 4.5 GiB/day* under each disk). Below 7 days the server page
  shows a warning and a notification is sent (checked hourly, at most once a day per disk).
- **Maintenance** (checked hourly): reboot required (newer kernel installed or `/var/run/reboot-required`), pending updates
  and security updates (`apt-get -s`, read-only), age of the package lists. Shown on the server card and the Server tab.
- **Reboot server** (`⏻ Reboot` in the server header, right-click a server card, or *Reboot now…* when a reboot is required):
  asks first, then runs `systemctl reboot` as root or through passwordless `sudo -n` (otherwise it explains what is missing).
  The server shows as **Rebooting…** (no "unreachable" or "container stopped" alerts meanwhile) until it answers with a fresh
  uptime; then one notification says how long it took and lists the containers that were running before but did not start
  again. No answer within 15 minutes raises an alert. The maintenance check runs again right after the reboot.
- **Top processes** (on demand): busiest processes measured over 1 second with `top`, mapped to their container.
- **Docker disk usage** (on demand): `docker system df` on the Docker tab.
- **Threshold alerts** (button *Alerts*): CPU, memory and I/O wait sustained above a threshold, disk or inode usage above a threshold,
  and OOM kills. Defaults: 90 / 90 / 90 / 30% sustained for 5 minutes; an alert resolves 5 points below its threshold.
- **Container CPU** is shown as % of the whole server (0–100, like the server CPU; Docker itself reports % of one
  core, up to 100 × cores); hover a value to see the cores in use.
- **Container metrics (Grafana style):** CPU, **CPU throttling** (% of time slices held back by `--cpus`, from cgroup
  `cpu.stat`), memory, **memory vs limit** (% of `--memory`; 100% = OOM kill; containers with a limit only), **network** (total / received / sent) and **disk I/O** (total / read / write)
  per container over time, with a sortable Last / Max / Min legend; the 8 largest series get a color, the rest are gray context lines;
  hover or click a line/row to highlight it; optional **grouping by compose project**. Network and disk numbers come from exact
  counters (`/proc/<pid>/net/dev`, cgroup v2 `io.stat`), falling back to `docker stats`; host-network containers are excluded from network.
- **Container events timeline:** start, restart, stop, exit (with exit code), OOM kill and health changes from `docker events`,
  stored 7 days, listed on the Container metrics tab and drawn as markers on every chart (red = exit with an error, OOM, unhealthy).
- **Postgres Backup & Restore tab** (button *Postgres Backup & Restore*, or right-click a postgres container → *Postgres: back up or copy database…*;
  the new-job form on the left with searchable lists, every job as a live card on the right, several at once, details on demand;
  tick several databases to copy or back up them in one go, or pick several backup files to restore, each with its own card
  (the destination name of each can be changed;
  backups go to one folder, one file each); *Start* asks how many databases run at a time (the others wait as Queued)
  and the number of backup and restore workers per database, suggested from the CPU cores):
  **copy** one database to another server, **back up** to a file on this computer (`.pgbackup.tar`) or **restore** a file
  (also `pg_dump -Fc` files and tars of `pg_dump -Fd` folders). Runs in the database containers (`docker exec`), so the tools
  always match the server version: `pg_dump -Fd -j N` (N = half the CPU cores by default, at most 8, so the server stays responsive) with zstd/lz4 (PostgreSQL 16+) or gzip, the folder streamed as tar through
  this computer (the servers never need to reach each other), then `pg_restore -j N` with more `maintenance_work_mem`
  and `synchronous_commit=off`. As soon as both ends are chosen, the app checks whether the target can log in to the source
  database by itself (the source server's own addresses, private ones first, then its SSH address, with the port publishing
  the container's 5432; the server's identity must match the source) and then ticks *The servers can reach each other*:
  pg_dump runs in the target container and reads the source over the network, its login passed through SSH stdin into a
  temporary pgpass file, so nothing goes through this computer. Unticking or ticking by hand overrides the check. Logs in with the container's own `POSTGRES_USER` / `POSTGRES_PASSWORD`. A preflight checks
  logins, versions, free space and an existing target (stop, keep it renamed, or replace it only once the new copy is complete).
  **Backup files are protected:** every file ends with `sd-checksums.sha256` (the SHA-256 of each file inside) and gets a
  `<file>.sha256` next to it (the SHA-256 of the whole file, `sha256sum -c` works); *Encrypt the backup file* encrypts it with
  a passphrase using [age](https://age-encryption.org) (`.pgbackup.tar.age`, authenticated, `age -d` opens it without this app).
  A restore decrypts and checks everything while uploading and stops before pg_restore if anything is damaged; *Verify* (on a
  backup card or a chosen file) reads a whole file and reports. The passphrase is never stored in the job history; it can be
  remembered on this computer (DPAPI, like the server passwords).
  **Owners, permissions and roles** (advanced options): owned by the destination login (default), kept as on the source,
  or kept with the **missing roles created**: the roles that own objects or hold privileges in the database, their members
  and the roles they belong to, with attributes, memberships, role settings and password hashes (when the source login is a
  superuser). Roles that already exist are never changed. The database also gets its owner, privileges, settings
  (`ALTER DATABASE … SET`, `ALTER ROLE … IN DATABASE … SET`), connection limit and comment back, which pg_dump leaves out.
  Backups always carry these in `sd-backup.json`, so a restore can create the roles too.
  Live progress per step (back up, transfer, restore data, indexes) with speed and time left, the tables being copied
  (from `pg_dump -v` / `pg_restore -v` and `pg_stat_progress_copy` on PostgreSQL 14+), then ANALYZE and an optional exact
  row-count comparison. Nothing is left behind: the backup files on the source go as soon as they are transferred, those
  on the target as soon as pg_restore is done, and the database is restored as `<name>_sdnew_<id>` and renamed only once
  complete. Cancel or a failure stops the processes on both servers and removes the temporary files and that database. If the
  app is killed mid-job, the next job on the same container removes those leftovers (jobs still running, from any computer,
  are recognised by a heartbeat file and kept). Finished jobs are kept in `pgjobs.json` (last 50). End-to-end test: `PGDB_IT=1 go test ./internal/pgdb -run Integration`.
- **Clone tab** (button *Clone* in the left menu, or *Clone to server…* on a server's Containers tab): copy containers started
  with `docker run` from one server to another, edit them on the way, and start them there. **1 Choose** the servers and
  containers; **2 Edit**: the settings are read with `docker inspect` (only the variables set for the container, not the
  image's), then edited *by container* (name on the target, image, variables, published ports), *by value* (each distinct
  value once, most used first: changing it changes it everywhere) or with *find and replace* across every container and
  config file. **Config files** are edited too: `.env` and `.json` files mounted into the containers (`appsettings.json`,
  shown as `ConnectionStrings:Default`-style keys and edited in place, comments and layout kept), `.env` files in mounted
  folders, and `.env` files given to `docker run --env-file` (Docker keeps only the variables, so the file is found by
  matching them, in the container's own folder first; editing it changes the container's variables). Renamed containers
  keep their old name as a network alias. Every edit is a change in a list (undo one, save the list as a **profile**,
  encrypted, to apply again next time). **3 Check** the target: name clashes (skip or replace), ports in use, missing
  mounted paths, CPU architecture, which images and config files it already has. **Images** are pulled, or **copied from
  the source** (`docker save | gzip | docker load` through this computer, by image ID so the target gets the build the
  source runs: no registry login needed), or taken as they are on the target. **Mounted files and folders** the target
  lacks (`traefik.yml`, a `nginx` folder, `/docker-data/redis`…) and the data of **new named volumes** are copied from the
  source too, each one ticked by default with its size: `tar | tar` through this computer, compressed, owners (numeric),
  modes and the folders above them kept as on the source; unpacked into a private folder and moved into place when
  complete, so a failed copy leaves nothing half done, and nothing already on the target is overwritten. When one fails,
  no container is created. **4 Deploy**: the script runs detached on the
  target (`nohup`, values in private env files, never on a command line) with live progress per phase and per container,
  then checks after 10 seconds that each one keeps running and shows the last lines of the log of one that exited or
  restarts. Cancel, retry the failed ones, or go back and edit.
- **Containers:** state, **health**, status with **exit code meaning**, published ports, CPU and RAM with 30-minute trend lines,
  **restart count** (with restart-loop detection: 3+ restarts in 10 minutes), net/block I/O; quick filters All / Running / Stopped /
  **Issues** (unhealthy, restart loop, restarting, abnormal exit); sortable columns; grouping by compose project; Start / Stop / Restart;
  **Remove** (`docker rm`, after a confirmation; image and volumes are kept) for stopped containers, and right-click a row
  for every action including *Stop and remove…* (`docker rm -f`) on a running one;
  **Grafana-style logs**: log-volume histogram by level, level detection (JSON incl. pino numeric levels, logfmt, keywords)
  with a colored stripe per line, level filter chips with counts, search highlight, click a line for its parsed fields,
  Prettify JSON, wrap/time toggles, resizable or maximized panel, pause, save to file, auto-resume after a restart;
  **Inspect** view of `docker inspect` (general info, state/health, resources, ports, networks, mounts, env, labels, raw JSON),
  with env values that look like credentials masked until revealed.
- **Windows notifications** (for servers that are open or always monitored) when a server becomes unreachable / comes back, a container stops without you stopping it, becomes unhealthy / healthy again, starts restarting in a loop or is killed for lack of memory, or a threshold alert fires / resolves.
- **Built-in terminal** (xterm.js): `>_ Terminal` opens a shell on the server and **Exec** opens one inside a container
  (`docker exec -it`, bash or sh), both on the SSH connection the dashboard already holds — no second login.
  Logs and terminals share the bottom panel as tabs (like VS Code); they keep running while collapsed or in another server tab.
  It looks and types like the terminal of the system, so habits carry over:
  - **Windows** — like Windows Terminal: Cascadia Mono 12 pt, Campbell colours, bar cursor, 8 px padding.
    Ctrl+C copies when text is selected (interrupts otherwise), Ctrl+V pastes (a single line without its trailing
    newline), also Ctrl+Shift+C / V, Ctrl+Insert / Shift+Insert and right-click (copy the selection, or paste).
  - **macOS** — like Terminal.app: SF Mono 11 pt, block cursor; ⌘C / ⌘V, ⌘K clears, ⌘T new terminal,
    ⇧⌘[ / ⇧⌘] switch, Page Up / Page Down scroll back.
  - **Linux** — like GNOME Terminal: the system monospace font 11 pt, GNOME colours; Ctrl+Shift+C / V,
    Ctrl+Page Up / Page Down switch.
  - Everywhere: search (Ctrl+Shift+F / ⌘F), select all (Ctrl+Shift+A / ⌘A), text size Ctrl+= / Ctrl+- / Ctrl+0 and
    Ctrl+mouse wheel, Ctrl+Shift+T new terminal, Ctrl+Shift+D duplicate, Ctrl+Tab / Ctrl+Shift+Tab next / previous
    terminal, Ctrl+Shift+↑ / ↓ / Page Up / Page Down / Home / End scroll, Ctrl+click (⌘-click) opens a link,
    double-click selects a word.
  Enter reconnects an ended session. Up to 4 terminals per server, numbered (`web-01`, `web-01 #2`).
  Close one panel tab with its ✕, middle click, right-click (*Close / Close other tabs / Close all terminals*) or
  **Ctrl+Shift+W** (works inside a terminal); Ctrl+W closes the panel tab when the focus is in the panel outside a shell.
  Inside a terminal, other app shortcuts such as Ctrl+W go to the shell.
- **Theme switch** System (follows Windows) / Light / Dark; the native title bar and window background follow it.
  The choice is saved in `settings.json` and restored on the next start.
- Authentication with a private key (pasted or picked from a file), the Windows OpenSSH agent, or a password.
- **Jump host (bastion)**: a server can be reached *through* another saved server ("Connect through" in the server form),
  like `ssh -J`. Loops are refused, and a jump host that other servers use cannot be removed.

### Working on the servers

Everything runs on the SSH connection the dashboard already holds; commands are built by the app from validated input.

- **Compose projects** (Containers tab, on each project row): **Update** (`docker compose pull && up -d`), Restart,
  Stop / Start, Up, Down, *Edit compose file* and *Open project folder* (in the Files tab). The project folder and files
  come from the labels Compose puts on its containers; the plugin (`docker compose`) and `docker-compose` both work.
  Actions run in a terminal tab so pull progress and errors are visible, and the table refreshes when they finish.
- **Docker cleanup** (Container metrics → Docker disk usage): stopped containers, dangling images, unused images,
  build cache, unused networks and unused volumes, each with the reclaimable size and a confirmation.
- **Services tab** (systemd): state, description and boot setting of every service, failed ones first; Start, Stop,
  Restart, Reload, Enable / Disable (root or passwordless sudo), `systemctl status`, and **Logs** that follow the
  journal in a terminal tab. Stopping essential services (ssh, docker, networking…) warns first.
- **Files tab** (SFTP): browse with breadcrumbs, show hidden files, edit text files (Ctrl+S, Tab, unsaved marker,
  detection of changes made on the server meanwhile), new file / folder, rename, delete, upload (with overwrite check)
  and download with progress, *Terminal here*. Root-owned files are read and saved through `sudo -n` when allowed
  (marked "sudo"). The last folder is remembered per server.
- **Network tab**: listening TCP/UDP ports with the process (needs root for other users' processes), the container that
  publishes the port, and whether it is reachable from the network or only from the server.
  **Port forwarding** (like `ssh -L`): opens `localhost:<port>` on this computer leading to a host:port reachable from
  the server (databases, admin pages bound to 127.0.0.1); one click from a port row. Forwards stop when the app closes.
- **Security tab**: a summary of checks (firewall, ports open to the network, password and root login, failed logins,
  who is signed in), then:
  - **Open to the network**: every port anyone can reach, with its risk and how to fix it. Docker's published ports
    skip ufw (Docker's iptables rules come first), so a database published on `0.0.0.0` is flagged even when ufw
    does not allow it.
  - **Firewall (ufw)**: turn it on or off, add and delete rules. Deny rules go first. A change that would block SSH
    from this computer is refused, and turning ufw on adds a rule for SSH first when needed. Install ufw from here
    when it is missing. Other firewalls (nftables, iptables) are detected and shown, not changed.
  - **Signed in now** (logind, or `who`): sign out a session. The app's own session is marked and cannot be ended.
  - **Failed SSH logins** (24h, 7 or 30 days, from the systemd journal, one attempt per connection): addresses with
    attempts, user names tried, **Block** with one click. **Recent SSH logins** show the method and which key was used.
  - **Authorized SSH keys** of every user, following sshd's `AuthorizedKeysFile`: type, comment, fingerprint,
    restrictions, last use and weak keys (RSA under 2048 bits, DSA). Add or remove keys, or **create a new user** with
    its first key: home folder, bash, no password (keys only), and optionally the docker group or sudo without a
    password (a file in `/etc/sudoers.d`, checked with `visudo`). Files are replaced atomically
    with their owner and mode kept, and only if they did not change meanwhile. The key the app signs in with cannot
    be removed.
  Reading everything needs root (or sudo without a password); without it the tab shows what the user can see.
- **Disk usage by folder** (Server tab): `du` on one file system, starting with the fullest disk; click to drill down.
- **Package upgrade**: *Upgrade…* in Maintenance runs `apt-get update && apt-get upgrade` in a terminal tab where you
  answer apt's prompts (and sudo's password if asked); the maintenance status is checked again afterwards.
- **TLS certificates** (checked hourly with maintenance): Let's Encrypt certificates and the ones referenced by
  nginx / Apache, with days left. An alert fires when one expires within 14 days; the server card shows it too.
- **Run on servers** (left menu): one command on several servers at once (pick by group, filter), results side by side
  with exit code, duration and output (stdout / stderr); cancel while running. Runs without a terminal: use `sudo -n`.
- **Snippets** (left menu, and *Snippets* in the terminal panel): saved commands for every server or one server. In a
  terminal they are typed in but not run until you press Enter; also usable in *Run on servers*.
- **Activity** (left menu): what was done from the app — container, compose, service, file, cleanup, reboot, tunnel,
  run-command and server-list actions — with time, server, Windows user and result. Last 5000 entries, kept locally.
- **Export / Import** (Overview): the server list (groups, jump hosts, key file paths) and snippets as JSON.
  No passwords or keys are exported; servers using a password or pasted key ask for it again after import.

## Running

Open `build/bin/ServerDashboard.exe`. It is self-contained: no Go, Node or other runtime needed.

Data lives in `%AppData%\ServerDashboard\`:

| File | Contents |
|---|---|
| `servers.json` | Server list. Passwords/private keys are encrypted with **Windows DPAPI** (only your Windows account can decrypt them) |
| `settings.json` | Settings (notifications, alert thresholds, theme) |
| `snippets.json` | Saved commands |
| `activity.log` | Actions done from the app (JSON lines, last 5000) |
| `history.db` | Metric history, 1-minute averages for 7 days (roughly 0.5–1 MB per server per day) |
| `webview/` | WebView2 cache |

> Because of DPAPI, copying `servers.json` to another machine or account leaves pasted passwords/keys undecryptable
> (servers using a key file or the agent keep working). Just re-enter the secrets there.

## Building

```powershell
go install github.com/wailsapp/wails/v2/cmd/wails@v2.16.0   # once
./build.ps1
```

Local builds report the version `dev` and never update themselves.

## Releases and automatic updates

GitHub Actions (`.github/workflows/build.yml`) builds Windows, macOS (universal) and Linux on every push.
**Pushing a version tag publishes a release:**

```bash
git tag v1.2.0 -m "Server Dashboard 1.2.0"
git push origin v1.2.0
```

The release contains the builds and `latest.json` (version, notes, size and SHA-256 of each platform's
executable) with `latest.json.sig`, an **Ed25519 signature** made in CI with the private release key.
The app embeds the matching public key (`internal/updater/updater.go`). It checks for a newer release
20 seconds after start and then every 6 hours, downloads it in the background, verifies the signature and
the checksum, and installs it when the app closes (or right away with *Restart now*). Nothing that is not
signed with the project's key is ever installed. Turn it off in the Updates dialog (click the version at the bottom of the left menu).

Release files:

| File | For |
|---|---|
| `ServerDashboard-windows-amd64-setup.exe` | **Windows installer**: installs for your account in `%LOCALAPPDATA%\Programs\ServerDashboard` (no admin rights), Start menu and desktop shortcuts, uninstall from *Apps & features*. Updates itself. |
| `ServerDashboard-windows-amd64.exe` | Windows without installing: run it from any folder you can write to (it updates itself in place) |
| `ServerDashboard-macos-universal.dmg` | **macOS** (Intel and Apple Silicon): open, drag the app to Applications. Updates itself. |
| `ServerDashboard-linux-amd64.deb` | **Debian / Ubuntu**: `sudo apt install ./ServerDashboard-linux-amd64.deb` (menu entry and `serverdash` command). Installed in /opt, so new versions are announced in the app and installed the same way. |
| `ServerDashboard-linux-amd64.tar.gz` | Other Linux: unpack anywhere you can write to; needs `libwebkit2gtk-4.1-0` and `libgtk-3-0`. Updates itself. |
| `ServerDashboard-macos-universal.zip`, `ServerDashboard-macos-universal`, `ServerDashboard-linux-amd64` | Plain app / executables (the last two are used by the updater) |
| `latest.json`, `latest.json.sig` | Signed update manifest |

CI installs and uninstalls each package on its runner (silent Windows install, `apt install` of the .deb, mounting the .dmg) before publishing.

**Download warnings on Windows.** The executables are not signed with a code-signing certificate, so
SmartScreen and browsers show "unknown publisher" / "not commonly downloaded" warnings for new versions (Defender
finds nothing in them). To check a download, compare it with `SHA256SUMS.txt` of the release
(`Get-FileHash <file>` in PowerShell). To remove the warnings, add a code-signing certificate as the
repository secrets `WINDOWS_SIGN_PFX` (the .pfx file in base64) and `WINDOWS_SIGN_PASSWORD`: CI then signs the
executable and the setup with signtool. Until then you can submit a release file to Microsoft
(https://www.microsoft.com/wdsi/filesubmission, "Software developer") to clear its reputation.

**Signing key setup (once):** the private key lives only in the repository secret `UPDATE_SIGNING_KEY`
(Settings → Secrets and variables → Actions). Keep an offline backup: if it is lost, generate a new pair with
`go run ./tools/updatesign genkey -out <file>`, put the new public key in `updater.PublicKey`, and users of
older versions must download the next version by hand once. The repository must be **public** for the app to
download releases.

> macOS builds are not notarized: the first time, right-click the app and choose *Open* (or run
> `xattr -dr com.apple.quarantine "/Applications/ServerDashboard.app"`). Updates after that need nothing.

## Performance

- **One long-lived SSH connection** per open or always monitored server and **one command per cycle** (reads `/proc`, `df`, `docker ps`, `docker stats`).
- Polls every 5 seconds while the window is visible, **every 30 seconds when minimized**; the UI stops rendering while hidden.
- After a failure the app retries after 3 s, then less and less often (at most 1 minute apart; 1 to 15 minutes when the sign-in is refused,
  so that fail2ban does not block the address). *Reconnect* tries at once.
- Servers are collected independently, so a slow or hung server never delays the others.
- WebView2 runs without GPU acceleration (`WebviewGpuIsDisabled`) to save memory.
- Measured with one server: about **160 MB** private memory in total (Go ~55 MB, WebView2 ~105 MB).

## Layout

| Path | Purpose |
|---|---|
| `main.go`, `app.go` | Wails setup and the methods the UI calls via `window.go.main.App.*` |
| `internal/sshpool` | SSH connections, host key checking (trust-on-first-use), keepalive, SSH agent |
| `internal/monitor` | Metric collection and parsing, in-memory history, incident detection |
| `internal/docker` | Start/stop/restart, inspect, log streaming |
| `internal/ops` | Compose projects, Docker cleanup, systemd, listening ports, disk usage, apt upgrade |
| `internal/hostinfo` | Top processes, maintenance (updates, reboot, certificates), reboot |
| `internal/activity` | Activity log |
| `internal/updater`, `app_update.go`, `tools/updatesign` | Signed automatic updates from GitHub releases |
| `app_ops.go`, `app_files.go`, `app_tools.go`, `terminal.go` | Server operations, SFTP files, tunnels / run-on-servers / snippets / import-export, terminals and tasks |
| `internal/store`, `internal/secret` | Config storage, DPAPI encryption (AES-GCM outside Windows) |
| `frontend/dist` | UI (no build step) |

## Preparing a Debian server

```bash
sudo adduser --disabled-password --gecos "" monitor
sudo usermod -aG docker monitor
# add your public key to ~monitor/.ssh/authorized_keys
```

> Membership in the `docker` group is equivalent to root. If you don't want that, allow only the docker command in sudoers
> (`monitor ALL=(root) NOPASSWD: /usr/bin/docker`) and tick "Run docker with sudo -n" when adding the server.

Actions that need root (reboot, service start/stop, editing root-owned files, process names of listening ports) use
`sudo -n`, so they work as root or when sudo needs no password. To allow only some of them, list the commands in
sudoers, for example:

```
monitor ALL=(root) NOPASSWD: /usr/bin/systemctl reboot, /usr/bin/systemctl restart *, /usr/bin/systemctl start *, /usr/bin/systemctl stop *
```
