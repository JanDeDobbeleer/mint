package schedule

import (
	"errors"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

type Cron struct {
	zone   *time.Location
	fields [5]uint64
	domAny bool
	dowAny bool
}

func Parse(expression, zone string) (*Cron, error) {
	parts := strings.Fields(expression)
	if len(parts) != 5 || zone == "" {
		return nil, errors.New("schedule requires five cron fields and an explicit time zone")
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return nil, errors.New("schedule time zone is unknown")
	}
	cron := &Cron{zone: location, domAny: strings.HasPrefix(parts[2], "*"), dowAny: strings.HasPrefix(parts[4], "*")}
	for index, bounds := range [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}} {
		field, err := parseField(parts[index], bounds[0], bounds[1])
		if err != nil {
			return nil, err
		}
		cron.fields[index] = field
	}
	if cron.fields[4]&(1<<7) != 0 {
		cron.fields[4] |= 1
	}
	return cron, nil
}

func parseField(text string, low, high int) (uint64, error) {
	var bits uint64
	for item := range strings.SplitSeq(text, ",") {
		rangeText, stepText, stepped := strings.Cut(item, "/")
		step := 1
		if stepped {
			value, err := strconv.Atoi(stepText)
			if err != nil || value < 1 || value > high-low+1 {
				return 0, errors.New("cron step is invalid")
			}
			step = value
		}
		start, end := low, high
		if rangeText != "*" {
			first, last, ranged := strings.Cut(rangeText, "-")
			value, err := strconv.Atoi(first)
			if err != nil || value < low || value > high {
				return 0, errors.New("cron field is invalid")
			}
			start, end = value, value
			if ranged {
				end, err = strconv.Atoi(last)
				if err != nil || end < start || end > high {
					return 0, errors.New("cron range is invalid")
				}
			} else if stepped {
				end = high
			}
		}
		for value := start; value <= end; value += step {
			bits |= 1 << value
		}
	}
	if bits == 0 {
		return 0, errors.New("cron field is empty")
	}
	return bits, nil
}

func (c *Cron) Match(instant time.Time) bool {
	local := instant.In(c.zone)
	if c.fields[0]&(1<<local.Minute()) == 0 || c.fields[1]&(1<<local.Hour()) == 0 ||
		c.fields[3]&(1<<local.Month()) == 0 {
		return false
	}
	day := c.fields[2]&(1<<local.Day()) != 0
	weekday := c.fields[4]&(1<<local.Weekday()) != 0
	if c.domAny || c.dowAny {
		return day && weekday
	}
	return day || weekday
}

func (c *Cron) Date(instant time.Time) string { return instant.In(c.zone).Format(time.DateOnly) }

func (c *Cron) DueToday(instant time.Time) bool {
	local := instant.In(c.zone)
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, c.zone)
	next, err := c.Next(start.Add(-time.Minute))
	return err == nil && !next.After(instant) && c.Date(next) == c.Date(instant)
}

func (c *Cron) Next(after time.Time) (time.Time, error) {
	for instant, count := after.Truncate(time.Minute).Add(time.Minute), 0; count < 5*366*24*60; count++ {
		if c.Match(instant) {
			return instant, nil
		}
		instant = instant.Add(time.Minute)
	}
	return time.Time{}, errors.New("schedule has no occurrence within five years")
}
