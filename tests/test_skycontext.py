"""Context checks: CNEOS fireballs, radiosonde schedule (IGRA station list), ISD-Lite weather. No network."""
import gzip
import json
from datetime import datetime, timezone

import pytest

from dixie import skycontext as sc

UTC = timezone.utc
def igra_line(sid, lat, lon, name, first, last, nobs):
    return f"{sid:<11} {lat:8.4f} {lon:9.4f} {100.0:6.1f} TX {name:<30} {first:4d} {last:4d} {nobs:6d}\n"


IGRA = (igra_line("USM00072249", 32.835, -97.2997, "FORT WORTH", 1948, 2026, 130000)
        + igra_line("USM00099999", 32.9, -97.4, "ONCE A DAY STATION", 1960, 2026, 20000))
ISD_HIST = ('"USAF","WBAN","STATION NAME","CTRY","STATE","ICAO","LAT","LON","ELEV(M)","BEGIN","END"\n'
            '"722590","03927","DALLAS/FT WORTH","US","TX","KDFW","+32.898","-097.019","+0164.0","19730101","20261101"\n')


def isd_line(y, m, d, h, temp, dew, cover, p1=-9999):
    return f"{y:4d} {m:02d} {d:02d} {h:02d} {temp:5d} {dew:5d} {10130:5d} {180:5d} {30:5d} {cover:5d} {p1:5d} {-9999:5d}\n"


@pytest.fixture
def offline(tmp_path, monkeypatch):
    monkeypatch.setattr(sc, "data_dir", lambda: tmp_path)
    fb = {"fields": ["date", "energy", "impact-e", "lat", "lat-dir", "lon", "lon-dir", "alt", "vel"],
          "data": [["2009-11-19 01:50:00", "5.0", "0.2", "33.0", "N", "97.5", "W", "30.0", None],     # near, 17 min
                   ["2009-11-19 01:40:00", "9.0", "0.3", "10.0", "N", "20.0", "E", None, None],      # far away
                   ["2009-11-18 01:40:00", "1.0", "0.1", "33.0", "N", "97.0", "W", "35.0", None]]}  # a day before
    isd = gzip.compress((isd_line(2009, 11, 19, 1, 85, 80, 8, 3) + isd_line(2009, 11, 19, 4, 60, 10, 0)).encode())
    calls = []

    def fake_get(url, timeout=120):
        calls.append(url)
        if "fireball" in url:
            return json.dumps(fb).encode()
        if "igra2-station-list" in url:
            return IGRA.encode()
        if "isd-history" in url:
            return ISD_HIST.encode()
        if "722590-03927-2009" in url:
            return isd
        return None                                        # 404: no such station-year
    monkeypatch.setattr(sc, "_get", fake_get)
    monkeypatch.setattr(sc.time, "sleep", lambda s: None)
    for f in (sc.fireballs, sc.igra_stations, sc.isd_stations):
        f.cache_clear()
    yield calls
    for f in (sc.fireballs, sc.igra_stations, sc.isd_stations):
        f.cache_clear()


def test_clock_time():
    assert sc.clock_time("21:30 [America/Chicago]")
    assert not sc.clock_time("date only: checked at 22:00 local [Europe/Paris]")
    assert not sc.clock_time("time not read: 'late'; date only: checked at 22:00 local")
    assert not sc.clock_time("approximate: 'evening' (taken as 20:30 local)")
    assert not sc.clock_time(None)


def test_checks(offline):
    when = datetime(2009, 11, 19, 1, 33, tzinfo=UTC)               # Fort Worth area, 19:33 local
    ctx = sc.context(when, 32.75, -97.33, "19:33 [America/Chicago]")
    fb = ctx["fireballs"]
    assert fb["status"] == "checked" and fb["match"] is True
    assert [x["km"] < 100 for x in fb["near"]][0] and len(fb["near"]) == 2          # far one left out
    rs = ctx["radiosondes"]
    assert rs["match"] is True and rs["launch"]["id"] == "USM00072249" and rs["launch"]["hours_after"] == 1.6
    assert {s["id"] for s in rs["stations"]} == {"USM00072249", "USM00099999"}
    w = ctx["weather"]
    assert w["status"] == "checked" and w["cover"] == "overcast" and w["cloudy"] and not w["obscured"]
    assert w["fog_likely"] is True and w["precip"] is True and w["minutes"] == 33 and w["km"] < 40
    assert "fireball" in sc.summarize(ctx) and "weather-balloon" in sc.summarize(ctx)

    # no clock time: nothing hour-sensitive is claimed either way
    d = sc.context(when, 32.75, -97.33, "date only: checked at 22:00 local")
    assert d["fireballs"]["match"] is None and d["radiosondes"]["match"] is None
    assert d["weather"]["status"] == "no clock time"
    # before the fireball record and before the synoptic schedule
    old = sc.context(datetime(1952, 7, 20, 3, 0, tzinfo=UTC), 32.75, -97.33, "22:00 [America/Chicago]")
    assert old["fireballs"]["status"].startswith("not covered") and old["radiosondes"]["match"] is None
    assert old["weather"]["status"] == "no station within range"              # DFW station starts 1973
    # far from any balloon station; a station-year NOAA doesn't have is remembered, not refetched
    assert sc.context(when, 60.0, 10.0, "21:00")["radiosondes"]["status"] == "no station within range"
    later = datetime(2010, 3, 1, 3, 0, tzinfo=UTC)
    assert sc.weather_check(later, 32.75, -97.33, True)["status"] == "no observation near that time"
    n = len(offline)
    sc.weather_check(later, 32.75, -97.33, True)
    assert len(offline) == n


def test_source_down_is_not_none(offline, monkeypatch):
    def boom(url, timeout=120):
        raise OSError("down")
    monkeypatch.setattr(sc, "_get", boom)
    sc.fireballs.cache_clear()
    r = sc.fireball_check(datetime(2009, 11, 19, 1, 33, tzinfo=UTC), 32.75, -97.33, True)
    assert r["status"].startswith("not checked") and "match" not in r
