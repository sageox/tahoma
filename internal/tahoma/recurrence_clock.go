package tahoma

import (
	"sort"
	"time"
)

// Compile only the rule. Current time and the phase of an interval belong
// to the workflow so a replay or worker restart cannot move the next tick.
type recurrenceClock struct {
	seconds int64
	dates   *calendarRule
	times   []time.Duration
	loc     *time.Location
}

func (r ownerRule) calendar() (*recurrenceClock, error) {
	rule, err := r.normalized()
	if err != nil {
		return nil, err
	}
	c := &recurrenceClock{seconds: rule.EveryMinutes * 60, dates: rule.Calendar}
	if c.dates != nil {
		c.loc = locationsV1()[c.dates.Timezone]
		for _, s := range c.dates.Times {
			t, _ := time.Parse("15:04", s) // validated in normalized
			c.times = append(c.times, time.Duration(t.Hour()*60+t.Minute())*time.Minute)
		}
	}
	return c, nil
}

// Local times far apart on an ordinary day can be less than five minutes
// apart at a forward transition. Check a full leap-day recurrence window.
// Multiple times in the gap can legitimately map to the same instant.
func (r ownerRule) validateCadence(at time.Time) error {
	c, err := r.calendar()
	if err != nil || c.seconds != 0 {
		return err
	}
	until := at.UTC().AddDate(8, 0, 0)
	for at.Before(until) {
		_, end := at.In(c.loc).ZoneBounds()
		if end.IsZero() || end.After(until) {
			break
		}
		if !end.After(at) {
			// Some extended zone boundaries land on the previous year end.
			at = at.Add(24 * time.Hour)
			continue
		}
		_, from := at.In(c.loc).Zone()
		_, to := end.In(c.loc).Zone()
		if to > from {
			day := wallClock(end.In(c.loc)).Truncate(24 * time.Hour)
			var prev time.Time
			for i := -1; i <= 1; i++ {
				d := day.AddDate(0, 0, i)
				if !c.dates.matches(d) {
					continue
				}
				for _, slot := range c.times {
					instant := wallInstant(d.Add(slot), c.loc)
					if !prev.IsZero() && instant.After(prev) && instant.Sub(prev) < minScheduleGap {
						return errScheduleGap
					}
					prev = instant
				}
			}
		}
		at = end
	}
	return nil
}

// Find the last occurrence at or before t, or the first one strictly after
// t. Searching the calendar around t keeps catch-up independent of downtime.
// Even a leap day separated by a non-leap century is within eight years.
func (c *recurrenceClock) near(t time.Time, direction int) time.Time {
	day := wallClock(t.In(c.loc)).Truncate(24 * time.Hour)
	for range 8*366 + 1 {
		if c.dates.matches(day) {
			instant := func(i int) time.Time { return wallInstant(day.Add(c.times[i]), c.loc) }
			// Slots remain ordered when several map to the gap's end.
			i := sort.Search(len(c.times), func(i int) bool { return instant(i).After(t) })
			if direction < 0 {
				i--
			}
			if i >= 0 && i < len(c.times) {
				return instant(i)
			}
		}
		day = day.AddDate(0, 0, direction)
	}
	return time.Time{}
}

func ownerTimes(c *recurrenceClock, last int64, at time.Time) (fire, next time.Time) {
	if c.seconds != 0 {
		if elapsed := at.Unix() - last; elapsed >= c.seconds {
			last += elapsed / c.seconds * c.seconds
			fire = time.Unix(last, 0).UTC()
		}
		return fire, time.Unix(last+c.seconds, 0).UTC()
	}
	cursor := time.Unix(last, 0).UTC()
	if at.Before(cursor) {
		at = cursor
	}
	fire = c.near(at, -1)
	next = c.near(at, 1)
	// A clock may run beyond the transition validation window. Coalesce
	// later ticks in the same minimum gap, even if the worker wakes late.
	// A creation or resume between slots need not wait five minutes.
	if fire.After(cursor) && fire.Sub(cursor) < minScheduleGap && c.near(cursor, -1).Equal(cursor) {
		fire = cursor
	}
	if !fire.IsZero() && !next.IsZero() && next.Sub(fire) < minScheduleGap {
		next = c.near(fire.Add(minScheduleGap-time.Nanosecond), 1)
	}
	if fire.Unix() <= last {
		fire = time.Time{}
	}
	return fire, next
}
