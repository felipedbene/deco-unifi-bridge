import json
import sys
from pathlib import Path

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
    (tmp_path / "cmd-reboot-x-1.json").write_text(json.dumps({"deco": "3c:64:cf:00:00:02"}))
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
    (tmp_path / "cmd-reboot-x-1.json").write_text(json.dumps({"deco": "3c:64:cf:00:00:02"}))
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
    (tmp_path / "cmd-reboot-x-1.json").write_text(json.dumps({"deco": "3c:64:cf:00:00:02"}))
    (tmp_path / "intent.json").write_text(
        json.dumps({"blocked": ["aa:bb:cc:00:00:01"], "locate": {"x": True}}))
    ops = {"block", "locate", "reboot"}
    poller.try_writes(deco, str(tmp_path), state, ops)
    assert ops == {"block"} and len(deco.blocked) == 1
    assert not (tmp_path / "cmd-reboot-x-1.json").exists()


def test_first_retries_are_quick_then_back_off():
    waits = [poller.retry_delay(15, n) for n in range(10)]
    assert waits == [15, 5, 10, 20, 30, 60, 120, 240, 300, 300]


def test_iot_channel_comes_from_a_disabled_radio():
    # A real-world mesh: the main 2.4 GHz network is off, the IoT network rides on
    # that radio, and the Deco still reports the radio's channel.
    wlan = json.loads(json.dumps(fake_deco.WLAN))
    wlan["band2_4"]["host"]["enable"] = False
    got = poller.read_wlans(wlan)
    iot_2g = next(w for w in got if w["kind"] == "iot" and w["band"] == "2g")
    assert iot_2g["channel"] == 6
    assert all(w["band"] != "2g" or w["kind"] == "iot" for w in got)
