package tahoma

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ownerRule is the wire format for both the schedule owner and the immutable
// input digest. Only canonical rules enter workflow history.
type ownerRule struct {
	Version      int           `json:"version"`
	EveryMinutes int64         `json:"every_minutes,omitempty"`
	Calendar     *calendarRule `json:"calendar,omitempty"`
}

type calendarRule struct {
	Times     []string `json:"times" jsonschema:"One or more local times in 24-hour HH:MM format"`
	Weekdays  []string `json:"weekdays,omitempty" jsonschema:"Use mon, tue, wed, thu, fri, sat, sun. Omit when using month_days."`
	MonthDays []int    `json:"month_days,omitempty" jsonschema:"Days 1 through 31. Missing dates are skipped. Omit when using weekdays."`
	Months    []int    `json:"months,omitempty" jsonschema:"Months 1 through 12. Omit for all months."`
	Timezone  string   `json:"timezone,omitempty" jsonschema:"IANA time zone, default UTC"`
}

func (r ownerRule) equal(other ownerRule) bool {
	a, b := r.Calendar, other.Calendar
	if r.Version != other.Version || r.EveryMinutes != other.EveryMinutes {
		return false
	}
	if a == nil || b == nil {
		return a == b
	}
	return a.Timezone == b.Timezone && slices.Equal(a.Times, b.Times) &&
		slices.Equal(a.Weekdays, b.Weekdays) && slices.Equal(a.MonthDays, b.MonthDays) && slices.Equal(a.Months, b.Months)
}

var calendarWeekdays = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

func (r ownerRule) String() string {
	if r.Calendar == nil {
		return fmt.Sprintf("every %d minutes", r.EveryMinutes)
	}
	c := r.Calendar
	days := "daily"
	if len(c.Weekdays) > 0 {
		days = strings.Join(c.Weekdays, ", ")
	}
	if len(c.MonthDays) > 0 {
		dates := make([]string, len(c.MonthDays))
		for i, d := range c.MonthDays {
			dates[i] = strconv.Itoa(d)
		}
		days = "month days " + strings.Join(dates, ", ")
	}
	if len(c.Months) > 0 {
		months := make([]string, len(c.Months))
		for i, m := range c.Months {
			months[i] = time.Month(m).String()[:3]
		}
		days += " in " + strings.Join(months, ", ")
	}
	return days + " at " + strings.Join(c.Times, ", ") + " (" + c.Timezone + ")"
}

func sortedUnique[T string | int](input []T) []T {
	out := slices.Clone(input)
	slices.Sort(out)
	return slices.Compact(out)
}

func (r ownerRule) normalized() (ownerRule, error) {
	if r.Version != 1 {
		return ownerRule{}, errors.New("unsupported schedule rule version")
	}
	if (r.EveryMinutes == 0) == (r.Calendar == nil) {
		return ownerRule{}, errors.New("give exactly one of every_minutes or calendar")
	}
	if r.Calendar == nil {
		if r.EveryMinutes < int64(minScheduleGap/time.Minute) || r.EveryMinutes > math.MaxInt64/int64(time.Minute) {
			return ownerRule{}, fmt.Errorf("every_minutes must be between %d and %d", minScheduleGap/time.Minute, math.MaxInt64/int64(time.Minute))
		}
		return r, nil
	}
	c := *r.Calendar
	if len(c.Times) == 0 || len(c.Times) > 1440 {
		return ownerRule{}, errors.New("calendar.times must contain 1 to 1440 local times")
	}
	if len(c.Weekdays) > 0 && len(c.MonthDays) > 0 {
		return ownerRule{}, errors.New("give either weekdays or month_days")
	}
	if c.Timezone == "" {
		c.Timezone = "UTC"
	}
	if len(c.Timezone) > 128 || locationsV1()[c.Timezone] == nil {
		return ownerRule{}, errors.New("calendar.timezone must be an IANA time zone")
	}
	allowed := [7]bool{}
	for _, d := range c.Weekdays {
		i := slices.Index(calendarWeekdays, strings.ToLower(d))
		if i < 0 {
			return ownerRule{}, errors.New("calendar.weekdays accepts mon through sun")
		}
		allowed[i] = true
	}
	c.Weekdays = nil
	for i, d := range calendarWeekdays {
		if allowed[i] {
			c.Weekdays = append(c.Weekdays, d)
		}
	}
	c.MonthDays = sortedUnique(c.MonthDays)
	c.Months = sortedUnique(c.Months)
	for _, d := range c.MonthDays {
		if d < 1 || d > 31 {
			return ownerRule{}, errors.New("calendar.month_days must be between 1 and 31")
		}
	}
	for _, m := range c.Months {
		if m < 1 || m > 12 {
			return ownerRule{}, errors.New("calendar.months must be between 1 and 12")
		}
	}
	if len(c.MonthDays) > 0 && len(c.Months) > 0 {
		possible := false
		for _, m := range c.Months {
			// Use a leap year so February 29 is valid.
			if c.MonthDays[0] <= time.Date(2000, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day() {
				possible = true
				break
			}
		}
		if !possible {
			return ownerRule{}, errors.New("calendar filters never match a date")
		}
	}
	c.Times = sortedUnique(c.Times)
	var first, prev time.Time
	for i, s := range c.Times {
		t, err := time.Parse("15:04", s)
		if err != nil || len(s) != 5 {
			return ownerRule{}, errors.New("calendar.times must be 24-hour HH:MM values")
		}
		if i == 0 {
			first = t
		} else if t.Sub(prev) < minScheduleGap {
			return ownerRule{}, errScheduleGap
		}
		prev = t
	}
	if first.Add(24*time.Hour).Sub(prev) < minScheduleGap && c.consecutiveDates() {
		return ownerRule{}, errScheduleGap
	}
	r.Calendar = &c
	return r, nil
}

var errScheduleGap = fmt.Errorf("schedule times must be at least %d minutes apart", minScheduleGap/time.Minute)

func (c *calendarRule) matches(day time.Time) bool {
	return (len(c.Months) == 0 || slices.Contains(c.Months, int(day.Month()))) &&
		(len(c.MonthDays) == 0 || slices.Contains(c.MonthDays, day.Day())) &&
		(len(c.Weekdays) == 0 || slices.Contains(c.Weekdays, calendarWeekdays[(int(day.Weekday())+6)%7]))
}

// Only check a gap across midnight when the filters can match adjacent days.
// A full leap and non-leap year cover both possible month lengths in February.
func (c *calendarRule) consecutiveDates() bool {
	start := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	for day := start; day.Year() < 2002; day = day.AddDate(0, 0, 1) {
		if c.matches(day) && c.matches(day.AddDate(0, 0, 1)) {
			return true
		}
	}
	return false
}
