# Running vela on the Synology NAS

Manual steps for the DS218play (DSM 7.4). They put the binaries on the NAS, try them by hand (sections 5–9), then install vela as a service that starts at boot (section 12) and set up the network (section 14). Section 15 installs qBittorrent, the torrent engine vela uses by default; until then vela is tried with its built-in one (`Engine: anacrolix`).

The layout on the NAS:

```
/volume1/apps/vela/        # owned by your admin user; vela cannot change the binaries
├── vela                   # the daemon
├── vela.prev              # the version before the last update
├── vela-dev               # the developer CLI (engine without the API)
├── qbittorrent-nox        # qBittorrent without a window, see section 15
├── qbittorrent.password   # the password of its WebUI, only your admin user can read it
├── config.yaml            # vela reads it but cannot change it, other users cannot read it
├── deploy/                # copied by deploy.sh: the scripts, the systemd unit, config.example.yaml
├── data/                  # owned by vela: the database, its backups, piece completion, qbittorrent/
└── logs/                  # owned by vela: the log files
/volume1/downloads/        # the "downloads" shared folder, the download root
```

## 1. Enable SSH

In DSM: **Control Panel → Terminal & SNMP → Terminal**, tick **Enable SSH service**, and apply. Then log in with an administrator account:

```sh
ssh admin@nas.local
```

Here `admin` and `nas.local` stand for your administrator account and the NAS's address.

## 2. The `downloads` shared folder

**Control Panel → Shared Folder → Create**: name `downloads`, on volume 1, so its path is `/volume1/downloads`.

vela does not create this folder and does not start without it. If the volume is missing or not mounted, it would otherwise write the downloads to the system disk.

## 3. The `vela` user

**Control Panel → User & Group → User → Create**:

- **Name:** `vela`, with a long random password; nobody logs in with it.
- **Groups:** only `users`, not `administrators`.
- **Shared folder permissions:** read/write on `downloads`, no access to the others.
- **Applications:** deny all (File Station, SMB, etc.).

Then **Control Panel → User & Group → Group → Create**: a group named `vela`, with the `vela` user as its only member and no permissions of its own. It lets `vela` read `config.yaml`, which may hold passwords, while other users cannot.

## 4. The install directory

Over SSH, as the administrator:

```sh
sudo mkdir -p /volume1/apps/vela/data
sudo chown "$(id -un)" /volume1/apps/vela      # you deploy the binaries
sudo chmod 755 /volume1/apps/vela
sudo chown vela /volume1/apps/vela/data        # vela writes its state here
sudo chmod 750 /volume1/apps/vela/data
sudo mkdir -p /volume1/apps/vela/logs
sudo chown vela:administrators /volume1/apps/vela/logs   # administrators read the logs without sudo
sudo chmod 2750 /volume1/apps/vela/logs                  # new files get the group of the folder
uname -m                                       # expected: aarch64
```

## 5. Deploy

On the development machine, from the repository root:

```sh
NAS_HOST=nas.local NAS_USER=admin scripts/deploy.sh
```

The script:

- builds `dist/vela-linux-arm64` and `dist/vela-dev-linux-arm64`;
- if the NAS does not have the qBittorrent version of `scripts/qbt-version.sh` yet, downloads it (71 MB), checks its checksum, uploads it, and stops if it does not run there;
- uploads them to `/volume1/apps/vela`, and prints the NAS's architecture and the version of the new `vela`; if that does not run there, it stops;
- copies `nas-check.sh`, `install.sh`, `install-qbt.sh`, `update.sh`, the systemd units and `config.example.yaml` to `/volume1/apps/vela/deploy`; it never touches `config.yaml` or the installed units;
- puts the new `vela` and `vela-dev` in place. With the service of section 12, it also restarts vela, and goes back to the old version if the new one does not start: see section 13.

`NAS_PORT` (default 22) and `NAS_DIR` (default `/volume1/apps/vela`) change the target.

The script uses one SSH connection, so its password is asked for once. It can be run again at any time. Without the service, a running vela keeps its old binary until it is restarted.

The upload goes through `ssh … cat`, not `scp`, so the SFTP service of DSM can stay off.

With an SSH key, SSH asks for no password; the `sudo` of an update still does. The key goes in `~/.ssh/authorized_keys` of the admin user, which needs **Control Panel → User & Group → Advanced → Enable user home service**.

## 6. First run

This runs vela by hand. Once the service of section 12 is installed, stop it before (`sudo systemctl stop pkg-vela`) and start it after: two of them cannot run on the same data and ports.

On the NAS:

```sh
cd /volume1/apps/vela
./vela --version
sudo -u vela env VELA_ENGINE=anacrolix ./vela   # the defaults are the NAS paths, no config needed
```

`VELA_ENGINE=anacrolix` selects the torrent client inside vela: without it, vela needs qBittorrent and its login (section 15).

The log goes to the terminal:

- `starting` with the version and the configuration;
- at the first run only, `api key created; vela apikey show prints it`;
- then `torrent client started` with the peer port;
- last, `api listening` with the address of the API.

Ctrl+C stops it with the line `stopped`, and `echo $?` prints `0`.

The mobile app needs the API key. Print it as the `vela` user, so that the files of the database keep their owner, with the same `--config` as the daemon if it has one:

```sh
sudo -u vela ./vela apikey show
```

`sudo -u vela ./vela apikey rotate` replaces it; restart the daemon after it (`sudo systemctl restart pkg-vela`, if it is a service), as it reads the key only at startup.

If it stops at once with `listen tcp4 :51413: bind: address already in use`, another program holds the peer port, usually another torrent client such as Download Station. `sudo netstat -tulpn | grep 51413` shows which one. Stop it, or give vela another `PeerPort` in `config.yaml`.

To change a setting, create `/volume1/apps/vela/config.yaml` as in section 10, edit it, and run `sudo -u vela ./vela --config config.yaml`.

## 7. Idle memory (RSS)

This is the baseline that later measurements are compared with. Measure the idle daemon with the default settings (DHT on) after a minute. If the service is installed, stop it first, as in section 6:

```sh
cd /volume1/apps/vela
sudo -v                                           # asks for the password now, not in the background
sudo -u vela env VELA_ENGINE=anacrolix ./vela 2>/tmp/vela.log &
sleep 60
pid="$(pidof vela)"; echo "$pid"
grep -E '^(VmRSS|VmHWM)' "/proc/$pid/status"     # now / peak, in kB
sudo kill -INT "$pid"
wait "$!"; echo $?                                # exit code of vela: 0
tail -n 3 /tmp/vela.log                           # ends with "stopped"
```

`sudo -v` comes first because a `sudo` in the background (`&`) that asks for a password stops and waits. DSM has no `pgrep`. If `pidof` is missing too, this finds the PID from `/proc` alone:

```sh
pid="$(for p in /proc/[0-9]*; do [ "$(cat "$p/comm" 2>/dev/null)" = vela ] && echo "${p#/proc/}"; done)"
```

`$!` would not do for the PID: it is the PID of `sudo`, not of `vela`. It does for `wait`, as `sudo` exits with the exit code of `vela`. A bare `wait` would not: it always returns 0.

The service can be measured without stopping it, with its own configuration and torrents:

```sh
pid="$(pidof vela)"; grep -E '^(VmRSS|VmHWM)' "/proc/$pid/status"
```

Record the two values in `docs/0. fázis – Projekt alapok.md`, in the table of section 0.7.

## 8. Trying downloads (`vela-dev`)

Stop `vela` first (`sudo systemctl stop pkg-vela`, if it is a service): `vela-dev` uses the same `DataDir` and peer port. For example, with a Debian installer image:

```sh
cd /volume1/apps/vela
sudo -u vela ./vela-dev -engine anacrolix -dest Teszt/Egy "magnet:?xt=urn:btih:..."
sha256sum /volume1/downloads/Teszt/Egy/*.iso   # compare with Debian's SHA256SUMS
```

`vela-dev`:

- prints a status line every second;
- ends with `complete in …` and `peak RSS …`;
- takes several magnet links or `.torrent` files, for the test with three downloads at once;
- with `-engine qbittorrent --config config.yaml`, runs the torrents in qBittorrent (section 15), and takes them out at the end; `pkg-vela-qbt` must run;
- with `-persist`, saves the torrents in the database of `vela`, so that `vela` restores them at its next start.

See the README of the repository for its flags.

## 9. Trying the API (`smoke.sh`)

`vela` must run on the NAS: as the service of section 12, or started by hand as in section 7 and left running. On the development machine, with curl and jq, read the key without it reaching the shell history, then run the smoke test:

```sh
read -rs VELA_API_KEY && export VELA_API_KEY   # paste the output of: sudo -u vela ./vela apikey show
VELA_URL=http://nas.local:8090 scripts/smoke.sh
```

It adds a small legal torrent (Sintel, 129 MB, with a web seed) to `Teszt/Smoke`, waits for it (30 minutes at most), goes through every endpoint, and removes it with its files. It ends with `PASS: smoke against …`; a failure names the step and still removes the torrent. Another magnet: `VELA_SMOKE_MAGNET`.

### From outside

The API must not be reachable from the internet; section 14 has the check.

### Memory under load

Query the list every second for 10 minutes, as the mobile app would, and note the RSS every minute. On the development machine:

```sh
umask 077; printf 'X-API-Key: %s\n' "$VELA_API_KEY" >~/.vela-key
for i in $(seq 600); do curl -sS -o /dev/null -H @"$HOME/.vela-key" http://nas.local:8090/api/v1/torrents; sleep 1; done
```

At the same time, on the NAS (the PID as in section 7):

```sh
for i in $(seq 0 10); do echo "$i min: $(grep -E '^VmRSS' "/proc/$pid/status")"; sleep 60; done
grep -E '^VmHWM' "/proc/$pid/status"   # peak
```

The RSS must not grow steadily and must stay under 150 MB. Record the eleven values and the peak in `docs/3. fázis – REST API.md`, in section 3.7, then `rm ~/.vela-key`.

## 10. Permissions and `nas-check.sh`

After a deploy, create `config.yaml` once and set its permissions. On the NAS, as the administrator:

```sh
cd /volume1/apps/vela
[ -e config.yaml ] || cp deploy/config.example.yaml config.yaml
sudo chown "$(id -un)":vela config.yaml && sudo chmod 640 config.yaml
sudo sh deploy/nas-check.sh; echo "exit code: $?"   # no FAIL line, 0
```

The example selects qBittorrent as the torrent engine, and vela does not start without its password: do section 15 before section 12, or set `Engine: anacrolix`.

`nas-check.sh` changes nothing. It checks:

- the architecture, and prints the versions of DSM and systemd and the inotify limit of the watch folder;
- that `vela` exists and is not an administrator;
- that `vela` can write `downloads`, `data/` and `logs/`, but not the install directory, the binaries, `deploy/`, `config.yaml` and the systemd units;
- that no other user can read `config.yaml`;
- that the ports 8090, 51413 and 8081 are free, or held by `vela` or `qbittorrent-nox`, and that 8081 is not open to the network.

It looks at `/volume1/downloads`. With another `DownloadDir`, name it: `sudo env NAS_DOWNLOADS=/volume1/<folder> sh deploy/nas-check.sh`.

A `FAIL` line says what is wrong. Run the script again after editing `config.yaml`: some editors replace the file, and its owner and mode with it.

### Files over SMB

The downloads must be usable with your own user, and the watch folder needs `vela` to read and rename the files you copy. On the NAS:

```sh
sudo -u vela mkdir -p /volume1/downloads/Teszt/Jog
sudo -u vela sh -c 'echo test > /volume1/downloads/Teszt/Jog/vela.txt'
```

The next step is not a command on the NAS. On your computer, open the shared folder in the file manager (on Windows `\\nas.local\downloads\Teszt\Jog` in the address bar of Explorer), open `vela.txt`, delete it, and copy a file named `pc.txt` there. Then on the NAS:

```sh
cd /volume1/downloads/Teszt/Jog
sudo -u vela cat pc.txt
sudo -u vela mv pc.txt pc2.txt
cd /volume1/downloads && sudo -u vela rm -r Teszt/Jog
```

If a step is denied, `synoacltool -get /volume1/downloads/Teszt/Jog` shows the permissions of the folder. Usually it helps to apply the permissions of `downloads` to its subfolders and files in File Station, under **Properties → Permission**.

## 11. The log file

In `/volume1/apps/vela/config.yaml`, as in the example of `deploy/`:

```yaml
LogFile: /volume1/apps/vela/logs/vela.log
LogFormat: json
```

After a restart the daemon logs there instead of the terminal, one JSON object per line. At 10 MB it starts a new file and keeps the last 5, compressed (`vela.log.1.gz` is the newest), so the folder stays under 60 MB. Administrators can read the files without `sudo`:

```sh
ls -l /volume1/apps/vela/logs                       # vela.log, -rw-r-----, vela administrators
tail -n 3 /volume1/apps/vela/logs/vela.log
zcat /volume1/apps/vela/logs/vela.log.1.gz | less   # an older one
```

To follow the log from the development machine, until Ctrl+C:

```sh
NAS_HOST=nas.local NAS_USER=admin scripts/logs.sh        # the last 50 lines, then the new ones
NAS_HOST=nas.local NAS_USER=admin scripts/logs.sh 500
```

To see more, set `LogLevel: debug` in `config.yaml` and restart the daemon; set it back to `info` after, as debug has a line for every API request and, with the DHT on, a steady stream of lines from the torrent client. They can contain the IP addresses of peers: check them before you share them.

An error that stops the daemon is the last line of the log (`exiting with an error`). If the log has nothing about a failed start, `config.yaml` is invalid or the log file cannot be opened: start the daemon by hand, and it prints the reason.

## 12. The service

`install.sh` makes vela a systemd service, `pkg-vela`: it starts at boot, stops cleanly at shutdown, and starts again 5 seconds after a crash. It needs `config.yaml` (section 10), with the password of qBittorrent (section 15) or `Engine: anacrolix`. Set `LogFile` in it too (section 11), so that the log survives a restart of the NAS.

Stop a vela started by hand (Ctrl+C, or `sudo kill -INT "$(pidof vela)"`), then on the NAS:

```sh
sudo sh /volume1/apps/vela/deploy/install.sh
systemctl is-enabled pkg-vela     # enabled
systemctl is-active pkg-vela      # active
```

It copies the unit to `/usr/local/lib/systemd/system`, enables and restarts the service, and waits until the API answers. If something is missing, or a vela runs outside the service, it says so and changes nothing. It can be run again at any time. Run it again when:

- a deploy brought a new `pkg-vela.service`;
- `pkg-vela-qbt`, the qBittorrent service, was installed or removed: with it, vela starts after qBittorrent and stops before it.

Day to day:

```sh
sudo systemctl status pkg-vela
sudo systemctl restart pkg-vela            # after a change of config.yaml
sudo systemctl stop pkg-vela               # until the next boot or start
sudo systemctl start pkg-vela
sudo journalctl -u pkg-vela -n 50          # what vela prints outside its log file
```

If vela cannot start, for example because of a mistake in `config.yaml`, systemd tries again every 5 seconds until it succeeds or is stopped. The reason is in the journal, and usually at the end of the log file.

### A boot task as a fallback

A DSM update may disable the service. For that case, a task starts it at boot; if it already runs, the task does nothing.

**Control Panel → Task Scheduler → Create → Triggered Task → User-defined script** (in Hungarian: *Kiváltott feladatok*): user `root`, event **Boot-up**, and as the script:

```sh
systemctl start pkg-vela
```

Do not pick **Scheduled Task**: it runs at a time of the day, not at boot. If the dialog has a **Schedule** tab instead of an **Event** field, it is the wrong one.

To try it, disable the service, restart the NAS, and enable the service again at the end:

```sh
sudo systemctl disable pkg-vela
# restart the NAS from DSM, wait a few minutes
systemctl is-active pkg-vela               # active
sudo systemctl enable pkg-vela
```

### After a DSM update

```sh
systemctl is-enabled pkg-vela
curl -s http://127.0.0.1:8090/api/v1/health
```

If the service is missing or disabled, run `install.sh` again.

### Removing the service

The binaries, the data and the downloads stay. Delete the boot task too.

```sh
sudo systemctl stop pkg-vela
sudo systemctl disable pkg-vela
sudo rm -r /usr/local/lib/systemd/system/pkg-vela.service*
sudo systemctl daemon-reload
```

## 13. Updates and rollback

Once the service is installed, the deploy of section 5 is the update too. After the upload it runs `deploy/update.sh` on the NAS, which asks for your `sudo` password, then:

1. stops the service;
2. saves the database as `data/backup/vela-<old version>-<time>.db` and keeps the last 5;
3. renames the old binary to `vela.prev` and puts the new one in place;
4. starts the service and waits up to 30 seconds until `/health` answers with the new version.

If the new version does not answer, the script prints its log, puts back the old binary and the saved database, and starts them. The exit code of `deploy.sh`:

| Exit code | Meaning |
| --- | --- |
| 0 | the new version runs |
| 1 | the old version was kept or put back |
| 2 | the rollback failed too, vela does not run: go on with the rollback by hand |
| 255 | the SSH connection was lost |

The update does not stop with a lost connection or Ctrl+C. Its output is in a file, until the next update:

```sh
sudo cat /volume1/apps/vela/deploy/update.log
```

A log line can contain torrent names: check the output before you share it.

A deploy does not change the installed unit: if `pkg-vela.service` changed, run `install.sh` again.

### Rollback by hand

For a fault that only shows later. `vela.prev` is the version before the last update; after an automatic rollback there is none. For an older version, check out its commit and deploy it.

```sh
cd /volume1/apps/vela
./vela.prev --version
sudo systemctl stop pkg-vela
mv vela vela.bad && mv vela.prev vela
sudo systemctl start pkg-vela
sleep 10; curl -s http://127.0.0.1:8090/api/v1/health
```

If it does not start, and the log says `schema version … is newer than this vela knows`, it needs the database from before the update. What changed in vela since then is lost: a torrent added later is missing from the list, though its files stay. List the backups, and put the one of the old version back, with its name in the first line:

```sh
sudo ls -l data/backup
backup=vela-….db
sudo systemctl stop pkg-vela
sudo -u vela sh -c 'cd data && cp -p vela.db vela.db.bad && rm -f vela.db-wal vela.db-shm && cp -p "backup/$1" vela.db' sh "$backup"
sudo -u vela sh -c 'cd data && [ ! -f "backup/$1-wal" ] || cp -p "backup/$1-wal" vela.db-wal' sh "$backup"
sudo systemctl start pkg-vela
```

When everything works, delete `vela.bad` and `data/vela.db.bad`.

## 14. The network

Peers reach vela from the internet on port 51413. The API, on port 8090, is only for the local network and a VPN: it has no HTTPS. `<NAS IP>` below stands for the address of the NAS on the local network, `<public IP>` for that of the router on the internet. The latter is on the router's status page or at a "what is my IP" site.

### A fixed address

The port forwarding needs a NAS whose address does not change. On the router, reserve an address for the NAS in the DHCP settings (often "address reservation" or "static lease"), by the MAC address of its network port. In DSM, **Control Panel → Network → Network Interface** shows the MAC address; leave the interface on DHCP. After a restart of the NAS:

```sh
ip -4 addr          # the reserved address
```

### Port forwarding

On the router, forward to `<NAS IP>`:

| Port | Protocol | For |
| --- | --- | --- |
| 51413 | TCP | connections from peers |
| 51413 | UDP | the DHT |

Nothing else: not 8090, not 8081 (the WebUI of qBittorrent), and none of the ports of DSM (5000, 5001, 22). vela does not open ports on the router by itself (UPnP, NAT-PMP). If UPnP is on, look at its list on the router: another program may have opened one of these.

### IPv6

```sh
ip -6 addr show scope global
```

If this prints an address, the NAS can be reached on it without port forwarding, as there is no NAT for IPv6. Then the IPv6 firewall of the router must block incoming connections to port 8090; most routers block all of them by default. To let peers in over IPv6 too, allow only 51413, TCP and UDP, to the NAS.

### The firewall of DSM

It is optional. If it is on (**Control Panel → Security → Firewall → Edit Rules**), the first rule that matches decides, so the order counts:

| # | Ports | Protocol | Source | Action |
| --- | --- | --- | --- | --- |
| 1 | all | all | the subnet of the local network | allow |
| 2 | 8090 | TCP | the subnet of the VPN, if there is one | allow |
| 3 | 51413 | TCP and UDP | all | allow |
| 4 | all | all | all | deny |

Add the first rule first: without it, the last one locks you out of DSM and SSH too. If your computers reach the NAS over IPv6 as well, rule 1 is needed for that range too.

### The configuration

Compare `config.yaml` with the example of the last deploy, and take over what is missing:

```sh
cd /volume1/apps/vela
diff config.yaml deploy/config.example.yaml
```

Not every difference is a mistake: keep the values you set on purpose. Above all, do not change `DownloadDir` only to match the example: vela looks for the files of its torrents under it, and would not find them in the new folder. After an edit:

```sh
sudo systemctl restart pkg-vela
curl -s http://127.0.0.1:8090/api/v1/health
sudo sh deploy/nas-check.sh             # the permissions of config.yaml; see section 10 for another DownloadDir
```

A setting changed through the API (`PATCH /api/v1/settings`, or the app) is saved in the database and overrides `config.yaml`. On the development machine, with `VELA_API_KEY` set as in section 9, this prints the values in use:

```sh
curl -s -H @<(printf 'X-API-Key: %s\n' "$VELA_API_KEY") http://nas.local:8090/api/v1/settings | jq
```

To change one that was saved there, use the API again, not `config.yaml`:

```sh
curl -s -X PATCH -H @<(printf 'X-API-Key: %s\n' "$VELA_API_KEY") -H 'Content-Type: application/json' \
	-d '{"maxActiveDownloads": 3}' http://nas.local:8090/api/v1/settings | jq
```

### The check from outside

While vela runs, on a phone on mobile data, with Wi-Fi and VPN off:

- `http://<public IP>:8090/api/v1/health` must not load;
- if the NAS has a global IPv6 address, `http://[<IPv6 address>]:8090/api/v1/health` must not load either. This proves something only if the phone has IPv6 too, which a "what is my IP" site shows;
- a port checker site says that 51413 (TCP) is open on `<public IP>`. UDP cannot be checked this way.

If 51413 is closed although vela runs and the port is forwarded, compare the address on the router's status page with the one a "what is my IP" site shows. If they differ, the provider puts the router behind a NAT of its own (CGNAT), and only the provider can give it a public address.

### Incoming peers

While a popular legal torrent is seeding, such as a Debian image, on the NAS after a few minutes:

```sh
sudo netstat -tn | awk '$4 ~ /:51413$/ && $6 == "ESTABLISHED"' | wc -l   # at least 1
```

These are the connections that peers opened: vela itself does not connect out from this port. 0 may only mean that nobody looked for the torrent yet, so try again later. Without the `wc`, the output has the addresses of the peers: do not share it.

## 15. qBittorrent

qBittorrent is the torrent engine of vela on the NAS, as nCore accepts only the clients on its list. It runs as a service of its own, `pkg-vela-qbt`, and vela controls it over its WebAPI.

After a deploy, on the NAS:

```sh
sudo sh /volume1/apps/vela/deploy/install-qbt.sh
```

The script:

- writes the first configuration, in `data/qbittorrent`: the WebUI listens on `127.0.0.1` only, and qBittorrent opens no port on the router (UPnP);
- installs, enables and starts the service;
- replaces the temporary password that qBittorrent makes up at its first start with a random one, and saves it in `/volume1/apps/vela/qbittorrent.password`. It does not print it. The user name is `admin`. Do not share the file.

It can be run again at any time: it restarts qBittorrent, and keeps a password that works.

Then give the password to vela. Print it on the NAS, and copy it into `config.yaml`:

```sh
sudo cat /volume1/apps/vela/qbittorrent.password
```

```yaml
Engine: qbittorrent
QBittorrent:
  URL: http://127.0.0.1:8081
  Username: admin
  Password: "<the password>"
```

Run `nas-check.sh` after the edit: no other user may read `config.yaml`. Last, run `install.sh` (again, if vela is a service already): it makes vela start after qBittorrent and stop before it, and restarts it.

```sh
sudo sh /volume1/apps/vela/deploy/install.sh
systemctl show -p Requires -p After pkg-vela | grep -o pkg-vela-qbt.service   # twice
```

From then on vela needs `pkg-vela-qbt`: stopping or restarting it stops or restarts vela too.

If vela does not start, the end of its log file says why. After a wrong password (`qbittorrent refused the login`), correct `config.yaml`, then restart qBittorrent, which restarts vela too: after five failed logins it refuses every login for an hour, but forgets that when it restarts.

```sh
sudo systemctl restart pkg-vela-qbt
```

### Updating a vela that has no `Engine` yet

A `config.yaml` from before the choice of the engine has no `Engine`, and the default is qBittorrent. Without its password the new vela does not start. `install-qbt.sh` may only come with this deploy, so update vela with the client inside it first. Before the deploy, on the NAS:

```sh
cd /volume1/apps/vela
grep '^Engine:' config.yaml || printf '\nEngine: anacrolix\n' >> config.yaml
```

Do not restart vela until the deploy: the old version refuses the fields it does not know, and reads the file only when it starts. Then deploy. To stay on the client inside vela, stop here. To change to qBittorrent, follow this section from its start: run `install-qbt.sh`, change `Engine` and add `QBittorrent` in `config.yaml`, and run `install.sh`.

If the new version does not start, going back fails too (exit code 2), as the old one refuses `Engine`: take it out of `config.yaml` and run `sudo systemctl restart pkg-vela`.

The torrents stay in the list. qBittorrent checks their files once, which takes a while, and downloads only what is missing.

### Checking it

On the NAS:

```sh
systemctl is-active pkg-vela-qbt                         # active
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8081/api/v2/app/version   # 403: it wants a login
sudo sh /volume1/apps/vela/deploy/nas-check.sh           # no FAIL line
```

With a login:

```sh
cd /volume1/apps/vela
jar="$(mktemp)"
sudo cat qbittorrent.password | tr -d '\n' | curl -s -c "$jar" --data-urlencode username=admin --data-urlencode password@- http://127.0.0.1:8081/api/v2/auth/login
curl -s -b "$jar" http://127.0.0.1:8081/api/v2/app/version; echo   # v5.3.2
rm "$jar"
```

On the development machine, with `VELA_API_KEY` set as in section 9, vela tells which client it runs with; `warning` is `null` for a version that nCore accepts:

```sh
curl -s -H @<(printf 'X-API-Key: %s\n' "$VELA_API_KEY") http://nas.local:8090/api/v1/stats | jq .engine
```

On the development machine it must not answer:

```sh
curl -m 5 http://nas.local:8081/      # connection refused, or a timeout
```

### Its idle memory

A few minutes after its start, before vela uses it, as it must have no torrents:

```sh
grep -E '^(VmRSS|VmHWM)' "/proc/$(pidof qbittorrent-nox)/status"   # now / peak, in kB
```

Record the two values in `docs/2b. fázis – qBittorrent motor.md`, in section 2b.1.

### A new version

Change `scripts/qbt-version.sh`; the next deploy uploads it. The running qBittorrent stays the old one until a restart, which restarts vela too:

```sh
sudo systemctl restart pkg-vela-qbt
```

### A lost password

If `install-qbt.sh` says that qBittorrent has a password that is not in the file, take it out of the configuration, and the script sets a new one:

```sh
sudo systemctl stop pkg-vela-qbt       # stops vela too
sudo sed -i '/Password_PBKDF2=/d' /volume1/apps/vela/data/qbittorrent/qBittorrent/config/qBittorrent.conf
sudo chown vela /volume1/apps/vela/data/qbittorrent/qBittorrent/config/qBittorrent.conf
sudo sh /volume1/apps/vela/deploy/install-qbt.sh
```

Copy the new password into `config.yaml`, then `sudo systemctl start pkg-vela`.

### Going back to the client inside vela, and removing qBittorrent

Set `Engine: anacrolix` in `config.yaml`. qBittorrent must stop then: it would go on running the same torrents, and hold the peer port, so that vela does not start. vela must not need its service any more, so the drop-in goes too. The torrents and the downloads stay.

```sh
sudo systemctl stop pkg-vela-qbt
sudo systemctl disable pkg-vela-qbt
sudo rm /usr/local/lib/systemd/system/pkg-vela-qbt.service
sudo sh /volume1/apps/vela/deploy/install.sh      # without the unit it removes the drop-in, and starts vela
```

`data/qbittorrent` and `qbittorrent.password` can then be deleted. The next deploy uploads the binary again.
