package tahoma

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestRecurrenceCanonical(t *testing.T) {
	raw := ownerRule{Version: 1, Calendar: &calendarRule{
		Times:    []string{"14:00", "09:30", "14:00"},
		Weekdays: []string{"fri", "MON", "mon"},
		Months:   []int{11, 3, 11},
	}}
	before, _ := json.Marshal(raw)
	canonical, err := raw.normalized()
	if err != nil {
		t.Fatal(err)
	}
	want := ownerRule{Version: 1, Calendar: &calendarRule{Times: []string{"09:30", "14:00"}, Weekdays: []string{"mon", "fri"}, Months: []int{3, 11}, Timezone: "UTC"}}
	after, _ := json.Marshal(raw)
	if string(before) != string(after) {
		t.Fatal("rule validation mutated its input")
	}
	encoded, _ := json.Marshal(canonical)
	wantJSON, _ := json.Marshal(want)
	if !canonical.equal(want) || string(encoded) != string(wantJSON) || canonical.equal(raw) {
		t.Fatalf("canonical rule %s, want %s", encoded, wantJSON)
	}
	if got := canonical.String(); !strings.Contains(got, "09:30") || !strings.Contains(got, "UTC") || !strings.Contains(got, "fri") {
		t.Fatal(got)
	}
	// Changes to the caller's slices must leave the digest input untouched.
	raw.Calendar.Times[0] = "12:30"
	raw.Calendar.Months[0] = 5
	if !canonical.equal(want) {
		t.Fatal("canonical rule retained input slices")
	}
}

func TestRecurrenceValidation(t *testing.T) {
	cal := func(c calendarRule) ownerRule { return ownerRule{Version: 1, Calendar: &c} }
	times := []string{"09:30"}
	for _, r := range []ownerRule{
		{}, {Version: 2, EveryMinutes: 5}, {Version: 1}, {Version: 1, EveryMinutes: 4}, {Version: 1, EveryMinutes: -5},
		{Version: 1, EveryMinutes: math.MaxInt64}, {Version: 1, EveryMinutes: 5, Calendar: &calendarRule{Times: times}},
		cal(calendarRule{}), cal(calendarRule{Times: []string{"24:00"}}), cal(calendarRule{Times: []string{"1:00"}}),
		cal(calendarRule{Times: []string{"12:60"}}), cal(calendarRule{Times: []string{"12:00", "12:04"}}),
		cal(calendarRule{Times: []string{"00:01", "23:58"}}),
		cal(calendarRule{Times: times, Weekdays: []string{"sun"}, MonthDays: []int{1}}),
		cal(calendarRule{Times: times, Weekdays: []string{"today"}}), cal(calendarRule{Times: times, Months: []int{13}}),
		cal(calendarRule{Times: times, MonthDays: []int{0}}), cal(calendarRule{Times: times, Months: []int{2, 4}, MonthDays: []int{31}}),
		cal(calendarRule{Times: times, Timezone: "Local"}), cal(calendarRule{Times: times, Timezone: "../UTC"}),
	} {
		if _, err := r.normalized(); err == nil {
			b, _ := json.Marshal(r)
			t.Errorf("invalid rule accepted: %s", b)
		}
	}
	for _, r := range []ownerRule{
		{Version: 1, EveryMinutes: 5},
		cal(calendarRule{Times: []string{"00:00", "23:55"}}),
		cal(calendarRule{Times: []string{"00:00", "23:59"}, Weekdays: []string{"mon"}}),
		cal(calendarRule{Times: times, Months: []int{2}, MonthDays: []int{29}}),
	} {
		if _, err := r.normalized(); err != nil {
			t.Errorf("%v: %v", r, err)
		}
	}
}

func TestRecurrenceDSTCadence(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		times, weekdays []string
		want            error
	}{
		{[]string{"01:58", "02:58"}, nil, errScheduleGap},
		{[]string{"02:01", "03:01"}, nil, errScheduleGap},
		{[]string{"02:01", "03:01"}, []string{"mon"}, nil},
		{[]string{"02:01", "02:45", "03:00", "03:05"}, nil, nil},
	} {
		r := ownerRule{Version: 1, Calendar: &calendarRule{Times: tc.times, Weekdays: tc.weekdays, Timezone: "America/New_York"}}
		if err := r.validateCadence(at); !errors.Is(err, tc.want) {
			t.Errorf("%v: %v, want %v", r, err, tc.want)
		}
	}
}

func TestRecurrenceCatchup(t *testing.T) {
	daily := func(zone string, times ...string) ownerRule {
		return ownerRule{Version: 1, Calendar: &calendarRule{Timezone: zone, Times: times}}
	}
	parse := func(s string) time.Time {
		if s == "" {
			return time.Time{}
		}
		v, err := time.Parse("2006-01-02T15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, tc := range []struct {
		name                 string
		rule                 ownerRule
		last, at, fire, next string
	}{
		{"interval phase", ownerRule{Version: 1, EveryMinutes: 15}, "2026-02-28T09:07", "2026-03-01T09:24", "2026-03-01T09:22", "2026-03-01T09:37"},
		{"interval boundary", ownerRule{Version: 1, EveryMinutes: 60}, "2026-11-01T05:00", "2026-11-01T06:00", "2026-11-01T06:00", "2026-11-01T07:00"},
		{"interval centuries", ownerRule{Version: 1, EveryMinutes: 5}, "1970-01-01T00:01", "2500-01-01T00:00", "2499-12-31T23:56", "2500-01-01T00:01"},
		{"calendar centuries", daily("UTC", "09:00", "15:45"), "1970-01-01T00:01", "2500-01-01T10:00", "2500-01-01T09:00", "2500-01-01T15:45"},
		{"spring gap", daily("America/New_York", "02:30", "02:45", "03:00"), "2026-03-07T07:30", "2026-03-08T07:10", "2026-03-08T07:00", "2026-03-09T06:30"},
		{"compressed slots after validation window", daily("America/New_York", "02:01", "03:01"), "2026-03-08T07:00", "2026-03-08T07:02", "", "2026-03-09T06:01"},
		{"first slot after creation", daily("UTC", "09:00"), "2026-03-07T08:59", "2026-03-07T09:00", "2026-03-07T09:00", "2026-03-08T09:00"},
		{"fall overlap", daily("America/New_York", "01:30"), "2026-10-31T05:30", "2026-11-01T06:40", "2026-11-01T05:30", "2026-11-02T06:30"},
		{"half-hour gap", daily("Australia/Lord_Howe", "02:15"), "2026-10-02T00:00", "2026-10-03T15:30", "2026-10-03T15:30", "2026-10-04T15:15"},
		{"weekend", ownerRule{Version: 1, Calendar: &calendarRule{Times: []string{"09:00"}, Weekdays: []string{"mon", "fri"}}}, "2026-03-02T09:01", "2026-03-08T10:00", "2026-03-06T09:00", "2026-03-09T09:00"},
		{"no April 31", ownerRule{Version: 1, Calendar: &calendarRule{Times: []string{"09:00"}, MonthDays: []int{31}}}, "2026-03-31T09:00", "2026-04-30T10:00", "", "2026-05-31T09:00"},
		{"leap century", ownerRule{Version: 1, Calendar: &calendarRule{Times: []string{"09:00"}, Months: []int{2}, MonthDays: []int{29}}}, "2096-02-28T09:00", "2100-03-01T09:00", "2096-02-29T09:00", "2104-02-29T09:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := tc.rule.calendar()
			if err != nil {
				t.Fatal(err)
			}
			now := parse(tc.at)
			fire, next := ownerTimes(c, parse(tc.last).Unix(), now)
			if !fire.Equal(parse(tc.fire)) || !next.Equal(parse(tc.next)) {
				t.Fatalf("fire=%s next=%s, want %s %s", fire, next, tc.fire, tc.next)
			}
			if !fire.IsZero() {
				if duplicate, following := ownerTimes(c, fire.Unix(), now); !duplicate.IsZero() || !following.Equal(next) {
					t.Fatalf("redelivery at same time got %s, next %s", duplicate, following)
				}
			}
		})
	}
}
