package consult

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// stallNoticeInfix joins a run id and the activity time a stall episode
// began at: <id>#stalled@<unix seconds>.
const stallNoticeInfix = "#stalled@"

func stallNoticeKey(id string, episode time.Time) string {
	return id + stallNoticeInfix + strconv.FormatInt(episode.Unix(), 10)
}

func isStallNoticeKey(rec Record, key string) bool {
	return strings.HasPrefix(key, rec.ID+stallNoticeInfix)
}

func latestTime(times ...time.Time) time.Time {
	var latest time.Time
	for _, t := range times {
		if t.After(latest) {
			latest = t
		}
	}
	return latest
}

// stallEpisodeLocked reports whether s has an open turn stalled by the same
// thresholds as isStalled, and when that stall episode began: the latest of the run's
// last hook activity, the turn's start and the moment an approval request last
// cleared. The
// time a run spent blocked on the user is not a subagent stall, so the clock
// restarts when the request clears. needsInputClearedAt is not persisted: a
// restart within the threshold of an approval can fire early, which is
// accepted.
func stallEpisodeLocked(s *runState, now time.Time) (time.Time, bool) {
	rec := s.record
	if rec.Status.Terminal() || rec.Status == StatusSettling || rec.Status == StatusNeedsInput || rec.NeedsInput != nil {
		return time.Time{}, false
	}
	for _, t := range rec.Turns {
		// Quiet is measured from the latest of the run's last hook, this
		// turn's own start (a follow-up opens a turn long after the last
		// hook) and the last approval clearing.
		floored := rec
		floored.HookActivity = latestTime(rec.HookActivity, t.StartedAt, s.needsInputClearedAt)
		if turnStalled(floored, t, now) {
			return floored.HookActivity, true
		}
	}
	return time.Time{}, false
}

// stallNoticeLocked records s's stall notice once an open turn has gone quiet
// for its stall threshold, once per episode. It changes nothing else.
func (d *Dispatcher) stallNoticeLocked(s *runState, now time.Time) {
	episode, stalled := stallEpisodeLocked(s, now)
	if !stalled {
		return
	}
	key := stallNoticeKey(s.record.ID, episode)
	if _, exists := s.record.Notifications[key]; exists {
		return
	}
	// A leo_wait on the run already reports stalled: hold the notice back,
	// and the next sweep after the wait ends records it.
	if d.waitCoversRunLocked(s.record) {
		return
	}
	if s.record.Notifications == nil {
		s.record.Notifications = make(map[string]Notification)
	}
	n := Notification{Message: stallNoticeMessage(s.record, now.Sub(episode)) + pointerSuffix}
	if !s.record.Notify || s.record.CallerPaneID == "" || s.record.CallerHarness == "" {
		n.Disposition, n.SuppressedAt = NotificationSuppressed, now
	} else {
		n.Disposition, n.PendingAt = NotificationPending, now
	}
	s.record.Notifications[key] = n
	if err := d.persistNotificationRecordLocked(s); err != nil {
		if n.Disposition == NotificationPending {
			n.Disposition, n.FailedAt = NotificationFailed, now
			s.record.Notifications[key] = n
		}
		fmt.Fprintf(os.Stderr, "dispatch %s: recording stall notice: %v\n", s.record.ID, err)
	}
}

// stallNoticeMessage tells the caller a run's turn has gone quiet for quiet
// and what it can do about it.
func stallNoticeMessage(rec Record, quiet time.Duration) string {
	name := sanitizeNotification(rec.Name)
	if name == "" {
		name = sanitizeNotification(rec.Template)
	}
	subject := sanitizeNotification(rec.ID) + " (" + name + ")"
	if role := sanitizeNotification(rec.Role); role != "" {
		subject += " · " + role
	}
	return fmt.Sprintf("[leo] dispatch %s stalled on turn %s · quiet %s · leo_send_dispatch to steer or ask for status, leo_cancel it, or keep waiting",
		subject, openTurnNumber(rec), shortDuration(quiet.Truncate(time.Minute)))
}

// openTurnNumber is the 1-based number of rec's oldest open turn, "?" if none.
func openTurnNumber(rec Record) string {
	for i, t := range rec.Turns {
		if t.Outcome == "" {
			return strconv.Itoa(i + 1)
		}
	}
	return "?"
}

// stallNoticeStale reports a stall notice whose episode is over by the time
// it would be sent: the run ended, is blocked on the user, or woke up.
func stallNoticeStale(s *runState, key string, now time.Time) bool {
	if s.releasing {
		return true
	}
	episode, stalled := stallEpisodeLocked(s, now)
	return !stalled || key != stallNoticeKey(s.record.ID, episode)
}
