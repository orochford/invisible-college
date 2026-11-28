"""Communities and brokers on a small made-up graph."""
import json

import httpx

from dixie import graph_analysis as gx
from tests.test_analysis import _setup


def test_exclusions_and_stability():
    ex = lambda name, t="person", aliases=(): gx.exclusion_reason({"name": name, "type": t, "aliases": list(aliases)})
    assert ex("U.S. Navy F/A-18F pilot") == "known catch-all"
    assert ex("the committee", "org") and ex("Subject (interrogated pilot)") and ex("Al")
    assert ex("Project Blue Book", "program") is None and ex("NICAP", "org") is None
    assert ex("J. Allen Hynek") is None and ex("Keyhoe") is None and ex("The Pentagon", "org") is None
    a, b = {1, 2, 3}, {4, 5}
    overall, per = gx.stability([a, b], [[{1, 2, 3}, {4, 5}], [{1, 2}, {3, 4, 5}]])
    assert per[0] == (1 + 2 / 3) / 2 and 0.6 < overall < 1


