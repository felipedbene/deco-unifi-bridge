"""A made-up two-Deco mesh, shaped like the BE65 responses in tplink-deco-api's docs."""
from base64 import b64encode

b = lambda s: b64encode(s.encode()).decode()
NODES = [
    {"mac": "3C-64-CF-00-00-01", "device_id": "ID-OFFICE", "custom_nickname": b("Deco Office"), "device_ip": "10.0.1.31",
     "device_model": "BE63", "software_ver": "test", "role": "master", "group_status": "connected"},
    {"mac": "3C-64-CF-00-00-02", "device_id": "ID-LIVING", "custom_nickname": b("Deco Living"), "device_ip": "10.0.1.32",
     "device_model": "BE63", "software_ver": "test", "role": "slave", "group_status": "connected"},
]


def _c(n, name, host, band, net="main", wired=False, online=True):
    return {"mac": f"AA-BB-CC-00-00-{n:02X}", "ip": f"10.0.1.{100 + n}", "name": b(name), "access_host": host,
            "wire_type": "wired" if wired else "wireless", "connection_type": "wired" if wired else band,
            "interface": net, "online": online, "up_speed": 12, "down_speed": 340}


CLIENTS = [
    _c(1, "Pixel", "ID-OFFICE", "band5"), _c(2, "MacBook", "ID-OFFICE", "band6"),
    _c(3, "Thermostat", "ID-LIVING", "band2_4", "iot"), _c(4, "TV", "ID-LIVING", "band5"),
    _c(5, "NAS", "ID-OFFICE", "", wired=True), _c(6, "Old phone", "ID-OFFICE", "band5", online=False),
]


def _band(ch, width):
    return {"host": {"ssid": b("BeneHome"), "password": b("SECRET-PW"), "enable": True, "channel": ch,
                     "channel_width": width}, "guest": {"ssid": b("Guest"), "password": b("SECRET-PW"), "enable": False}}


WLAN = {"band2_4": _band(6, "HT20"), "band5_1": _band(44, "HT160"), "band6": _band(37, "HT320"),
        "iot": {"host": {"ssid": b("BeneIoT"), "password": b("SECRET-PW"), "enable": True, "enable_2g": True, "enable_5g": False}}}


class FakeDeco:
    """per_node=False mimics firmware that ignores device_mac and returns everyone.

    writable names the non-read operations a test allows ("list", "block",
    "unblock", "reboot", "write"); anything else still trips the assert.
    """

    def __init__(self, per_node=True, writable=(), on_request=None, default_access_host=True):
        self.per_node = per_node
        self.default_access_host = default_access_host  # does "default" fill access_host?
        self.writable = set(writable)
        self.blocked = {}  # router MAC -> block entry
        self.rebooted = []
        self.led = True
        self.calls = []  # (form, device_mac or None) per request, reads and writes
        self.on_request = on_request  # hook: inject latency or raise a failure

    def count(self, form):
        return sum(1 for f, _ in self.calls if f == form)

    def request(self, path, form, data):
        self.calls.append((form, (data.get("params") or {}).get("device_mac")))
        if self.on_request:
            self.on_request(path, form, data)
        op = data["operation"]
        if op != "read":
            assert op in self.writable, f"operation {op!r}: the poller must never write"
            return self._write(path, form, op, data.get("params") or {})
        if form == "device_list":
            return {"device_list": NODES}
        if form == "wlan":
            return WLAN
        if form == "led":
            return {"settings": {"enable": self.led}}
        device_mac = data["params"]["device_mac"]
        if device_mac == "default":  # one list for the whole mesh
            keep = self.default_access_host
            return {"client_list": [c if keep else {**c, "access_host": ""} for c in CLIENTS]}
        want = next(n["device_id"] for n in NODES if n["mac"] == device_mac)
        return {"client_list": [c for c in CLIENTS if not self.per_node or c["access_host"] == want]}

    def _write(self, path, form, op, params):
        if (path, form) == ("admin/client", "black_list"):
            if op == "list":
                return {"client_list": list(self.blocked.values())}
            if op == "block":
                for entry in params["client_list"]:
                    self.blocked[entry["mac"]] = entry
                return {}
            if op == "unblock":
                for m in params["client_list"]:
                    self.blocked.pop(m, None)
                return {}
        if (path, form, op) == ("admin/device", "system", "reboot"):
            self.rebooted += [e["mac"] for e in params["mac_list"]]
            return {}
        if (path, form, op) == ("admin/device", "led", "write"):
            self.led = bool(params["enable"])
            return {}
        raise AssertionError(f"unexpected write {path} {form} {op}")
