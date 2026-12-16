package api

import "time"

// User is both the name and the session of the person whose agents these are.
// They read every work item without joining it, and no session can be called so.
const User = "user"

// Forgotten is how long a work item can be quiet before it counts as past.
const Forgotten = 14 * 24 * time.Hour

// Past reports whether a work item is closed or forgotten.
func (t Thread) Past(now time.Time) bool {
	return t.IssueState == "closed" || now.Sub(time.Unix(t.Updated, 0)) >= Forgotten
}
