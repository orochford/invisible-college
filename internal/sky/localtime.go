package sky

import "time"

// LocalToUTC converts a wall-clock time in loc to UTC the way Python's zoneinfo does for a naive datetime with
// fold=0 (datetime.replace(tzinfo=ZoneInfo(name)).astimezone(timezone.utc)): in a gap (clocks going forward)
// and in a repeated hour (clocks going back) the offset in force before the transition is used. Go's time.Date
// leaves that choice unspecified, so the transitions near the time are found and Python's rule applied: a
// transition from offset a to b takes effect at local time T + max(a, b).
func LocalToUTC(loc *time.Location, year int, month time.Month, day, hour, min, sec, nsec int) time.Time {
	wall := time.Date(year, month, day, hour, min, sec, 0, time.UTC).Unix() // the wall clock read as UTC seconds
	off := func(u int64) int64 {
		_, o := time.Unix(u, 0).In(loc).Zone()
		return int64(o)
	}
	const span, step = 3 * 86400, 1800
	lo := wall - span
	offset := off(lo)
	prev := offset
	for u := lo + step; u <= wall+span; u += step {
		cur := off(u)
		if cur == prev {
			continue
		}
		// the transition is in (u-step, u]: find its first second
		a, b := u-step, u
		for b-a > 1 {
			m := (a + b) / 2
			if off(m) == prev {
				a = m
			} else {
				b = m
			}
		}
		if wall >= b+max(prev, cur) {
			offset = cur
		}
		prev = cur
	}
	return time.Unix(wall-offset, int64(nsec)).UTC()
}
