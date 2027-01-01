# deco-unifi-bridge

[![publish](https://github.com/felipedbene/deco-unifi-bridge/actions/workflows/publish.yml/badge.svg)](https://github.com/felipedbene/deco-unifi-bridge/actions/workflows/publish.yml)
![license](https://img.shields.io/badge/license-MIT-green)
![go](https://img.shields.io/badge/Go-1.27-00ADD8)
![python](https://img.shields.io/badge/Python-3.14-3776AB)

Show a TP-Link Deco mesh inside the UniFi Network application, as emulated
access points with their real wireless clients.

![Decos as adopted UniFi APs](docs/devices.png)

| Clients per Deco | Topology |
|---|---|
| ![Wireless clients on their Decos](docs/clients.png) | ![Decos in the UniFi topology](docs/topology.png) |

UniFi only manages Ubiquiti hardware, so a Deco mesh behind a UniFi gateway
shows up as a pile of anonymous wired clients. This bridge polls the Decos'
local web API (read-only by default), and speaks the UniFi inform protocol so
each Deco appears as an adopted U7 Pro: per-AP client lists, SSIDs, bands,
channels, and roaming events.

## How it works

```
Decos (local web API) ──poller.py──▶ data/deco.json ──bridge (Go)──▶ UniFi inform (:8080)
```

- `poller.py` logs into the main Deco (`admin` + owner password) and keeps
  one JSON snapshot fresh at a fixed `POLL_SECONDS` cadence, over a single
  keep-alive TLS connection: node and client lists every poll (collapsed to
  one combined client read once the firmware proves it places every client),
  Wi-Fi settings every ~20 polls, cached in between. Every request uses
  `operation: read` unless `WRITE_OPS` says otherwise. Passwords and session
  tokens are never written anywhere.
- The Go bridge (built on [`oddparts.dev/unifi-emu`](https://oddparts.dev))
  emulates one AP per Deco with a derived, locally administered MAC
  (`02:dc:…`) and a derived IP in `198.18.0.0/15` — using the Deco's real
  MAC/IP would collide with its wired client entry and raise false
  "IP Address Conflict" alerts.
- UniFi drops SSIDs it doesn't know: create Wi-Fi networks with **exactly the
  Decos' SSID names**, targeted at an AP group that holds only the emulated
  APs, so no real Ubiquiti AP broadcasts them.

## Quick start

```sh
cp env.example .env           # fill in DECO_HOST and DECO_PASSWORD
docker compose up --build     # or: docker run --env-file .env -v "$PWD/data:/data" ghcr.io/felipedbene/deco-unifi-bridge
```

Then adopt the `02:dc:…` U7 Pros in UniFi, create the AP group and the
matching Wi-Fi networks. Run `python poller.py --check` first for a go/no-go
report against your mesh. For a containerized lab controller, opt into the
lab network overlay: `docker compose -f compose.yaml -f compose.lab.yaml up`.

### Settings

| Variable | Default | Meaning |
|---|---|---|
| `DECO_HOST` | — | IP of the main Deco |
| `DECO_PASSWORD` | — | TP-Link owner password (login is `admin`) |
| `INFORM_URL` | — | UniFi inform URL, e.g. `http://controller:8080/inform` (resolved to an IP; controllers reject hostnames) |
| `ONLY_DECO` | all | bridge a single Deco, by MAC |
| `WRITE_OPS` | empty | UniFi actions to really apply: `block`, `locate`, `reboot` |
| `POLL_SECONDS` | `15` | target poll cadence: each poll is due this many seconds after the last was due, however long the reads take, with a 5 s idle floor between polls |
| `DECO_KEEPALIVE` | on | `off` reverts to the library's one-TLS-handshake-per-request transport |
| `AP_MODEL` | `U7PRO` | emulated AP model |
| `GATEWAY` | `off` | emulate a gateway too (`on` = UXG); keep off on any site with a real one |
| `DATA_DIR` / `STATE_FILE` | `/data` / `deco.json` | state location |
| `POLLER` | `python /app/poller.py` | poller command; `none` to feed `deco.json` yourself |

## What works, what can't

Verified against UniFi Network 11.1.65 and 10.6.111 (UniFi OS Server 6.0.27),
with a real BE63/BE23 mesh in AP mode:

- **Clients** land on the right AP with SSID, band and channel; roaming between
  Decos shows as native `CLIENT_ROAMED` events within ~30 s. The Decos report
  no per-client signal or link rate, so those stay empty rather than invented.
  A Wi-Fi 7 MLO client hides which network it joined; it is placed only when
  its band has a single SSID, and left off the AP otherwise (logged once).
- **Honesty has limits.** What the Deco doesn't measure is omitted, not
  faked: no per-AP CPU/memory, noise, or channel utilization. What it
  reports only as rates is integrated: client and port **byte totals are
  estimates** (current rate × seconds between polls), not real counters.
  The dual-band BE23s carry no 6 GHz radio or SSID. Channel width comes from
  the mesh's Wi-Fi settings; the port speed is the emulated profile's 2.5GbE
  (the Deco reports no link rate). Remaining known lies: the AP's uptime is the
  bridge's (no per-node source exists), and the model/firmware identity is
  the emulated U7 Pro's (see **Firmware** below for why that one is
  load-bearing).
- **Reboot** (`WRITE_OPS=reboot`): UniFi's Restart button reboots the real
  Deco. Don't restart the main Deco — it carries the poller's login session.
- **Block** reaches the Deco's block list, but a Deco in AP mode doesn't
  enforce it; let your real gateway do blocking.
- **Locate** can't work: Decos refuse the LED endpoint for the web login
  (app-only).
- **Firmware**: the AP reports the emulated model's firmware version, never
  the Deco's. The controller derives radio capabilities from that string —
  an experiment reporting the Deco's real version made it reprovision the
  APs as legacy 802.11n and drop their WLANs. UniFi's Update button (and
  site auto-update) is safe: the emulated AP accepts the upgrade on paper,
  nothing touches the Deco, and the "Update Available" badge clears until
  the next U7 Pro release.
- **Config pushes** (SSIDs, radio settings, firmware) are acknowledged and
  **never applied to the Decos**.
- A departed client stays listed for ~5 minutes: the Deco API has no
  departure events. Bridge all Decos or none — with a partial mesh, clients
  roaming to an unbridged Deco go stale.
- One bridge per Deco account: a second login evicts the first session.

## Start at boot (rootless Podman)

On the host that should run the bridge permanently (tested on Ubuntu with
rootless Podman 5.x):

```sh
sudo loginctl enable-linger $USER      # user services run without a login session
mkdir -p ~/deco-bridge/data
cp env.example ~/deco-bridge/bridge.env && chmod 600 ~/deco-bridge/bridge.env  # fill it in
mkdir -p ~/.config/containers/systemd
cp docs/deco-bridge.container ~/.config/containers/systemd/
systemctl --user daemon-reload
systemctl --user start deco-bridge.service
journalctl --user -u deco-bridge -f
```

**Already running the bridge on this host** (compose or a manual container)? Stop
it first and migrate instead of starting fresh: move the existing `data/` contents
(`ap-*.json` hold the adopted session keys — with an empty data dir the controller
rejects the informs until every AP is forgotten and re-adopted) into
`~/deco-bridge/data`, and copy your working `.env`, not `env.example`, to
`bridge.env`. Never leave both deployments running: a second login evicts the
first Deco session.

The [quadlet](docs/deco-bridge.container) pulls `ghcr.io/felipedbene/deco-unifi-bridge`
(log in with `podman login ghcr.io` while the package is private), restarts the bridge
if it dies, and starts it at boot via `default.target`. For a locally built image, set
`Image=localhost/deco-bridge:prod` and add `Pull=never` — with a name Podman doesn't
find locally, quadlet tries to pull it and the service fails.

## Verifying against the controller

The bridge itself never needs a controller login — it only speaks the inform
protocol. For scripted verification (does UniFi see what the Decos see?),
create an API key under **Settings → Control Plane → Integrations** and query
the proxied Network API with it:

```sh
curl -sk -H "X-API-KEY: $KEY"   https://<controller>/proxy/network/api/s/default/stat/device   # APs as UniFi sees them
curl -sk -H "X-API-KEY: $KEY"   https://<controller>/proxy/network/api/s/default/stat/sta      # clients with ap_mac/essid
```

`-k` skips TLS verification because the controller ships a self-signed
certificate; anywhere outside a trusted LAN, verify it instead
(`--cacert` with the controller's certificate) so the key can't be
captured by a man-in-the-middle. Comparing `stat/sta` against
`data/deco.json` catches placement drift in one loop. Treat the key like a password: it grants whatever its role grants, so
scope it read-only if your controller version allows and delete it when done.

## Development

```sh
go vet ./...
uv run --with pytest --with tplink-deco-api==2.2.0 --python 3.14 -m pytest test_poller.py
```

`testdata/fake_deco.py` is a scripted mesh (it also asserts nothing but reads
reach it unless writes are enabled); `lab/feed.py` feeds it to the bridge so a
full lab needs no real Deco. Field-name references:
[tplink-deco-api](https://pypi.org/project/tplink-deco-api/) and
[unifi-openwrt](https://github.com/antoniocosta/unifi-openwrt) `docs/internals.md`.

## License

MIT
