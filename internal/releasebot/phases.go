package releasebot

import "time"

// beginPhase starts a job phase on the current attempt and closes the previous
// one. The dashboard reads these records for per-step durations.
func (e *engine) beginPhase(s *State, phase string) {
	if s == nil || s.Job == nil {
		return
	}
	j := s.Job
	if j.Phase == phase && !j.PhaseStarted.IsZero() {
		return
	}
	now := e.now().UTC()
	if j.Phase != "" && !j.PhaseStarted.IsZero() {
		j.Phases = append(j.Phases, PhaseRecord{Phase: j.Phase, Started: j.PhaseStarted, Ended: now})
	}
	j.Phase = phase
	j.PhaseStarted = now
}

// endPhase closes the running phase with an outcome. It is safe when no phase
// is running.
func (e *engine) endPhase(s *State, outcome string) {
	if s == nil || s.Job == nil {
		return
	}
	j := s.Job
	if j.PhaseStarted.IsZero() {
		return
	}
	j.Phases = append(j.Phases, PhaseRecord{Phase: j.Phase, Started: j.PhaseStarted, Ended: e.now().UTC(), Outcome: outcome})
	j.PhaseStarted = time.Time{}
}
