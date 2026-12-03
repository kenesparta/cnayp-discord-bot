package announce

import "time"

// A Kind identifies the announcement in the run outcome.
type Kind string

// KindWeekly covers the seven-day digest and any newly listed events.
const KindWeekly Kind = "weekly"

// weeklySlot matches the EventBridge cron(0 19 ? * SUN *) in personal-infra.
// Go numbers weekdays from Sunday, the start of the announcement week.
func weeklySlot(t time.Time) time.Time {
	utc := t.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day()-int(utc.Weekday()), 19, 0, 0, 0, time.UTC)
}

// nextRun returns the first Sunday slot strictly after now for the run log.
func nextRun(now time.Time) time.Time {
	slot := weeklySlot(now)
	if slot.After(now) {
		return slot
	}
	return slot.AddDate(0, 0, 7)
}
