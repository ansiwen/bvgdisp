# Checks the WiFi password through the real web server, running in the
# MicroPython unix port with its own settings file: GET never sends it, a
# POST without it keeps the stored one, and with it replaces it (also with
# an empty one, for an open network). tools/test_ui.js checks that the page
# sends it only when it should. It also checks that the routes that need a
# login refuse a request without a session.
#
#   python3 tools/test_wifi_password.py       (after tools/setup.sh)
import hashlib, json, os, socket, subprocess, sys, tempfile, time, urllib.error, urllib.request

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
MP = os.path.join(ROOT, "tools/.deps/micropython/ports/unix/build-standard/micropython")
h = lambda s: hashlib.sha256(s.encode()).hexdigest()

tmp = tempfile.mkdtemp()
settings_file = os.path.join(tmp, "settings.json")
with open(settings_file, "w") as f:
    json.dump({"WIFI_SSID": "home", "WIFI_PASSWORD": "secret"}, f)
with socket.socket() as s:
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
server = os.path.join(tmp, "server.py")
with open(server, "w") as f:
    f.write("""
import sys, asyncio
sys.path.insert(0, %r)
import settings
settings.SETTINGS_FILE = %r
import web_server
async def main():
    await web_server.start_web_server(%d)
    await asyncio.sleep(60)
asyncio.run(main())
""" % (os.path.join(ROOT, "src"), settings_file, port))
proc = subprocess.Popen([MP, server], stdout=subprocess.DEVNULL)
base = "http://127.0.0.1:%d" % port

def call(path, body=None, token=None):
    req = urllib.request.Request(base + path, None if body is None else json.dumps(body).encode(),
                                 {"X-Session": token} if token else {})
    return json.load(urllib.request.urlopen(req, timeout=10))

def stored():
    with open(settings_file) as f:
        return json.load(f)

try:
    for _ in range(50):
        try:
            c = call("/api/auth/challenge")
            break
        except OSError:
            time.sleep(0.1)
    for path, body in (("/api/settings", None), ("/api/settings", {"WALK_DELAY": 9}),
                       ("/api/auth/password", {}), ("/api/restart", {})):
        for token in (None, "bogus"):
            try:
                call(path, body, token)
                raise AssertionError(path + " without a session")
            except urllib.error.HTTPError as e:
                assert e.code == 401, (path, e.code)
    assert "WALK_DELAY" not in stored(), stored()  # only set() writes the file

    ph = h(c["salt"] + "BVGdisp")
    token = call("/api/auth/login", {"nonce": c["nonce"], "response": h(ph + c["nonce"])})["session"]

    got = call("/api/settings", token=token)
    assert got["WIFI_SSID"] == "home" and "WIFI_PASSWORD" not in got, got

    call("/api/settings", {"WIFI_SSID": "home", "WALK_DELAY": 3}, token)
    assert stored()["WIFI_PASSWORD"] == "secret" and stored()["WALK_DELAY"] == 3, stored()
    call("/api/settings", {"WIFI_PASSWORD": "new"}, token)
    assert stored()["WIFI_PASSWORD"] == "new", stored()
    call("/api/settings", {"WIFI_SSID": "other", "WIFI_PASSWORD": ""}, token)
    assert stored()["WIFI_SSID"] == "other" and stored()["WIFI_PASSWORD"] == "", stored()
    print("OK")
finally:
    proc.kill()
