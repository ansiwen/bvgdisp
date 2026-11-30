import json
import os

SETTINGS_FILE = "/settings.json"

DEFAULT_SETTINGS = {
    "WIFI_SSID": "",
    "WIFI_PASSWORD": "",
    # also in README and the web UI's fallback (assets/index.html)
    "API_URL": "http://vbb.a6n.de",
    "FILTERED": [],
    "WALK_DELAY": 0,
    "LANGUAGE": "de",  # of the API's texts and the device's own messages
    "COLORED": True,
    "SUBWAY_COLORS": True,
    "STATION_ID": 900100003,
    "SHOW_BUS": True,
    "SHOW_TRAM": True,
    "SHOW_SUBWAY": True,
    "SHOW_REGIONAL": True,
    "SHOW_SUBURBAN": True,
    "SHOW_FERRY": True,
    "SHOW_EXPRESS": True,
    "TIMEZONE": 1,
    "NIGHT_START": "22:00",
    "NIGHT_END": "06:00",
    "NIGHT_DIMMING": 3,
    # seconds between two requests to the API
    "FETCH_DELAY": 10,
    # seconds added to the time left before it's floored to minutes, -120
    # to 120: with 0, 0-59 s shows "now", 60-119 s 1'; with 45, 0-14 s "now",
    # 15-74 s 1'; with -30, 30-89 s "now", and less than 30 s is hidden
    "ETA_CORRECTION": 0,
    # seconds the warning ticker shows (0: never), and pauses in between
    "WARN_DURATION": 45,
    "WARN_PAUSE": 30,
    "PASSWORD_SALT": "e1b917a40fb57d7ee8feb37a626d7ddd",
    "PASSWORD_HASH": "5ab4742e8e8b4cdd1b9df66879fdad290f09a45e5a8de6ce00d5e72eb4bc8048",
}

# The web UI can store null (JS NaN) or a wrong type, and the code reads
# these without checks: set() and _load() clean every value. Ints are
# clamped to their range; other keys must have the type of their default
# (STATION_ID is also a str, a DHID).
_RANGES = {
    "WALK_DELAY": (0, 600),
    "TIMEZONE": (-12, 14),
    "NIGHT_DIMMING": (0, 10),
    "FETCH_DELAY": (5, 600),
    "ETA_CORRECTION": (-120, 120),
    "WARN_DURATION": (0, 3600),
    "WARN_PAUSE": (0, 3600),
}

_settings = None
_updated = False
_version = 0  # counts set() calls, see version()

def _clean(key, v):
    """v as the value of key, or raise ValueError if it can't be one"""
    default = DEFAULT_SETTINGS[key]
    if key in _RANGES:
        lo, hi = _RANGES[key]
        if isinstance(v, bool) or not isinstance(v, (int, float)):
            raise ValueError(key)
        try:
            return min(max(int(v), lo), hi)
        except OverflowError:  # inf, nan
            raise ValueError(key)
    if key == "STATION_ID" and isinstance(v, str) and v:
        return v
    if type(v) is not type(default):
        raise ValueError(key)
    return v


def _load():
    """Load settings from file, merging with defaults"""
    global _settings
    try:
        with open(SETTINGS_FILE, "r") as f:
            file_settings = json.load(f)
    except:
        file_settings = {}
    if not isinstance(file_settings, dict):
        file_settings = {}
    _settings = {}
    for key, default in DEFAULT_SETTINGS.items():
        try:
            _settings[key] = _clean(key, file_settings[key])
        except (KeyError, ValueError):
            _settings[key] = default


def _save():
    """Save current settings to file"""
    data = json.dumps(_settings, separators=(",\n", ": "))
    # put the outer braces on their own lines; a replace() on the whole
    # string would also hit braces inside values like the WiFi password
    data = "{\n" + data[1:-1] + "\n}\n"
    tmp = SETTINGS_FILE + ".tmp"
    with open(tmp, "w") as f:
        f.write(data)
    # littlefs renames atomically, so a power loss during the write can't
    # leave a truncated settings file (which would load as all defaults)
    os.rename(tmp, SETTINGS_FILE)
    if __debug__:
        print(f"Settings saved to {SETTINGS_FILE}")


@micropython.native
def get(key=None):
    """Get a setting value by key, or all settings if no key provided"""
    if _settings is None:
        _load()
    if key is None:
        return _settings.copy()
    return _settings.get(key, DEFAULT_SETTINGS.get(key))


def get_int(key, lo, hi):
    """Get a setting as an int from lo to hi. The web UI can store null or
    a wrong type: then it's the default, so this never raises."""
    v = get(key)
    try:
        v = int(v)
    except (TypeError, ValueError, OverflowError):
        v = DEFAULT_SETTINGS[key]
    return min(max(v, lo), hi)


def set(key_or_dict, value=None):
    """Set one or more settings and save to file

    Usage:
        set('WIFI_SSID', 'my_network')
        set({'WIFI_SSID': 'my_network', 'WIFI_PASSWORD': 'secret'})
    """
    global _updated, _version
    if _settings is None:
        _load()

    if not isinstance(key_or_dict, dict):
        key_or_dict = {key_or_dict: value}
    for k, v in key_or_dict.items():
        if k in DEFAULT_SETTINGS:
            try:
                _settings[k] = _clean(k, v)
            except ValueError:
                # keeps the old value: a bad field must not break the rest
                print("ignoring invalid value of", k)

    _save()
    _updated = True
    _version += 1

def version():
    """A number that changes with every set(), so that a caller can tell
    whether its values derived from the settings are still current. Unlike
    check(), it doesn't consume anything, so it works for several callers."""
    return _version

def check():
    global _updated
    if _updated:
        _updated = False
        return True
    return False