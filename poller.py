# /// script
# requires-python = ">=3.14"
# dependencies = ["tplink-deco-api==2.2.0"]
# ///
"""Read a Deco mesh and write what it reports to a JSON file.

Read-only by default: every request uses operation "read". Setting WRITE_OPS
(comma list of block, locate, reboot) additionally applies those UniFi-requested
actions, which the bridge queues as files in DATA_DIR. Nothing else is written.

    poller.py --check    log in once, print a go/no-go report, exit
    poller.py            keep STATE_FILE up to date
"""

import http.client
import json
import os
import sys
import time
import urllib.parse
from base64 import b64decode, b64encode

try:
    from tplink_deco_api._json import loads as _loads
    from tplink_deco_api.auth.transport import HttpTransport as _HttpTransport
    from tplink_deco_api.exceptions import TransportError as _TransportError
except ImportError:  # a future library layout: keep-alive quietly stays off
    _HttpTransport = _TransportError = None

_NETWORK = (ConnectionError, TimeoutError) + ((_TransportError,) if _TransportError else ())


def transient(exc):
    """A transport-level failure worth one more try on the same session.

    A reply with an HTTP status is not: the Deco answered — most likely the
    session was evicted — so only a re-login can help.
    """
    return isinstance(exc, _NETWORK) and getattr(exc, "status_code", None) is None


BANDS = {"band2_4": "2g", "band5": "5g", "band5_1": "5g", "band5_2": "5g",
         "band6": "6g", "band6_2": "6g"}
READ = {"operation": "read"}


def band(value):
    """A Wi-Fi 7 MLO client reports combined links ("band5+band6"); use the highest."""
    return max((BANDS[p] for p in str(value or "").split("+") if p in BANDS), default="")


def mac(value):
    return str(value or "").replace("-", ":").lower()


def router_mac(value):
    """The Deco's wire format for a MAC."""
    return mac(value).replace(":", "-").upper()


def text(value):
    """Decode a base64 field, keeping the raw value if it isn't base64."""
    try:
        return b64decode(value or "", validate=True).decode()
    except ValueError:
        return str(value)


def items(result, key):
    value = result.get(key)
    return [i for i in value if isinstance(i, dict)] if isinstance(value, list) else []


def read_wlans(result):
    """SSIDs and channels per band. Passwords are never copied out."""
    out = []
    channels = {}  # the radio's channel is set even when the network is off
    for key, band in BANDS.items():
        cfg = result.get(key)
        if not isinstance(cfg, dict):
            continue
        host = cfg.get("host") or {}
        if int(host.get("channel") or 0):
            channels.setdefault(band, int(host["channel"]))
        for kind in ("host", "guest"):
            net = cfg.get(kind) or {}
            if net.get("enable") and net.get("ssid"):
                out.append({"band": band, "kind": kind, "ssid": text(net["ssid"]),
                            "channel": int(host.get("channel") or 0),
                            "width": str(host.get("channel_width") or "")})
    iot = (result.get("iot") or {}).get("host") or {}
    for flag, band in (("enable_2g", "2g"), ("enable_5g", "5g")):
        if iot.get("enable") and iot.get(flag) and iot.get("ssid"):
            out.append({"band": band, "kind": "iot", "ssid": text(iot["ssid"]),
                        "channel": channels.get(band, 0), "width": ""})
    return out


if _HttpTransport is not None:
    class KeepAliveTransport(_HttpTransport):
        """One HTTPS connection for every request, instead of one per request.

        The library's stock transport opens a fresh TLS connection per POST —
        ~2s of handshake on the Deco's embedded server, six times a snapshot.
        This one keeps the connection open and reconnects transparently when
        the Deco closes it. A request is resent only when it got no response
        on a REUSED connection (the stale keep-alive case), never on a fresh
        one, so no request can reach the Deco twice.
        """

        def __init__(self, timeout=10.0, conn_factory=None):
            super().__init__(timeout=timeout)
            self._conn = None
            self._conn_factory = conn_factory or (
                lambda host, port: http.client.HTTPSConnection(
                    host, port, timeout=self.timeout, context=self._ssl_ctx))

        def close(self):
            if self._conn is not None:
                try:
                    self._conn.close()
                except OSError:
                    pass
                self._conn = None

        def _post(self, url, data):
            parts = urllib.parse.urlsplit(url)
            path = parts.path + (f"?{parts.query}" if parts.query else "")
            headers = {"Content-Type": "application/json"}
            if self._cookie:
                headers["Cookie"] = self._cookie
            for last in (False, True):
                reused = self._conn is not None
                conn = self._conn or self._conn_factory(parts.hostname or "", parts.port or 443)
                self._conn = conn
                try:
                    conn.request("POST", path, body=data, headers=headers)
                    resp = conn.getresponse()
                    body = resp.read()
                except (http.client.HTTPException, OSError) as exc:
                    self.close()
                    if reused and not last:
                        continue  # the Deco closed the idle connection; retry fresh
                    message = f"Failed to POST: {type(exc).__name__}"
                    raise _TransportError(message) from exc
                self._capture_cookie(resp)
                if resp.will_close:
                    self.close()
                if resp.status >= 400:
                    self.close()
                    raise _TransportError(f"Failed to POST: HTTP {resp.status}",
                                          status_code=resp.status)
                return _loads(body)
            raise AssertionError("unreachable")
else:
    KeepAliveTransport = None


def upgrade_transport(deco):
    """Swap the client's transport for the keep-alive one.

    Keeps the stock per-request transport when DECO_KEEPALIVE=off, or when the
    library's internals don't look like the ones this was written against.
    """
    if os.environ.get("DECO_KEEPALIVE", "").lower() in ("off", "0", "no", "false"):
        return deco
    try:
        stock = deco._transport
        if KeepAliveTransport is None or not isinstance(stock, _HttpTransport):
            return deco
        fresh = KeepAliveTransport(timeout=stock.timeout)
        fresh._cookie = stock._cookie
        deco._transport = fresh
    except (AttributeError, TypeError):
        pass  # incompatible internals: the stock transport still works
    return deco


class WlanCache:
    """Wi-Fi settings change rarely: read them every ~20 polls and keep the
    last good copy, so the state file never loses its wlans to one bad read."""

    def __init__(self, every=20):
        self.every = every
        self.value, self.left = None, 0

    def clear(self):
        self.value, self.left = None, 0

    def get(self, read):
        if self.left > 0 and self.value:
            self.left -= 1
            return self.value
        try:
            fresh = read()
        except Exception as exc:  # noqa: BLE001 - the cached copy still stands
            if not self.value:
                raise  # nothing cached yet: fail the poll, as before this tier
            print(f"wlan: read failed ({type(exc).__name__}, code {error_code(exc)}); "
                  "keeping the cached copy", flush=True)
            return self.value  # left stays 0: try again next poll
        if fresh or not self.value:
            self.value = fresh
        self.left = self.every - 1
        return self.value


def owners(nodes, seen):
    """Which node each seen client belongs to (None = unplaced).

    access_host decides; failing that, the only node that listed the client.
    Without either, the client stays unplaced rather than being guessed.
    """
    out = {}
    for addr, (c, listed_by) in seen.items():
        host = str(c.get("access_host") or "")
        owner = next((n for n in nodes if host and (host == n["id"] or mac(host) == n["mac"])),
                     None)
        if owner is None and len(listed_by) == 1:
            owner = listed_by[0]
        out[addr] = owner
    return out


class ClientMode:
    """Whether one client_list("default") read can replace the per-node reads.

    Unverified on this firmware: whether "default" fills access_host. So it is
    probed once per login — inside the existing session, never a second login:
    the single read must place every client on the same node as the per-node
    reads did, nobody unplaced. single: None = verify on the next poll, then
    True or False until the next re-login.
    """

    def __init__(self):
        self.single = None

    def clear(self):
        self.single = None

    def verify(self, nodes, per_seen, dflt_seen):
        per, dflt = owners(nodes, per_seen), owners(nodes, dflt_seen)
        self.single = (set(per) == set(dflt)
                       and all(per[m] is not None and per[m] is dflt[m] for m in per))
        print('client_list: one "default" read places every client; using it per poll'
              if self.single else
              'client_list: "default" read mismatch; keeping per-node reads', flush=True)


def snapshot(deco, wlan_cache=None, client_mode=None):
    began = time.monotonic()
    read_ms = {}

    def read(name, path, form, data):
        t0 = time.monotonic()
        for retry in (False, True):
            try:
                result = deco.request(path, form, data)
                break
            except Exception as exc:
                if not retry and transient(exc):
                    # One transport blip shouldn't cost the poll, let alone a
                    # re-login. Type and code only: messages could carry the token.
                    print(f"read {name}: retrying once ({type(exc).__name__}, "
                          f"code {error_code(exc)})", flush=True)
                    continue
                exc.endpoint = name  # names the failing read in the poll-failure line
                raise
        ms = round((time.monotonic() - t0) * 1000)
        if name == "client_list":
            read_ms.setdefault("client_list", []).append(ms)
        else:
            read_ms[name] = ms
        return result

    raw_nodes = items(read("device_list", "admin/device", "device_list", READ), "device_list")
    nodes = [{
        "mac": mac(n.get("mac")),
        "id": str(n.get("device_id") or ""),
        "name": text(n.get("custom_nickname")) or str(n.get("nickname") or "deco"),
        "ip": str(n.get("device_ip") or ""),
        "model": str(n.get("device_model") or ""),
        "version": str(n.get("software_ver") or ""),
        "role": str(n.get("role") or ""),
        "online": n.get("group_status") == "connected",
        "clients": [],
    } for n in raw_nodes if n.get("mac")]

    def read_clients(name, device_mac):
        params = {"device_mac": device_mac}
        result = read(name, "admin/client", "client_list", {**READ, "params": params})
        return [c for c in items(result, "client_list") if c.get("online") and c.get("mac")]

    def per_node_seen():
        # Ask each node for its own clients. If the firmware ignores the node
        # and returns everyone every time, access_host still decides below.
        seen = {}
        for node in nodes:
            for c in read_clients("client_list", node["mac"].replace(":", "-").upper()):
                seen.setdefault(mac(c["mac"]), (c, []))[1].append(node)
        return seen

    def default_seen():
        # One read for all nodes; placement can then only come from access_host.
        return {mac(c["mac"]): (c, []) for c in read_clients("client_list_default", "default")}

    # The snapshot's timestamp is taken as the client reads START: clients are
    # the most volatile data, and stamping at the end would understate their
    # age by the whole read phase.
    stamp = int(time.time())

    if client_mode is not None and client_mode.single:
        seen = default_seen()
    else:
        seen = per_node_seen()
        if client_mode is not None and client_mode.single is None:
            client_mode.verify(nodes, seen, default_seen())

    unplaced = []
    placed = owners(nodes, seen)
    for addr, (c, _) in seen.items():
        owner = placed[addr]
        client = {
            "mac": addr,
            "ip": str(c.get("ip") or ""),
            "name": text(c.get("name")),
            "band": band(c.get("connection_type")),
            "wired": c.get("wire_type") == "wired",
            "network": str(c.get("interface") or "main"),
            "client_type": str(c.get("client_type") or ""),
            "up_kBps": int(c.get("up_speed") or 0),
            "down_kBps": int(c.get("down_speed") or 0),
        }
        (owner["clients"] if owner else unplaced).append(client)

    if client_mode is not None and client_mode.single and unplaced:
        # "default" stopped placing someone (new client, firmware change):
        # next poll goes back to per-node reads and verifies again.
        client_mode.clear()
        print('client_list: unplaced client in "default" mode; re-verifying next poll',
              flush=True)

    def read_wlan():
        return read_wlans(read("wlan", "admin/wireless", "wlan", READ))

    return {"time": stamp, "nodes": nodes, "unplaced": unplaced,
            "wlans": read_wlan() if wlan_cache is None else wlan_cache.get(read_wlan),
            "poll_ms": round((time.monotonic() - began) * 1000), "read_ms": read_ms}


def report(state):
    print(f"{len(state['nodes'])} Deco(s)")
    for n in state["nodes"]:
        wifi = sum(not c["wired"] for c in n["clients"])
        print(f"  {n['name']}: {n['model']} fw {n['version']} at {n['ip']}, "
              f"{'online' if n['online'] else 'OFFLINE'}, {wifi} wireless / "
              f"{len(n['clients']) - wifi} wired")
    print("SSIDs: " + (", ".join(f"{w['ssid']} ({w['band']}, ch {w['channel']})"
                                 for w in state["wlans"]) or "none"))
    placed = [c for n in state["nodes"] for c in n["clients"] if not c["wired"]]
    no_band = sum(not c["band"] for c in placed)
    problems = []
    if not state["nodes"]:
        problems.append("no Decos returned")
    if not state["wlans"]:
        problems.append("no SSIDs returned")
    if not placed:
        problems.append("no wireless client could be tied to a Deco")
    if state["unplaced"]:
        problems.append(f"{len(state['unplaced'])} client(s) not tied to any Deco")
    if no_band:
        problems.append(f"{no_band} wireless client(s) with an unknown band")
    print("RESULT: " + ("GO" if not problems else "PROBLEMS: " + "; ".join(problems)))
    return 1 if problems else 0


WRITE_OPS = {"block", "locate", "reboot"}


def reboot_ttl():
    """Seconds a queued reboot stays valid; same formula as the Go bridge."""
    return max(120, 4 * max(5, int(os.environ.get("POLL_SECONDS", "15"))))


def error_code(exc):
    return getattr(exc, "error_code", getattr(exc, "code", None))


def retry_delay(interval, failures):
    """Seconds to wait before the next poll.

    The bridge marks every AP offline after 2 minutes without data, so the
    first retries are quick. Later ones back off, to not hammer the login.
    """
    if failures == 0:
        return interval
    quick = (5, 10, 20)
    if failures <= len(quick):
        return quick[failures - 1]
    return min(interval * 2 ** min(failures - len(quick), 5), 300)


def try_writes(deco, data_dir, state, ops):
    """Run each allowed op on its own, so a refused write never stops polling.

    An op that fails is removed from ops until the poller restarts.
    """
    for op in sorted(ops) or [""]:
        try:
            apply_writes(deco, data_dir, state, {op} & ops, ops)
        except Exception as exc:  # noqa: BLE001 - reads must go on
            # Type and code only: messages could carry the session token.
            print(f"write: {op} failed ({type(exc).__name__}, code {error_code(exc)}); "
                  "turned off until restart", flush=True)
            ops.discard(op)


def apply_writes(deco, data_dir, state, ops, allowed=None):
    """Apply the UniFi actions the bridge queued, where WRITE_OPS allows them.

    Queued ops the allowlist forbids are dropped, not retried: the bridge only
    queues allowed ops, so a forbidden one means the allowlist shrank since.
    """
    allowed = ops if allowed is None else allowed
    ttl = reboot_ttl()
    reboots = [] if "reboot" in allowed - ops else os.listdir(data_dir)
    for name in sorted(f for f in reboots if f.startswith("cmd-reboot-") and f.endswith(".json")):
        full = os.path.join(data_dir, name)
        try:
            with open(full) as f:
                cmd = json.load(f)
        except FileNotFoundError:
            continue  # the bridge swept it first
        except (OSError, ValueError, AttributeError, TypeError):
            cmd = None
        target, problem = "", ""
        if not isinstance(cmd, dict):
            problem = "malformed"
        else:
            raw_target = cmd.get("deco")
            target = mac(raw_target) if isinstance(raw_target, str) else ""
            raw_time = cmd.get("time")
            # Missing, zero, non-numeric, or future time counts as expired.
            if isinstance(raw_time, bool) or not isinstance(raw_time, (int, float)) or raw_time == 0:
                problem = "expired"
            else:
                age = time.time() - raw_time
                if age < 0 or age > ttl:
                    problem = "expired"
        # Removed before sending: rebooting the main Deco cuts the connection,
        # and a command still queued after that error would reboot it again.
        try:
            os.remove(full)
        except FileNotFoundError:
            continue  # the bridge swept it first
        if problem:
            print(f"write: dropped {name} ({problem})", flush=True)
            continue
        if "reboot" not in ops:
            print(f"write: dropped {name} (not in WRITE_OPS)", flush=True)
            continue
        node = next((n for n in state.get("nodes", []) if mac(n.get("mac")) == target), None)
        if not target or node is None:
            print(f"write: dropped {name} (unknown target {target or '?'})", flush=True)
            continue
        role = node.get("role")
        if role != "slave":
            print(f"write: refused reboot of {target} (role {role!r}, only slave Decos may reboot)", flush=True)
            continue
        deco.request("admin/device", "system",
                     {"operation": "reboot", "params": {"mac_list": [{"mac": router_mac(target)}]}})
        print(f"write: rebooted {target}", flush=True)

    try:
        with open(os.path.join(data_dir, "intent.json")) as f:
            intent = json.load(f)
    except (OSError, ValueError):
        return

    if "block" in ops and isinstance(intent.get("blocked"), list):
        want = {mac(m) for m in intent["blocked"] if m}
        listed = deco.request("admin/client", "black_list", {"operation": "list"})
        have = {mac(c.get("mac")) for c in items(listed, "client_list")}
        known = {c["mac"]: c for n in state["nodes"] for c in n["clients"]}
        for m in sorted(want - have):
            c = known.get(m, {})
            entry = {"mac": router_mac(m),
                     "name": b64encode((c.get("name") or m).encode()).decode(),
                     "client_type": c.get("client_type") or "other"}
            deco.request("admin/client", "black_list",
                         {"operation": "block", "params": {"client_list": [entry]}})
            print(f"write: blocked {m}", flush=True)
        for m in sorted(have - want):
            deco.request("admin/client", "black_list",
                         {"operation": "unblock", "params": {"client_list": [router_mac(m)]}})
            print(f"write: unblocked {m}", flush=True)

    if "locate" in ops and isinstance(intent.get("locate"), dict):
        # The Deco LED is mesh-wide, so locate on any AP turns every LED off.
        want_led = not any(intent["locate"].values())
        led = deco.request("admin/device", "led", READ)
        settings = led.get("settings") if isinstance(led.get("settings"), dict) else led
        if isinstance(settings, dict) and "enable" in settings and bool(settings["enable"]) != want_led:
            deco.request("admin/device", "led", {"operation": "write", "params": {"enable": want_led}})
            print(f"write: mesh LEDs {'on' if want_led else 'off (locate)'}", flush=True)


class Summary:
    """One log line roughly every 5 minutes, instead of a line per poll."""

    def __init__(self, period=300, clock=time.monotonic):
        self.period, self.clock = period, clock
        self.since = clock()
        self.polls, self.failures, self.poll_ms = 0, 0, []

    def record(self, poll_ms=None):
        """Count one poll (poll_ms=None means it failed) and summarize when due."""
        if poll_ms is None:
            self.failures += 1
        else:
            self.polls += 1
            self.poll_ms.append(poll_ms)
        now = self.clock()
        if now - self.since < self.period:
            return
        ms = sorted(self.poll_ms)
        line = f"last {round(now - self.since)}s: {self.polls} polls, {self.failures} failures"
        if ms:
            line += f", poll_ms median {ms[len(ms) // 2]} max {ms[-1]}"
        print(line, flush=True)
        self.since, self.polls, self.failures, self.poll_ms = now, 0, 0, []


def write_state(path, state):
    tmp = path + ".tmp"
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        json.dump(state, f)
    os.replace(tmp, path)


def run(connect, path, interval, ops, *, sleep=time.sleep, clock=time.monotonic, cycles=None):
    """Poll forever (or for `cycles` polls, in tests), keeping `path` fresh."""
    deco, failures, seq = None, 0, 0
    net_fails = 0  # consecutive polls this session lost to transport errors
    summary = Summary(clock=clock)
    wlan_cache, client_mode = WlanCache(), ClientMode()
    deadline = None  # fixed-rate schedule anchor: when this poll was due
    while cycles is None or cycles > 0:
        cycles = None if cycles is None else cycles - 1
        if deadline is None:
            deadline = clock()
        stage = "login"
        try:
            if deco is None:
                deco = connect()
                wlan_cache.clear()  # the Wi-Fi may have changed while we were out
                client_mode.clear()  # and the single-read shortcut re-earns its keep
            stage = "read"
            state = snapshot(deco, wlan_cache, client_mode)
            state["seq"] = seq  # lets the bridge skip informs for unchanged data
            seq += 1
            write_state(path, state)
            failures, net_fails = 0, 0
            summary.record(state["poll_ms"])
            if ops:
                try_writes(deco, os.path.dirname(path) or ".", state, ops)
        except Exception as exc:  # noqa: BLE001 - keep polling through anything
            # Type and code only: messages could carry the session token.
            failures += 1
            summary.record()
            if transient(exc) and deco is not None and net_fails == 0:
                net_fails = 1  # keep the session: one lost poll is not an eviction
            else:
                deco, net_fails = None, 0  # auth/API error, or repeated: log in again
            print(f"poll failed at {getattr(exc, 'endpoint', stage)} "
                  f"({type(exc).__name__}, code {error_code(exc)}), attempt {failures}",
                  flush=True)
        if failures:
            deadline = None  # re-anchor on the next success; never burst to catch up
            sleep(retry_delay(interval, failures))
        else:
            # Fixed rate: each poll is due `interval` after the last was due,
            # so the time the reads take no longer stretches the cadence. A
            # 5s idle floor keeps a slow Deco from being polled back-to-back.
            deadline += interval
            wait = deadline - clock()
            if wait < 5:
                wait, deadline = 5, clock() + 5
            sleep(wait)


def main():
    from tplink_deco_api import DecoClient

    def connect():
        deco = upgrade_transport(
            DecoClient(os.environ["DECO_HOST"], "admin", os.environ["DECO_PASSWORD"]))
        deco.login()
        return deco

    if "--check" in sys.argv:
        return report(snapshot(connect()))

    path = (os.environ.get("STATE_FILE")
            or os.path.join(os.environ.get("DATA_DIR", "/data"), "deco.json"))
    interval = max(5, int(os.environ.get("POLL_SECONDS", "15")))
    ops = {o.strip().lower() for o in os.environ.get("WRITE_OPS", "").split(",") if o.strip()}
    for unknown in sorted(ops - WRITE_OPS):
        print(f"WRITE_OPS: unknown op {unknown!r} ignored (known: {', '.join(sorted(WRITE_OPS))})",
              flush=True)
    ops &= WRITE_OPS
    run(connect, path, interval, ops)


if __name__ == "__main__":
    sys.exit(main())
