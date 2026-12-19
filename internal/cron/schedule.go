package cron

import (
	"fmt"
	"strings"
	"time"

	robcron "github.com/robfig/cron/v3"
)

var parser = robcron.NewParser(robcron.Minute | robcron.Hour | robcron.Dom | robcron.Month | robcron.Dow | robcron.Descriptor)

// ParseSchedule parses a calendar schedule in the supplied time zone.
func ParseSchedule(expression, zone string, now time.Time) (robcron.Schedule, error) {
	expression = strings.TrimSpace(expression)
	if strings.HasPrefix(expression, "@every") {
		return nil, fmt.Errorf("@every is unsupported; use a calendar schedule")
	}
	if strings.HasPrefix(expression, "TZ=") || strings.HasPrefix(expression, "CRON_TZ=") {
		return nil, fmt.Errorf("set the time zone using the timezone field")
	}
	if zone == "" {
		zone = "UTC"
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return nil, err
	}
	schedule, err := parser.Parse("CRON_TZ=" + zone + " " + expression)
	if err != nil {
		return nil, err
	}
	if schedule.Next(now).IsZero() {
		return nil, fmt.Errorf("schedule has no reachable trigger")
	}
	return schedule, nil
}

func onceTime(at, after string, now time.Time) (time.Time, error) {
	var next time.Time
	var err error
	if at != "" {
		next, err = time.Parse(time.RFC3339, at)
	} else {
		var delay time.Duration
		delay, err = time.ParseDuration(after)
		next = now.Add(delay)
	}
	if err != nil {
		return time.Time{}, err
	}
	if !next.After(now) {
		return time.Time{}, fmt.Errorf("one-shot trigger must be in the future")
	}
	return next, nil
}
