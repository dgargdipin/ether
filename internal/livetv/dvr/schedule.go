package dvr

import (
	"context"
	"database/sql"
	"sort"
)

type scheduleSlot struct {
	channel string
	startMS int64
}

func slotOf(j Job) scheduleSlot {
	return scheduleSlot{j.Programme.ChannelID, j.Programme.Start.UnixMilli()}
}

func occupiesSlot(j Job) bool {
	return j.Status.Pending() || j.Status == JobRecording
}

// activeSlotJobs is also used by explicit recording requests, which take the
// same viewer lock as reconciliation before looking up a reservation.
func activeSlotJobs(ctx context.Context, tx *sql.Tx, userID int64, slot scheduleSlot) ([]Job, error) {
	return queryJobRows(ctx, tx, `SELECT data FROM livetv_dvr_jobs
WHERE user_id=? AND channel_id=? AND start_ms=? AND status IN ('scheduled','conflict','recording')
ORDER BY CASE WHEN status='recording' THEN 0 WHEN rule_id='' THEN 1 ELSE 2 END, id`,
		userID, slot.channel, slot.startMS)
}

// reconcileSchedule settles releases and destinations together. The caller
// supplies the live occupants, including jobs that the guide did not cover.
func reconcileSchedule(intents *scheduleIntents, occupants []Job) (insert, update []Job) {
	released := map[string]bool{}
	for i, next := range intents.update {
		prev := intents.sources[i]
		if occupiesSlot(prev) && (intents.assignments[i] || !occupiesSlot(next) || slotOf(prev) != slotOf(next)) {
			released[prev.ID] = true
		}
	}
	occupied := map[scheduleSlot]Job{}
	for _, job := range occupants {
		if !occupiesSlot(job) || released[job.ID] {
			continue
		}
		slot := slotOf(job)
		old, exists := occupied[slot]
		if !exists || (old.RuleID != "" && job.RuleID == "") {
			occupied[slot] = job
		}
	}

	// Explicit moves take precedence over rule jobs. If a move is blocked,
	// its original slot stays reserved and may block another explicit move.
	oneOffMoves := map[scheduleSlot]int{}
	blocked := map[int]bool{}
	var restore []int
	for i, next := range intents.update {
		prev := intents.sources[i]
		if next.RuleID != "" || !occupiesSlot(next) || slotOf(prev) == slotOf(next) {
			continue
		}
		slot := slotOf(next)
		_, taken := occupied[slot]
		_, moving := oneOffMoves[slot]
		if taken || moving {
			restore = append(restore, i)
		} else {
			oneOffMoves[slot] = i
		}
	}
	for len(restore) > 0 {
		i := restore[len(restore)-1]
		restore = restore[:len(restore)-1]
		blocked[i] = true
		prev := intents.sources[i]
		slot := slotOf(prev)
		occupied[slot] = prev
		if move, ok := oneOffMoves[slot]; ok {
			delete(oneOffMoves, slot)
			restore = append(restore, move)
		}
	}
	for slot, i := range oneOffMoves {
		occupied[slot] = intents.update[i]
	}

	type candidate struct {
		job         Job
		updateIndex int // -1 for a new job
	}
	candidates := make([]candidate, 0, len(intents.update)+len(intents.insert))
	reconciled := make(map[int]Job, len(intents.update))
	for i, next := range intents.update {
		if intents.assignments[i] {
			candidates = append(candidates, candidate{next, i})
		} else if !blocked[i] {
			reconciled[i] = next
		}
	}
	for _, job := range intents.insert {
		candidates = append(candidates, candidate{job, -1})
	}
	rank := make(map[string]int, len(intents.rules))
	for i, rule := range intents.rules {
		rank[rule.ID] = i
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return rank[candidates[i].job.RuleID] < rank[candidates[j].job.RuleID]
	})
	for _, candidate := range candidates {
		next, i := candidate.job, candidate.updateIndex
		slot := slotOf(next)
		owner, taken := occupied[slot]
		if i < 0 {
			if !taken {
				occupied[slot] = next
				insert = append(insert, next)
			}
			continue
		}
		prev := intents.sources[i]
		if taken {
			if occupiesSlot(prev) {
				// Keep the rule's history at the original slot and retain
				// the reference to the recording that covers its airing.
				prev.Status, prev.Reason = JobSkipped, ReasonNotInGuide
				prev.CoveredByJobID = owner.ID
				reconciled[i] = prev
			}
			continue
		}
		occupied[slot] = next
		if !sameScheduleRevision(prev, next) {
			reconciled[i] = next
		}
	}

	// Report and persist changes in source order. Rule precedence only
	// decides who owns a destination.
	for i := range intents.update {
		if job, ok := reconciled[i]; ok {
			update = append(update, job)
		}
	}
	return insert, update
}

// readScheduleSlots fetches only the slots a plan could change.
func readScheduleSlots(ctx context.Context, tx *sql.Tx, userID int64, intents *scheduleIntents) ([]Job, error) {
	slots := map[scheduleSlot]bool{}
	for _, jobs := range [][]Job{intents.sources, intents.update, intents.insert} {
		for _, job := range jobs {
			slots[slotOf(job)] = true
		}
	}
	var occupants []Job
	for slot := range slots {
		jobs, err := activeSlotJobs(ctx, tx, userID, slot)
		if err != nil {
			return nil, err
		}
		occupants = append(occupants, jobs...)
	}
	return occupants, nil
}
