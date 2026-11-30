# Checks that settings.set() and the loading of settings.json clean bad
# values, such as the null that the web UI stores for an empty number field,
# in the MicroPython unix port:
#
#   micropython tools/test_settings.py
import sys
ROOT = (sys.argv[0].rsplit("/", 1)[0] if "/" in sys.argv[0] else ".") + "/.."
sys.path.insert(0, ROOT + "/src")
import settings

settings.SETTINGS_FILE = "/tmp/test_settings.json"  # not a real device's
settings._save = lambda: None
settings.get()

settings.set({"WALK_DELAY": None, "NIGHT_DIMMING": 15, "TIMEZONE": "1",
              "FETCH_DELAY": 1, "WIFI_SSID": None, "COLORED": 1,
              "FILTERED": "U5", "STATION_ID": "de:08212:1011",
              "ETA_CORRECTION": float("nan"), "WARN_PAUSE": True})
g = settings.get
assert g("WALK_DELAY") == 0, g("WALK_DELAY")  # kept
assert g("NIGHT_DIMMING") == 10  # clamped
assert g("TIMEZONE") == 1  # kept
assert g("FETCH_DELAY") == 5
assert g("WIFI_SSID") == ""
assert g("COLORED") is True
assert g("FILTERED") == []
assert g("STATION_ID") == "de:08212:1011"
assert g("ETA_CORRECTION") == 0
assert g("WARN_PAUSE") == 30
settings.set({"ETA_CORRECTION": 500, "WARN_DURATION": 99999, "FETCH_DELAY": 9999})
assert (g("ETA_CORRECTION"), g("WARN_DURATION"), g("FETCH_DELAY")) == (120, 3600, 600)
settings.set("WALK_DELAY", 7)
assert g("WALK_DELAY") == 7
settings.set({"STATION_ID": 900100003, "NOT_A_KEY": 1})
assert g("STATION_ID") == 900100003 and g("NOT_A_KEY") is None

# a settings.json from before the cleaning, or edited by hand
open(settings.SETTINGS_FILE, "w").write('{"WALK_DELAY": null, "FETCH_DELAY": 99999, "WIFI_SSID": "x"}')
settings._settings = None
assert g("WALK_DELAY") == 0 and g("FETCH_DELAY") == 600 and g("WIFI_SSID") == "x"
open(settings.SETTINGS_FILE, "w").write("[1]")
settings._settings = None
assert g("WIFI_SSID") == ""
print("OK")
