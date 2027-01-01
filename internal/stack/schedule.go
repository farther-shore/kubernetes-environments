package stack

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A cron schedule has five fields: minute, hour, day of month, month and
// day of week. checkSchedule accepts what the cluster accepts, so that a
// schedule with a mistake in it is reported on the pull request instead of
// being refused when the environment is deployed.

type scheduleField struct {
	name     string
	min, max int
	names    map[string]int
}

var scheduleFields = []scheduleField{
	{name: "minute", min: 0, max: 59},
	{name: "hour", min: 0, max: 23},
	{name: "day of month", min: 1, max: 31},
	{name: "month", min: 1, max: 12, names: map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}},
	{name: "day of week", min: 0, max: 6, names: map[string]int{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}},
}

var scheduleWords = map[string]bool{
	"@yearly": true, "@annually": true, "@monthly": true, "@weekly": true, "@daily": true, "@midnight": true, "@hourly": true,
}

func checkSchedule(schedule string) error {
	if strings.Contains(schedule, "TZ=") {
		return fmt.Errorf("a time zone cannot be set in the schedule")
	}
	if strings.HasPrefix(schedule, "@") {
		if scheduleWords[schedule] {
			return nil
		}
		if every, ok := strings.CutPrefix(schedule, "@every "); ok {
			if d, err := time.ParseDuration(every); err != nil || d < time.Second {
				return fmt.Errorf("%q is not a duration such as 1h30m", every)
			}
			return nil
		}
		return fmt.Errorf("use five fields (minute hour day-of-month month day-of-week) or one of @hourly, @daily, @weekly, @monthly, @yearly")
	}
	fields := strings.Fields(schedule)
	if len(fields) != len(scheduleFields) {
		return fmt.Errorf("it has %d fields; a schedule has five: minute hour day-of-month month day-of-week", len(fields))
	}
	for i, field := range fields {
		for _, part := range strings.Split(field, ",") {
			if err := scheduleFields[i].check(part); err != nil {
				return fmt.Errorf("%s %q: %v", scheduleFields[i].name, field, err)
			}
		}
	}
	return nil
}

func (f scheduleField) check(part string) error {
	spec, step, stepped := strings.Cut(part, "/")
	if stepped {
		if n, err := strconv.Atoi(step); err != nil || n <= 0 {
			return fmt.Errorf("the step %q is not a number above zero", step)
		}
	}
	if spec == "*" || spec == "?" {
		return nil
	}
	low, high, ranged := strings.Cut(spec, "-")
	from, err := f.value(low)
	if err != nil {
		return err
	}
	to := from
	if ranged {
		if to, err = f.value(high); err != nil {
			return err
		}
	}
	if from > to {
		return fmt.Errorf("the range %q runs backwards", spec)
	}
	return nil
}

func (f scheduleField) value(text string) (int, error) {
	if n, ok := f.names[strings.ToLower(text)]; ok {
		return n, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil || text == "" {
		return 0, fmt.Errorf("%q is not a number", text)
	}
	if n < f.min || n > f.max {
		return 0, fmt.Errorf("%d is outside %d-%d", n, f.min, f.max)
	}
	return n, nil
}
