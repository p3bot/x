package gitlock

import "time"

// DateResolution is the margin a hold's deadline leaves for commit dates.
const DateResolution = dateResolution

// SleepTimer is the sleep of a Config that sets none.
var SleepTimer = sleepTimer

// SetCommandLimit shortens the limit of new command locks, so a test sees a
// deadline fire.
func (l *Locks) SetCommandLimit(d time.Duration) { l.limit = d }
