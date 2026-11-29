package sourcecheck

import (
	"time"

	dps "github.com/markusmobius/go-dateparser"
	"github.com/markusmobius/go-dateparser/date"
)

// ParseDate is textmatch._parse_date: dateparser.parse(s, settings={"PREFER_DAY_OF_MONTH": "first",
// "RETURN_AS_TIMEZONE_AWARE": False}), as a date (time of day dropped), or nil. go-dateparser is a port of the
// same library; agreement with Python's is measured in the tests (dates_agreement).
func ParseDate(s string) *time.Time {
	// The first of the month: go-dateparser fills a missing day from the current time before applying the
	// preference, and moves "February 2014" to a leap year when today is the 29th to 31st.
	now := Today()
	cfg := &dps.Configuration{
		PreferredDayOfMonth:  dps.First,
		PreferredMonthOfYear: dps.CurrentMonth,
		PreferredDateSource:  dps.CurrentPeriod,
		CurrentTime:          time.Date(now.Year(), now.Month(), 1, 12, 0, 0, 0, time.Local),
		DefaultTimezone:      time.Local,
	}
	var d date.Date
	var err error
	func() {
		defer func() {
			if recover() != nil {
				err = errParse
			}
		}()
		d, err = dps.Parse(cfg, s)
	}()
	if err != nil || d.IsZero() {
		return nil
	}
	t := time.Date(d.Time.Year(), d.Time.Month(), d.Time.Day(), 0, 0, 0, 0, time.UTC)
	return &t
}

type parseError struct{}

func (parseError) Error() string { return "date not parsed" }

var errParse error = parseError{}
