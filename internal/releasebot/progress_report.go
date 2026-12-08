package releasebot

import (
	"fmt"
	"time"
)

// Progress is the release job's task progress for the dashboard. Steps are
// ordered: preparation, the validation phase and its checks, publication, and
// verification. Percent counts only leaf tasks.
type ProgressReport struct {
	Total     int            `json:"total"`
	Completed int            `json:"completed"`
	Percent   int            `json:"percent"`
	Steps     []ProgressStep `json:"steps"`
}

// ProgressStep is one phase or publishability check.
type ProgressStep struct {
	Group    string    `json:"group,omitempty"`
	Name     string    `json:"name"`
	Status   string    `json:"status"`
	Started  time.Time `json:"started,omitempty"`
	Finished time.Time `json:"finished,omitempty"`
	Detail   string    `json:"detail,omitempty"`
}

var progressPhases = []struct {
	phase string
	label string
}{
	{"preflight", "Preparation"},
	{"validating", "Validation"},
	{"publish", "Publication"},
	{"verifying", "Verification"},
}

// Progress reports the current job's phases and checks. It is nil when there is
// no pending job. Running steps have Started set and Finished zero; the
// dashboard computes their elapsed time live.
func (s *State) ProgressReport() *ProgressReport {
	if s == nil || s.Job == nil {
		return nil
	}
	j := s.Job
	records := make(map[string]PhaseRecord, len(j.Phases))
	for _, record := range j.Phases {
		records[record.Phase] = record
	}
	current := -1
	for index, phase := range progressPhases {
		if phase.phase == j.Phase {
			current = index
		}
	}
	phaseStep := func(phase, label string, index int) ProgressStep {
		step := ProgressStep{Name: label, Status: "pending"}
		if record, ok := records[phase]; ok {
			step.Started, step.Finished = record.Started, record.Ended
			step.Status = "done"
			switch record.Outcome {
			case "failed":
				step.Status = "failed"
			case "interrupted":
				step.Status = "interrupted"
			case "superseded":
				step.Status = "skipped"
			}
			return step
		}
		if j.Phase == phase {
			step.Status = "running"
			step.Started = j.PhaseStarted
			if step.Started.IsZero() {
				step.Started = j.AttemptStarted
			}
			return step
		}
		if phase == "preflight" && j.Plan != nil {
			step.Status = "done"
			step.Started = j.AttemptStarted
			return step
		}
		if current > index {
			step.Status = "done"
		}
		return step
	}

	steps := make([]ProgressStep, 0, 4+8)
	completed, total := 0, 0
	preparation := phaseStep("preflight", "Preparation", 0)
	if preparation.Status == "done" {
		completed++
	}
	total++
	steps = append(steps, preparation)
	// Before the agent returns a plan, preparation is the only known task. The
	// checklist appears when the plan does.
	if j.Plan == nil {
		percent := 0
		if total > 0 {
			percent = completed * 100 / total
		}
		return &ProgressReport{Total: total, Completed: completed, Percent: percent, Steps: steps}
	}

	validation := phaseStep("validating", "Validation", 1)
	if _, hasCI := records["ci"]; hasCI || j.Phase == "ci" || j.Phase == "repairing" {
		ciStep := phaseStep("ci", "CI", 1)
		if j.Phase == "repairing" {
			ciStep.Status = "running"
			ciStep.Detail = "repairing broken jobs"
			if !j.PhaseStarted.IsZero() {
				ciStep.Started = j.PhaseStarted
			}
		}
		steps = append(steps, ciStep)
	} else {
		steps = append(steps, validation)
	}

	var checks []ProgressStep
	checkDone := 0
	if j.Plan != nil {
		for _, destination := range j.Plan.Destinations {
			for _, check := range destination.Checks {
				step := ProgressStep{Group: "Validation", Name: destination.Name + " · " + check.Kind, Status: "pending"}
				var record *CheckRecord
				for index := range j.Checks {
					if j.Checks[index].Destination == destination.Name && j.Checks[index].Kind == check.Kind {
						record = &j.Checks[index]
					}
				}
				if record != nil {
					step.Started = record.Started
					step.Finished = record.Ended
					switch {
					case record.Failed:
						step.Status = "failed"
					case record.Ended.IsZero():
						step.Status = "running"
					case record.Cached:
						step.Status = "done"
						step.Detail = "cached"
					default:
						step.Status = "done"
					}
				}
				if step.Status == "done" {
					checkDone++
				}
				checks = append(checks, step)
			}
		}
	}
	steps = append(steps, checks...)
	total += len(checks)
	completed += checkDone

	publication := phaseStep("publish", "Publication", 2)
	if publication.Status == "done" {
		completed++
	}
	total++
	steps = append(steps, publication)

	verification := phaseStep("verifying", "Verification", 3)
	if verification.Status == "done" {
		completed++
	}
	total++
	steps = append(steps, verification)

	if len(j.WorkflowJobs) > 0 {
		group := "Verification"
		if j.Phase == "ci" || j.Phase == "repairing" {
			group = "CI"
		}
		for _, wj := range j.WorkflowJobs {
			step := ProgressStep{
				Group:    group,
				Name:     wj.Name,
				Status:   "pending",
				Started:  wj.Started,
				Finished: wj.Ended,
			}
			if wj.Workflow != "" {
				step.Name = wj.Workflow + " · " + wj.Name
			}
			switch {
			case wj.Status == "completed" && (wj.Conclusion == "success" || wj.Conclusion == "skipped" || wj.Conclusion == "neutral"):
				step.Status = "done"
				completed++
			case wj.Status == "completed":
				step.Status = "failed"
				step.Detail = wj.Conclusion
			case wj.Status == "in_progress":
				step.Status = "running"
			case wj.Status == "queued" || wj.Status == "waiting":
				step.Status = "pending"
				step.Detail = wj.Status
			}
			if wj.Reruns > 0 {
				if step.Detail != "" {
					step.Detail += fmt.Sprintf(" · rerun %d", wj.Reruns)
				} else {
					step.Detail = fmt.Sprintf("rerun %d", wj.Reruns)
				}
			}
			total++
			steps = append(steps, step)
		}
	}

	percent := 0
	if total > 0 {
		percent = completed * 100 / total
	}
	return &ProgressReport{Total: total, Completed: completed, Percent: percent, Steps: steps}
}
