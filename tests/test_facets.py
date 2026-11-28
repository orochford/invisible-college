"""Sighting facets (dixie/facets.py): normalising free text, Wilson intervals, sky and context flags."""


def test_wilson_and_buckets():
    from dixie import facets as wt
    lo, hi = wt.wilson(8, 10)
    assert round(lo, 3) == 0.490 and round(hi, 3) == 0.943
    assert wt.wilson(0, 0) == (0.0, 0.0) and wt.wilson(0, 5)[0] == 0.0
    assert wt.shape_family("Flying saucer") == "disc" and wt.shape_family("cigar-shaped") == "cigar / cylinder"
    assert wt.shape_family("") is None and wt.shape_family("teardrop") == "other"
    assert wt.evidence_bucket(["visual"]) == "visual only"
    assert wt.evidence_bucket(["visual", "radar"]) == "visual + 1 instrument type"
    assert wt.evidence_bucket(["FLIR", "radar"]) == "2+ instrument types"
    assert wt.evidence_bucket(["camera"]) == "instrument only" and wt.evidence_bucket([]) is None
    assert wt.witness_bucket("Kenneth Arnold") == "one"
    assert wt.witness_bucket("two fishermen") == "two or three"
    assert wt.witness_bucket("five U.S. Army service members") == "four or more"
    assert wt.witness_bucket("hundreds of people") == "four or more"
    assert wt.witness_bucket("Betty and Barney Hill") == "several (not counted)"
    assert wt.witness_bucket("P2V3 No. 7 crew") == "several (not counted)"
    assert wt.witness_bucket("unspecified observers") is None
    assert wt.decade(1932) == "before 1940" and wt.decade(1957) == "1950s" and wt.decade(None) is None
    assert wt.outcome_norm("insufficient_data") == "insufficient data"


def test_eda_normalisers():
    from dixie import facets as wt
    assert wt.part_of_day("21:30") == ("night", 21) and wt.part_of_day("about 3 p.m.") == ("afternoon", 15)
    assert wt.part_of_day("0230 hrs") == ("night", 2) and wt.part_of_day("late evening") == ("evening", None)
    assert wt.part_of_day("daylight") == ("daytime (no hour)", None) and wt.part_of_day("unknown") == (None, None)
    assert wt.month_of("1947-07-04") == 7 and wt.month_of("1947") is None and wt.month_of(None) is None
    assert wt.explanation_family("planet (Venus)") == "star / planet / moon"       # not "plane"
    assert wt.explanation_family("aircraft (vapor trails from two B-29s)") == "aircraft / drone"
    assert wt.explanation_family("hoax (part of the Ummo affair)") == "hoax"
    assert wt.explanation_family("fishing nets") == "other" and wt.explanation_family("") is None
    assert wt.country_norm("USA") == "United States" and wt.country_norm(" ") is None


def test_more_normalisers():
    from dixie import facets as wt
    d = wt.duration_seconds
    assert d("about five minutes") == 300 and d("two or three minutes") == 150 and d("15 min") == 900
    assert d("half an hour") == 1800 and d("a few seconds") == 3 and d("1.5 hours") == 5400
    assert d("brief") is None and d("") is None and d("for 2 hrs") == 7200
    assert wt.duration_bin(30) == "10–60 s" and wt.duration_bin(300) == "5–15 min" and wt.duration_bin(None) is None
    ob = wt.objects_bucket
    assert [ob(x) for x in ("1", "2", "five or six", "12", "several", "a couple", "", "unknown")] == \
        ["1", "2", "4–9", "10 or more", "several (not counted)", "several (not counted)", None, None]
    assert wt.moon_phase8("2000-01-06") == 0 and wt.moon_phase8("2000-01-21") == 4 and wt.moon_phase8("2000-01") is None
    assert wt.weekday("2026-11-07") == 5 and wt.weekday("1947") is None
    sky = wt.sky_flags({"sky_basis": "21:30 local", "sun_alt": "-20",
                        "sky_bodies": '[{"name": "Venus", "alt": 10, "mag": -4.2}, {"name": "Vega", "alt": 50, "mag": 0, "star": true}]',
                        "sky_moon": {"alt": 20, "lit": 80}, "sky_showers": [{"zhr": 100, "days_from_peak": 1}],
                        "sky_launches": [{"km": 800, "hours_before": 1.5}]})
    assert sky["basis"] == "clock" and all(sky["flags"].values())
    day = wt.sky_flags({"sky_basis": "date only: checked at 22:00 local", "sun_alt": "5",
                        "sky_bodies": [{"name": "Venus", "alt": 10, "mag": -4}]})
    assert day["basis"] == "date" and not day["flags"]["Venus up"]          # sun up: not visible
    assert wt.sky_flags({}) is None
