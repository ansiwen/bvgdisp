# Checks how bvgdisp.py reads an API response, in the MicroPython unix
# port: the status line and headers in _recv_buf, the Date header that sets
# the clock, the timestamps with their time zones, the departures and the
# choice of the warning. efa-proxy has to send what these read. Also the
# fetch task's reset after 30 minutes of only network errors.
#
#   micropython tools/test_parse.py
import sys, builtins
ROOT = (sys.argv[0].rsplit("/", 1)[0] if "/" in sys.argv[0] else ".") + "/.."
sys.path.insert(0, ROOT + "/src")


class Stub:  # any hardware module, object or call; the panel is 128x64
    def __init__(self, *a, **k): pass
    def __call__(self, *a, **k): return Stub()
    def __getattr__(self, name):
        return (lambda: (128, 64)) if name == "get_bounds" else Stub()
for name in ("picographics", "hub75", "hw_conf", "machine", "network"):
    sys.modules[name] = Stub()

src = open(ROOT + "/src/bvgdisp.py").read()
src = src[:src.index("# Start the event loop")].replace("\nbanner()\n", "\n")
# the unix port can't compile asm_thumb, and nothing is drawn here
asm = src.index("@micropython.asm_thumb\ndef blit_asm(")
src = src[:asm] + "def blit_asm(p, pen): pass\n\n" + src[src.index("@micropython.viper\ndef blit(", asm):]
g = {"__name__": "bvgdisp",
     "memoryview": lambda o: builtins.memoryview(bytearray(4) if isinstance(o, Stub) else o)}
exec(src, g)

# the clock
assert g["parse_http_date"]("Mon, 05 Jan 2026 19:17:30 GMT") == (2026, 1, 5, 0, 19, 17, 30, 0)
for bad in ("Mon, 05 Foo 2026 19:17:30 GMT", "Mon, 05 anF 2026 19:17:30 GMT"):
    try:
        g["parse_http_date"](bad)
        raise AssertionError(bad)
    except ValueError:
        pass

# timestamps: 2026-01-04 03:46:00 UTC is 1767498360
iso = g["parse_iso_to_epoch"]
for s in ("2026-01-04T04:46:00+01:00", "2026-01-04T03:46:00Z", "2026-01-04T03:46:00",
          "2026-01-03T22:16:00-05:30"):
    assert iso(s) == 1767498360, (s, iso(s))

# the response in _recv_buf
buf = g["_recv_buf"]
def response(head, body=b""):
    data = head.replace(b"\n", b"\r\n") + b"\r\n" + body
    buf[:len(data)] = data
    n = len(data)
    return n, g["find_bytes"](buf, 0, n, b"\r\n\r\n", 4)
n, end = response(b"HTTP/1.1 200 OK\nDATE:  Mon, 05 Jan 2026 19:17:30 GMT\nX: y\n")
assert g["http_status"](end) == 200
# header names in any case; the value without the spaces before it
assert g["http_header"](b"\r\ndate:", end) == "Mon, 05 Jan 2026 19:17:30 GMT"
assert g["http_header"](b"\r\nx:", end) == "y"  # the last header
assert g["http_header"](b"\r\nlocation:", end) is None
n, end = response(b"HTTP/1.0 503 Service Unavailable\n")
assert g["http_status"](end) == 503

# departures: bad entries are skipped one by one
deps = [
    {"when": "2026-01-04T04:46:00+01:00", "direction": "S+U Alexanderplatz (Berlin) [Endstelle]",
     "line": {"name": "U5", "product": "subway", "color": {"bg": "#7e5330"}}},
    {"when": None, "direction": "cancelled", "line": {"name": "U5", "product": "subway"}},
    {"when": "2026-01-04T04:47:00+01:00", "direction": None, "line": {"name": "M10", "product": "tram"}},
    {"when": "2026-01-04T04:48:00+01:00", "direction": "Filtered", "line": {"name": "N5", "product": "bus"}},
    {"when": "2026-01-04T04:49:00+01:00", "direction": "Hönow", "line": {"name": "X9", "product": "bus", "color": None}},
    {"when": "2026-01-04T04:50:00+01:00", "direction": "Ruhleben", "line": {"name": "S1", "product": "suburban", "color": {"bg": "#0a0"}}},
]
assert g["parse_departures"](deps, ["N5"]) == [
    ("U5", "subway", "S+U Alexanderplatz", 1767498360, (126, 83, 48)),
    ("X9", "bus", "Hönow", 1767498540, None),
    ("S1", "suburban", "Ruhleben", 1767498600, (0, 170, 0)),
], g["parse_departures"](deps, ["N5"])

# the warning: the highest priority of at least 100 that is valid now,
# the first of equal ones
now = 1767498360
warnings = [
    {"priority": 50, "summary": "Low", "text": "too low"},
    {"priority": 100, "summary": "First", "text": "shown\nnot this line"},
    {"priority": 100, "summary": "Second", "text": "same priority, later"},
    {"priority": 200, "summary": "Over", "text": "x", "validUntil": "2026-01-04T04:45:59+01:00"},
    {"priority": 200, "summary": "Later", "text": "x", "validFrom": "2026-01-04T04:46:01+01:00"},
    {"summary": "Bad", "text": "no priority"},
]
assert g["pick_warning"](warnings, now) == "First: shown *** ", g["pick_warning"](warnings, now)
warnings.append({"priority": 150, "summary": "Now", "text": "x (Berlin)",
                 "validFrom": "2026-01-04T04:46:00+01:00", "validUntil": None})
assert g["pick_warning"](warnings, now) == "Now: x *** "
assert g["pick_warning"]([], now) == ""
assert g["pick_warning"](warnings[:1], now) == ""  # below 100 alone

# The safety net: the fetch task resets the device after 30 minutes with
# the WiFi connected but only network errors, for a chip that passes
# nothing. Not while the WiFi is down (then it reconnects, and power cycles
# the chip), nor when the API answers with an error (a reset can't help).
# Real data_fetch_task(), with a fake clock that jumps 5 s per reading.
import time, asyncio
class Reset(BaseException): pass
class Stop(BaseException): pass  # BaseException: the task catches Exception
clock = [0, 0]  # now, when to stop
def ticks_ms():
    clock[0] += 5000
    if clock[0] > clock[1]:
        raise Stop
    return clock[0]
class fake_time:
    ticks_ms = ticks_ms
    ticks_add = time.ticks_add
    ticks_diff = time.ticks_diff
    time = time.time
class fake_asyncio:
    TimeoutError = asyncio.TimeoutError
    wait_for = asyncio.wait_for
    def sleep(s): return asyncio.sleep_ms(0)
class fake_wlan:
    up_from = 0  # clock time the WiFi connects at
    def isconnected(self): return clock[0] >= fake_wlan.up_from
    def status(self): return 3 if self.isconnected() else -1
    def __getattr__(self, name): return lambda *a, **k: None
logged = []
class fake_crashlog:
    def write(text): logged.append(text)
    def print_error(msg, e): pass
class fake_machine:
    def reset(): raise Reset
async def no_answer(request, when):
    raise OSError(113)  # EHOSTUNREACH
async def refused(request, when):
    raise OSError(104)  # ECONNRESET: a server, eg. an efa-proxy, that is down
async def tls_error(request, when):
    # eg. https:// to a plain HTTP server: MBEDTLS_ERR_SSL_INVALID_RECORD
    raise OSError(-0x7200, "SSL - An invalid SSL record was received")
async def answer_ok(request, when):
    return response(b"HTTP/1.1 200 OK\nDate: Mon, 05 Jan 2026 19:17:30 GMT\n",
                    b'{"departures": []}')[0]
async def answer_503(request, when):
    return response(b"HTTP/1.1 503 Service Unavailable\n")[0]
g.update({"time": fake_time, "asyncio": fake_asyncio, "_wlan": fake_wlan(),
          "crashlog": fake_crashlog, "machine": fake_machine})
def fetch_until_reset(http_get, wifi_up_from=0, hours=2):
    g["http_get"] = http_get
    fake_wlan.up_from = wifi_up_from
    clock[0], clock[1] = 0, hours * 3600000
    del logged[:]
    try:
        asyncio.run(g["data_fetch_task"]())
    except Reset:
        return clock[0]
    except Stop:
        return None
MIN = 60000
t = fetch_until_reset(no_answer)
assert t and 30 * MIN < t <= 31 * MIN, t
# logged once, at 5 minutes, not again for the reset
assert len(logged) == 1 and "no data" in logged[0], logged
assert fetch_until_reset(no_answer, 3 * 3600000) is None, "reset while the WiFi is down"
# after an hour without WiFi: 30 minutes after it was last seen down (a
# round of up to 20 s before it's back), not at once
t = fetch_until_reset(no_answer, 60 * MIN)
assert t and 89 * MIN < t <= 91 * MIN, t
assert fetch_until_reset(answer_503) is None, "reset while the API answers"
assert fetch_until_reset(refused) is None, "reset while the server refuses"
assert fetch_until_reset(tls_error) is None, "reset while the server answers TLS"
g["_dep_data"] = None
assert fetch_until_reset(answer_ok) is None and g["_dep_data"] == [], "reset with data"
# a bad API_URL is a ValueError from make_request(): a reset can't fix it
g["settings"]._save = lambda: None  # not to this machine's /settings.json
g["settings"].set("API_URL", "ftp://example.org")
assert fetch_until_reset(no_answer) is None, "reset for a bad API_URL"
print("OK")
