# Running vela on the Synology NAS

Manual steps for the first run on the DS218play (DSM 7.4). They put the binaries on the NAS and run them by hand. Starting vela at boot as a service comes later, in phase 4.

The layout on the NAS:

```
/volume1/apps/vela/        # owned by your admin user; vela cannot change the binaries
├── vela                   # the daemon
├── vela-dev               # the developer CLI (engine without the API)
├── config.yaml            # optional: the defaults are the NAS paths
└── data/                  # owned by vela: piece completion, later the database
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

## 4. The install directory

Over SSH, as the administrator:

```sh
sudo mkdir -p /volume1/apps/vela/data
sudo chown "$(id -un)" /volume1/apps/vela      # you deploy the binaries
sudo chmod 755 /volume1/apps/vela
sudo chown vela /volume1/apps/vela/data        # vela writes its state here
sudo chmod 750 /volume1/apps/vela/data
uname -m                                       # expected: aarch64
```

## 5. Deploy

On the development machine, from the repository root:

```sh
NAS_HOST=nas.local NAS_USER=admin scripts/deploy.sh
```

The script:

- builds `dist/vela-linux-arm64` and `dist/vela-dev-linux-arm64`;
- uploads them to `/volume1/apps/vela` as `vela` and `vela-dev`;
- prints the NAS's architecture and `vela --version`.

`NAS_PORT` (default 22) and `NAS_DIR` (default `/volume1/apps/vela`) change the target.

The script uses one SSH connection, so the password is asked for once. It can be run again at any time. A running vela keeps its old binary until it restarts.

The upload goes through `ssh … cat`, not `scp`, so the SFTP service of DSM can stay off.

With an SSH key, no password is asked at all. The key goes in `~/.ssh/authorized_keys` of the admin user, which needs **Control Panel → User & Group → Advanced → Enable user home service**.

## 6. First run

On the NAS:

```sh
cd /volume1/apps/vela
./vela --version
sudo -u vela ./vela        # the defaults are the NAS paths, no config needed
```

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

`sudo -u vela ./vela apikey rotate` replaces it; restart the daemon after it, as it reads the key only at startup.

If it stops at once with `listen tcp4 :51413: bind: address already in use`, another program holds the peer port, usually another torrent client such as Download Station. `sudo netstat -tulpn | grep 51413` shows which one. Stop it, or give vela another `PeerPort` in `config.yaml`.

To change a setting, copy `config.example.yaml` to `/volume1/apps/vela/config.yaml`, edit it, and run `sudo -u vela ./vela --config config.yaml`.

## 7. Idle memory (RSS)

This is the baseline that later measurements are compared with. Measure the idle daemon with the default settings (DHT on) after a minute:

```sh
cd /volume1/apps/vela
sudo -v                                           # asks for the password now, not in the background
sudo -u vela ./vela 2>/tmp/vela.log &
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

Record the two values in `docs/0. fázis – Projekt alapok.md`, in the table of section 0.7.

## 8. Trying downloads (`vela-dev`)

Stop `vela` first: `vela-dev` uses the same `DataDir` and peer port. For example, with a Debian installer image:

```sh
cd /volume1/apps/vela
sudo -u vela ./vela-dev -dest Teszt/Egy "magnet:?xt=urn:btih:..."
sha256sum /volume1/downloads/Teszt/Egy/*.iso   # compare with Debian's SHA256SUMS
```

`vela-dev`:

- prints a status line every second;
- ends with `complete in …` and `peak RSS …`;
- takes several magnet links or `.torrent` files, for the test with three downloads at once;
- with `-persist`, saves the torrents in the database of `vela`, so that `vela` restores them at its next start.

See the README of the repository for its flags.

## 9. Trying the API (`smoke.sh`)

Start `vela` on the NAS as in section 7, and leave it running. On the development machine, with curl and jq, read the key without it reaching the shell history, then run the smoke test:

```sh
read -rs VELA_API_KEY && export VELA_API_KEY   # paste the output of: sudo -u vela ./vela apikey show
VELA_URL=http://nas.local:8090 scripts/smoke.sh
```

It adds a small legal torrent (Sintel, 129 MB, with a web seed) to `Teszt/Smoke`, waits for it (30 minutes at most), goes through every endpoint, and removes it with its files. It ends with `PASS: smoke against …`; a failure names the step and still removes the torrent. Another magnet: `VELA_SMOKE_MAGNET`.

### From outside

The router forwards only the peer port, 51413. On a phone on mobile data (Wi-Fi off), open `http://<the public address of the router>:8090/api/v1/health`: it must not load. The public address is on the router's status page or at a "what is my IP" site.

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
