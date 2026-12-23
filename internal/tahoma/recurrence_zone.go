package tahoma

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"io"
	"sync"
	"time"
)

// All workers use the same IANA snapshot for version 1, including on replay.
// The snapshot comes from the public domain data shipped with Go 1.27.5.
//
//go:embed zoneinfo_v1.zip
var clockZones []byte

// Only Temporal calendars need the pinned locations. Never use host zoneinfo.
var locationsV1 = sync.OnceValue(func() map[string]*time.Location {
	z, err := zip.NewReader(bytes.NewReader(clockZones), int64(len(clockZones)))
	if err != nil {
		panic(err)
	}
	out := map[string]*time.Location{"UTC": time.UTC}
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			panic(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			panic(err)
		}
		loc, err := time.LoadLocationFromTZData(f.Name, b)
		if err != nil {
			panic(err)
		}
		out[f.Name] = loc
	}
	return out
})

// wallClock is t's local clock time written as UTC.
func wallClock(t time.Time) time.Time {
	y, mo, d := t.Date()
	h, mi, sec := t.Clock()
	return time.Date(y, mo, d, h, mi, sec, 0, time.UTC)
}

// wallInstant is the instant loc's clock shows naive (a clock time written as UTC): its
// first occurrence when the clock shows it twice (fall back), and the first instant after
// the gap when it never does (spring forward).
func wallInstant(naive time.Time, loc *time.Location) time.Time {
	y, mo, d := naive.Date()
	h, mi, sec := naive.Clock()
	at := time.Date(y, mo, d, h, mi, sec, 0, loc)
	start, end := at.ZoneBounds()
	if start.IsZero() && end.IsZero() {
		return at // no transitions
	}
	if wallClock(at).Equal(naive) {
		// Also shown in the zone before this one, which ended at start?
		if !start.IsZero() {
			_, off := start.Add(-time.Second).Zone()
			if early := naive.Add(-time.Duration(off) * time.Second); early.Before(start) && wallClock(early.In(loc)).Equal(naive) {
				return early
			}
		}
		return at
	}
	// In a gap: Go picked an instant on one side of it.
	if wallClock(at).After(naive) {
		return start
	}
	return end
}
