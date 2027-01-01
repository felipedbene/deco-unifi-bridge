import json
import sys
import time
from pathlib import Path

import pytest
from tplink_deco_api import DecoClient
from tplink_deco_api.exceptions import ApiError, TransportError

sys.path.insert(0, str(Path(__file__).parent / "testdata"))
import fake_deco
import poller


def placed(state):
    return {n["name"]: sorted(c["name"] for c in n["clients"]) for n in state["nodes"]}


WANT = {"Deco Office": ["MacBook", "NAS", "Pixel"], "Deco Living": ["TV", "Thermostat"]}


def test_clients_land_on_their_deco():
    for per_node in (True, False):
        state = poller.snapshot(fake_deco.FakeDeco(per_node))
        assert placed(state) == WANT and not state["unplaced"]
        assert poller.report(state) == 0


def test_unknown_owner_is_not_guessed(monkeypatch):
    monkeypatch.setattr(fake_deco, "CLIENTS", [{**fake_deco.CLIENTS[0], "access_host": "1"}])
    deco = fake_deco.FakeDeco(per_node=False)
    deco.request = lambda p, f, d, r=deco.request: (
        {"client_list": fake_deco.CLIENTS} if f == "client_list" else r(p, f, d))
    state = poller.snapshot(deco)
    assert len(state["unplaced"]) == 1 and poller.report(state) == 1


def test_mlo_client_gets_highest_band():
    assert poller.band("band5+band6") == "6g"
    assert poller.band("band2_4+band5") == "5g"
    assert poller.band("band2_4") == "2g"
    assert poller.band("something_else") == ""


def test_no_passwords_written():
    out = json.dumps(poller.snapshot(fake_deco.FakeDeco()))
    assert "SECRET-PW" not in out and fake_deco.b("SECRET-PW") not in out


def test_block_diff_is_applied_and_idempotent(tmp_path):
    deco = fake_deco.FakeDeco(writable={"list", "block", "unblock"})
    state = poller.snapshot(deco)
    (tmp_path / "intent.json").write_text(json.dumps({"blocked": ["aa:bb:cc:00:00:01"]}))
    for _ in range(2):  # second pass must be a no-op, not a re-block
        poller.apply_writes(deco, str(tmp_path), state, {"block"})
        entry = deco.blocked["AA-BB-CC-00-00-01"]
        assert entry["name"] == fake_deco.b("Pixel") and entry["client_type"]
        assert len(deco.blocked) == 1
    (tmp_path / "intent.json").write_text(json.dumps({"blocked": []}))
    poller.apply_writes(deco, str(tmp_path), state, {"block"})
    assert not deco.blocked


def test_reboot_and_locate(tmp_path):
    deco = fake_deco.FakeDeco(writable={"reboot", "write"})
    state = poller.snapshot(deco)
    (tmp_path / "cmd-reboot-x-1.json").write_text(
        json.dumps({"deco": "3c:64:cf:00:00:02", "time": int(time.time())}))
    (tmp_path / "intent.json").write_text(json.dumps({"locate": {"3c:64:cf:00:00:01": True}}))
    poller.apply_writes(deco, str(tmp_path), state, {"reboot", "locate"})
    assert deco.rebooted == ["3C-64-CF-00-00-02"] and deco.led is False
    assert not (tmp_path / "cmd-reboot-x-1.json").exists()
    (tmp_path / "intent.json").write_text(json.dumps({"locate": {"3c:64:cf:00:00:01": False}}))
    poller.apply_writes(deco, str(tmp_path), state, {"locate"})
    assert deco.led is True


def test_disallowed_writes_never_reach_the_deco(tmp_path):
    deco = fake_deco.FakeDeco()  # asserts on any non-read operation
    state = poller.snapshot(deco)
    (tmp_path / "intent.json").write_text(
        json.dumps({"blocked": ["aa:bb:cc:00:00:01"], "locate": {"x": True}}))
    (tmp_path / "cmd-reboot-x-1.json").write_text(
        json.dumps({"deco": "3c:64:cf:00:00:02", "time": int(time.time())}))
    poller.apply_writes(deco, str(tmp_path), state, set())
    assert not (tmp_path / "cmd-reboot-x-1.json").exists()  # dropped, not retried


class RefusingDeco(fake_deco.FakeDeco):
    def request(self, path, form, data):
        if form in ("led", "system"):
            raise ConnectionError("refused")
        return super().request(path, form, data)


def test_failed_write_is_contained_and_reboot_is_sent_once(tmp_path):
    deco = RefusingDeco(writable={"list", "block"})
    state = poller.snapshot(deco)
    (tmp_path / "cmd-reboot-x-1.json").write_text(
        json.dumps({"deco": "3c:64:cf:00:00:02", "time": int(time.time())}))
    (tmp_path / "intent.json").write_text(
        json.dumps({"blocked": ["aa:bb:cc:00:00:01"], "locate": {"x": True}}))
    ops = {"block", "locate", "reboot"}
    poller.try_writes(deco, str(tmp_path), state, ops)
    assert ops == {"block"} and len(deco.blocked) == 1
    assert not (tmp_path / "cmd-reboot-x-1.json").exists()


def reboot_cmd(path, deco="3c:64:cf:00:00:02", **fields):
    path.write_text(json.dumps({"deco": deco, "time": int(time.time()), **fields}))
    return path


@pytest.mark.parametrize("stamp", ["old", "future", "missing", "zero", "text"])
def test_stale_reboot_is_dropped_and_removed(tmp_path, capsys, stamp):
    deco = fake_deco.FakeDeco(writable={"reboot"})
    state = poller.snapshot(deco)
    now = int(time.time())
    fields = {
        "old": {"time": now - 121},
        "future": {"time": now + 60},
        "missing": {},
        "zero": {"time": 0},
        "text": {"time": "soon"},
    }[stamp]
    path = reboot_cmd(tmp_path / "cmd-reboot-old-1.json", **fields)
    if stamp == "missing":
        path.write_text(json.dumps({"deco": "3c:64:cf:00:00:02"}))
    poller.apply_writes(deco, str(tmp_path), state, {"reboot"})
    assert not path.exists() and deco.rebooted == []
    assert "(expired)" in capsys.readouterr().out


def test_master_reboot_is_refused_and_removed(tmp_path, capsys):
    deco = fake_deco.FakeDeco(writable={"reboot"})
    state = poller.snapshot(deco)
    path = reboot_cmd(tmp_path / "cmd-reboot-master-1.json", deco="3c:64:cf:00:00:01")
    poller.apply_writes(deco, str(tmp_path), state, {"reboot"})
    assert not path.exists() and deco.rebooted == []
    out = capsys.readouterr().out
    assert "refused reboot" in out and "'master'" in out


def test_missing_reboot_file_does_not_disable_op(tmp_path, monkeypatch):
    deco = fake_deco.FakeDeco(writable={"reboot"})
    state = poller.snapshot(deco)
    reboot_cmd(tmp_path / "cmd-reboot-ok-2.json")
    monkeypatch.setattr(poller.os, "listdir",
                        lambda _d: ["cmd-reboot-gone-1.json", "cmd-reboot-ok-2.json"])
    ops = {"reboot"}
    poller.try_writes(deco, str(tmp_path), state, ops)
    assert ops == {"reboot"}
    assert deco.rebooted == ["3C-64-CF-00-00-02"]


def test_malformed_reboot_file_is_dropped_without_disabling_op(tmp_path, capsys):
    deco = fake_deco.FakeDeco(writable={"reboot"})
    state = poller.snapshot(deco)
    bad = tmp_path / "cmd-reboot-bad-1.json"
    bad.write_text("[]")
    good = reboot_cmd(tmp_path / "cmd-reboot-ok-2.json")
    ops = {"reboot"}
    poller.try_writes(deco, str(tmp_path), state, ops)
    assert ops == {"reboot"}
    assert not bad.exists() and not good.exists()
    assert deco.rebooted == ["3C-64-CF-00-00-02"]
    assert "(malformed)" in capsys.readouterr().out


def test_first_retries_are_quick_then_back_off():
    waits = [poller.retry_delay(15, n) for n in range(10)]
    assert waits == [15, 5, 10, 20, 30, 60, 120, 240, 300, 300]


class Clock:
    """A fake monotonic clock whose sleep() just advances time."""

    def __init__(self, start=0.0):
        self.now = start
        self.sleeps = []

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.sleeps.append(seconds)
        self.now += seconds


def run_poller(tmp_path, connect, cycles, interval=15, clock=None):
    clock = clock or Clock()
    path = str(tmp_path / "deco.json")
    poller.run(connect, path, interval, set(), sleep=clock.sleep, clock=clock, cycles=cycles)
    return path, clock


def test_state_carries_seq_and_per_read_timings(tmp_path):
    deco = fake_deco.FakeDeco()
    path, clock = run_poller(tmp_path, lambda: deco, cycles=3)
    state = json.load(open(path))
    assert state["seq"] == 2  # third poll, counted from 0
    assert isinstance(state["poll_ms"], int) and state["poll_ms"] >= 0
    # By poll 3 the single-read mode is verified and wlan comes from the cache.
    assert set(state["read_ms"]) == {"device_list", "client_list_default"}
    assert clock.sleeps == [15, 15, 15]


def test_time_is_stamped_before_the_client_reads(tmp_path, monkeypatch):
    now = {"t": 1000}
    monkeypatch.setattr(poller.time, "time", lambda: now["t"])
    tick = lambda *a: now.__setitem__("t", now["t"] + 2)  # every request takes 2s
    path, _ = run_poller(tmp_path, lambda: fake_deco.FakeDeco(on_request=tick), cycles=1)
    # device_list ended at 1002; the stamp must not age by the 2 client reads
    # and the wlan read that follow (snapshot ends at 1008).
    assert json.load(open(path))["time"] == 1002


def test_failure_names_the_endpoint(tmp_path, capsys):
    def boom(path, form, data):
        if form == "wlan":
            raise ConnectionError("token-like secret")

    logins = []

    def connect():
        logins.append(1)
        return fake_deco.FakeDeco(on_request=boom)

    run_poller(tmp_path, connect, cycles=3)
    out = capsys.readouterr().out
    assert "poll failed at wlan (ConnectionError, code None)" in out
    assert "secret" not in out  # messages may carry tokens; never logged
    # Poll 1 fails but keeps the session; poll 2's repeated transport failure
    # drops it; poll 3 logs in again.
    assert len(logins) == 2


def test_a_single_transport_blip_is_absorbed(tmp_path, capsys):
    blips = {"left": 1}

    def flaky(path, form, data):
        if form == "wlan" and blips["left"]:
            blips["left"] -= 1
            raise ConnectionError("blip")

    logins = []

    def connect():
        logins.append(1)
        return fake_deco.FakeDeco(on_request=flaky)

    path, _ = run_poller(tmp_path, connect, cycles=2)
    out = capsys.readouterr().out
    assert "read wlan: retrying once (ConnectionError" in out
    assert "poll failed" not in out and len(logins) == 1
    assert json.load(open(path))["seq"] == 1  # both polls succeeded


def test_api_errors_cost_a_relogin_immediately(tmp_path, capsys):
    def evicted(path, form, data):
        if form == "device_list":
            raise ApiError(-40401)

    logins = []

    def connect():
        logins.append(1)
        return fake_deco.FakeDeco(on_request=evicted)

    run_poller(tmp_path, connect, cycles=2)
    out = capsys.readouterr().out
    assert out.count("poll failed at device_list (ApiError, code -40401)") == 2
    assert "retrying" not in out  # API errors are never retried in place
    assert len(logins) == 2


def test_wlan_is_read_every_twenty_polls_and_still_written_each_poll(tmp_path):
    deco = fake_deco.FakeDeco()
    path, _ = run_poller(tmp_path, lambda: deco, cycles=21)
    assert deco.count("wlan") == 2  # polls 1 and 21
    assert deco.count("device_list") == 21  # everything else stays per-poll
    state = json.load(open(path))
    assert state["wlans"] and state["seq"] == 20  # the cached copy is still written


def test_a_failed_wlan_refresh_keeps_the_cached_copy(tmp_path, capsys):
    deco = fake_deco.FakeDeco()

    def dies_after_first(path, form, data):
        if form == "wlan" and deco.count("wlan") > 1:
            raise ConnectionError("down")

    deco.on_request = dies_after_first
    path, _ = run_poller(tmp_path, lambda: deco, cycles=21)
    state = json.load(open(path))
    assert state["seq"] == 20 and state["wlans"]  # no poll failed, wlans never blank
    assert "keeping the cached copy" in capsys.readouterr().out


def test_a_relogin_refreshes_the_wlan_cache(tmp_path, capsys):
    deco = fake_deco.FakeDeco()

    def evict_once(path, form, data):
        if form == "device_list" and deco.count("device_list") == 2:
            raise ApiError(-1)

    deco.on_request = evict_once
    run_poller(tmp_path, lambda: deco, cycles=3)
    assert deco.count("wlan") == 2  # poll 3 re-reads: the re-login cleared the cache


def test_verified_default_read_replaces_the_per_node_reads(tmp_path, capsys):
    deco = fake_deco.FakeDeco()
    path, _ = run_poller(tmp_path, lambda: deco, cycles=3)
    # Poll 1 probes: 2 per-node reads + 1 "default"; polls 2-3 use one read each.
    assert deco.calls.count(("client_list", "default")) == 3
    assert deco.count("client_list") == 5
    assert capsys.readouterr().out.count("places every client") == 1
    state = json.load(open(path))
    assert placed(state) == WANT and not state["unplaced"]


def test_default_without_access_host_stays_per_node(tmp_path, capsys):
    deco = fake_deco.FakeDeco(default_access_host=False)
    path, _ = run_poller(tmp_path, lambda: deco, cycles=3)
    assert deco.calls.count(("client_list", "default")) == 1  # the probe only
    assert deco.count("client_list") == 7  # 3 polls x 2 per-node reads + probe
    assert capsys.readouterr().out.count("keeping per-node reads") == 1
    state = json.load(open(path))
    assert placed(state) == WANT and not state["unplaced"]


def test_an_unplaced_client_in_single_mode_forces_a_reverify(tmp_path, capsys):
    deco = fake_deco.FakeDeco()
    ghost = {**fake_deco.CLIENTS[0], "mac": "AA-BB-CC-00-00-99", "access_host": "nowhere"}
    real = deco.request

    def request(path, form, data):  # the ghost roams in after the first poll
        result = real(path, form, data)
        if (form == "client_list" and (data.get("params") or {}).get("device_mac") == "default"
                and deco.count("device_list") >= 2):
            result = {"client_list": result["client_list"] + [ghost]}
        return result

    deco.request = request
    run_poller(tmp_path, lambda: deco, cycles=3)
    out = capsys.readouterr().out
    assert "re-verifying next poll" in out  # poll 2 couldn't place the ghost
    assert out.count("keeping per-node reads") == 1  # poll 3 verified and stayed


def test_fixed_rate_cadence_subtracts_the_poll_duration(tmp_path):
    clock = Clock()
    tick = lambda *a: setattr(clock, "now", clock.now + 1)  # every read takes 1s
    deco = fake_deco.FakeDeco(on_request=tick)
    run_poller(tmp_path, lambda: deco, cycles=3, clock=clock)
    # Poll 1 makes 5 reads (incl. the "default" probe); polls 2-3 make 2.
    assert clock.sleeps == [10, 13, 13]  # 15s cadence minus the time the reads took


def test_a_slow_deco_is_never_polled_back_to_back(tmp_path):
    clock = Clock()
    tick = lambda *a: setattr(clock, "now", clock.now + 4)  # 20s of reads per poll
    deco = fake_deco.FakeDeco(on_request=tick)
    run_poller(tmp_path, lambda: deco, cycles=2, clock=clock)
    assert clock.sleeps[0] == 5  # overrun: the 5s idle floor, and no catch-up burst


def test_only_statusless_transport_errors_are_transient():
    assert poller.transient(TransportError("x"))
    assert poller.transient(ConnectionError("x"))
    assert not poller.transient(TransportError("x", status_code=403))
    assert not poller.transient(ValueError("x"))


def test_one_summary_line_instead_of_a_line_per_poll(tmp_path, capsys):
    deco = fake_deco.FakeDeco()
    run_poller(tmp_path, lambda: deco, cycles=25)  # 25 polls at 15s = 360s
    lines = capsys.readouterr().out.strip().splitlines()
    summaries = [line for line in lines if "polls" in line]
    assert len(summaries) == 1  # one summary after ~5 min, nothing per poll
    assert "21 polls, 0 failures" in summaries[0] and "median" in summaries[0]
    assert len(lines) == 2  # the only other line: the client_list mode decision


class FakeResp:
    def __init__(self, spec):
        self.status = spec.get("status", 200)
        self.will_close = spec.get("will_close", False)
        self.headers = spec.get("headers", {})
        self._body = json.dumps(spec.get("body", {"error_code": 0})).encode()

    def read(self):
        return self._body


class FakeConn:
    """Scripted connection: each script item is a response spec or an exception."""

    def __init__(self, *script):
        self.script = list(script)
        self.requests = []

    def request(self, method, path, body=None, headers=None):
        self.requests.append((method, path, body, dict(headers or {})))

    def getresponse(self):
        step = self.script.pop(0) if self.script else ConnectionResetError("dead")
        if isinstance(step, Exception):
            raise step
        return FakeResp(step)

    def close(self):
        pass


def keepalive(*conns):
    made = []

    def factory(host, port):
        made.append((host, port))
        return conns[len(made) - 1]

    return poller.KeepAliveTransport(conn_factory=factory), made


URL = "https://10.0.0.1/cgi-bin/luci/;stok=tok/admin/device?form=device_list"


def test_keepalive_reuses_one_connection_and_the_cookie():
    conn = FakeConn({"headers": {"Set-Cookie": "sysauth=abc123; path=/"},
                     "body": {"ok": 1}}, {}, {})
    transport, made = keepalive(conn)
    assert transport._post(URL, b"x") == {"ok": 1}
    transport._post(URL, b"y")
    transport._post(URL, b"z")
    assert made == [("10.0.0.1", 443)]  # one TLS handshake for three posts
    assert conn.requests[0][1].endswith("?form=device_list")
    assert "Cookie" not in conn.requests[0][3]
    assert conn.requests[1][3]["Cookie"] == "sysauth=abc123"


def test_keepalive_retries_once_when_a_reused_connection_dies():
    first = FakeConn({}, ConnectionResetError("idle close"))
    second = FakeConn({"body": {"ok": 2}})
    transport, made = keepalive(first, second)
    transport._post(URL, b"a")
    assert transport._post(URL, b"b") == {"ok": 2}
    assert len(made) == 2 and second.requests[0][2] == b"b"  # resent once, same body


def test_keepalive_never_retries_on_a_fresh_connection():
    transport, made = keepalive(FakeConn(ConnectionResetError("down")))
    with pytest.raises(TransportError):
        transport._post(URL, b"a")
    assert len(made) == 1  # the Deco may have seen the request: don't resend


def test_keepalive_honors_connection_close_and_http_errors():
    transport, made = keepalive(FakeConn({"will_close": True}), FakeConn({"status": 403}),
                                FakeConn({}))
    transport._post(URL, b"a")
    with pytest.raises(TransportError) as caught:
        transport._post(URL, b"b")
    assert caught.value.status_code == 403
    transport._post(URL, b"c")
    assert len(made) == 3  # close header and HTTP error each drop the connection


def test_upgrade_transport_swaps_unless_disabled(monkeypatch):
    monkeypatch.delenv("DECO_KEEPALIVE", raising=False)
    deco = DecoClient("10.0.0.1", "admin", "pw")
    assert isinstance(poller.upgrade_transport(deco)._transport, poller.KeepAliveTransport)
    monkeypatch.setenv("DECO_KEEPALIVE", "off")
    deco = DecoClient("10.0.0.1", "admin", "pw")
    assert not isinstance(poller.upgrade_transport(deco)._transport, poller.KeepAliveTransport)
    monkeypatch.delenv("DECO_KEEPALIVE")
    strange = object()
    assert poller.upgrade_transport(strange) is strange  # incompatible client: no crash


def test_iot_channel_comes_from_a_disabled_radio():
    # A real-world mesh: the main 2.4 GHz network is off, the IoT network rides on
    # that radio, and the Deco still reports the radio's channel.
    wlan = json.loads(json.dumps(fake_deco.WLAN))
    wlan["band2_4"]["host"]["enable"] = False
    got = poller.read_wlans(wlan)
    iot_2g = next(w for w in got if w["kind"] == "iot" and w["band"] == "2g")
    assert iot_2g["channel"] == 6
    assert all(w["band"] != "2g" or w["kind"] == "iot" for w in got)
