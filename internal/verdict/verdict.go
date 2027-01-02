package verdict

import (
	"fmt"
	"time"
)

type Verdict string

const (
	Observing  Verdict = "Observing"
	Passed     Verdict = "Passed"
	Rejected   Verdict = "Rejected"
	RolledBack Verdict = "RolledBack"
	Held       Verdict = "Held"
	Superseded Verdict = "Superseded"
)

type Reason string

const (
	WaitingForCopies      Reason = "WaitingForCopies"
	Measuring             Reason = "Measuring"
	Healthy               Reason = "Healthy"
	TooManyErrors         Reason = "TooManyErrors"
	TooSlow               Reason = "TooSlow"
	CopiesRestart         Reason = "CopiesRestart"
	CopiesNotReady        Reason = "CopiesNotReady"
	ImageNotDownloaded    Reason = "ImageNotDownloaded"
	ImagePending          Reason = "ImagePending"
	Intermittent          Reason = "Intermittent"
	NotStable             Reason = "NotStable"
	NoRoom                Reason = "NoRoom"
	DependencyUnavailable Reason = "DependencyUnavailable"
	NoEvidence            Reason = "NoEvidence"
	NotEnoughRequests     Reason = "NotEnoughRequests"
	ExistedBefore         Reason = "ExistedBefore"
	NewerVersion          Reason = "NewerVersion"
	ApplicationRemoved    Reason = "ApplicationRemoved"
	ReturnedVersionIsBad  Reason = "ReturnedVersionIsBad"
	NothingToReturnTo     Reason = "NothingToReturnTo"
	ChangesDatabase       Reason = "ChangesDatabase"
	ReturnRefused         Reason = "ReturnRefused"
)

const (
	repetitions     = 2
	forgiven        = 2
	comparable      = 2
	patience        = 3
	shortestWindow  = 15 * time.Second
	longestInterval = time.Minute
)

type Limits struct {
	ErrorPercent    float64
	Slow            time.Duration
	MinimumRequests float64
	ObserveFor      time.Duration
	ReadyWithin     time.Duration
	EvidenceWithin  time.Duration
	WarmUp          time.Duration
}

type Measurement struct {
	ErrorPercent float64
	Time95       time.Duration
}

type Evidence struct {
	Requests float64
	Now      Measurement
	Before   *Measurement
	// Window is how long before the reading Now started to be measured.
	Window time.Duration
	// WithWarmUp is true when few recent requests made Now include the first ones, which are slower.
	WithWarmUp bool
	// WholeErrorPercent goes back to the warm-up, and is only measured when few requests made Window longer.
	WholeErrorPercent float64
}

type Copies struct {
	Ready    bool
	Restarts int
	// ImageMissing is true only when the registry said that the image does not exist.
	ImageMissing bool
	// ImagePending is true when no copy started because its image did not arrive.
	ImagePending bool
	NoRoom       bool
	BackingOff   bool
	LastStart    time.Time
	Detail       string
}

type Dependency struct {
	Available bool
	Since     time.Time
}

type Reading struct {
	At         time.Time
	Copies     Copies
	Dependency Dependency
	Evidence   *Evidence
}

type State struct {
	WindowStart            time.Time
	ReadySince             time.Time
	NotReadySince          time.Time
	LastReading            time.Time
	LastEvidence           time.Time
	DependencyMissingSince time.Time
	DependencyFirstMissing time.Time
	ImageMissing           bool
	RestartsBefore         int
	ErrorReadings          int
	SlowReadings           int
	Readings               int
	BadReadings            int
	LastBadReading         time.Time
}

type Decision struct {
	Verdict Verdict
	Reason  Reason
	Message string
}

func Start(at time.Time) State {
	return State{WindowStart: at}
}

func (s State) Interrupted(at time.Time) bool {
	return !s.LastReading.IsZero() && (at.Before(s.LastReading) || at.Sub(s.LastReading) > longestInterval)
}

func (s State) Windows(at time.Time) (sinceStart, sinceLastReading time.Duration) {
	if s.Interrupted(at) {
		return shortestWindow, shortestWindow
	}
	last := s.LastReading
	if last.Before(s.WindowStart) {
		last = s.WindowStart
	}
	return max(at.Sub(s.WindowStart), shortestWindow), min(max(at.Sub(last), shortestWindow), longestInterval)
}

// SinceWarm answers zero while the copies are still warming up.
func (s State) SinceWarm(at time.Time, warmUp time.Duration) time.Duration {
	if s.Interrupted(at) || s.ReadySince.IsZero() {
		return 0
	}
	if window := at.Sub(s.ReadySince) - warmUp; window >= shortestWindow {
		return window
	}
	return 0
}

// SinceBad answers zero when there is no bad reading.
func (s State) SinceBad(at time.Time) time.Duration {
	if s.Interrupted(at) || s.LastBadReading.IsZero() {
		return 0
	}
	return at.Sub(s.LastBadReading)
}

func Decide(state State, reading Reading, limits Limits) (State, Decision) {
	switch {
	case state.LastReading.IsZero():
		state = startWindow(state.WindowStart, reading)
	case state.Interrupted(reading.At):
		state = startWindow(reading.At, reading)
	}
	state.LastReading = reading.At

	returned := !state.DependencyMissingSince.IsZero() || reading.Dependency.Since.After(state.WindowStart)
	if !reading.Dependency.Available || returned {
		return waitForDependency(state, reading, limits)
	}

	state.RestartsBefore = min(state.RestartsBefore, reading.Copies.Restarts)
	if restarts := reading.Copies.Restarts - state.RestartsBefore; restarts >= repetitions {
		return state, Decision{Rejected, CopiesRestart, join(fmt.Sprintf("A copy restarted %d times.", restarts), reading.Copies.Detail)}
	}

	state, enough := count(state, reading, limits)
	if decision, bad := blame(state, reading.Evidence, limits); bad {
		return state, decision
	}
	if !reading.Copies.Ready {
		return waitForCopies(state, reading, limits)
	}
	return judge(state, reading, limits, enough)
}

func waitForDependency(state State, reading Reading, limits Limits) (State, Decision) {
	first := state.DependencyFirstMissing
	if first.IsZero() {
		first = reading.At
	}
	state.DependencyFirstMissing = first
	if reading.At.Sub(first) >= patience*limits.EvidenceWithin {
		return state, Decision{Held, DependencyUnavailable, "A dependency of the application stops and returns again and again, so the version cannot be measured."}
	}
	if reading.Dependency.Available {
		state = startWindow(reading.At, reading)
		state.DependencyFirstMissing = first
		return state, Decision{Observing, DependencyUnavailable, "A dependency of the application returned a moment ago. Measuring again from now."}
	}
	if state.DependencyMissingSince.IsZero() {
		state.DependencyMissingSince = reading.At
	}
	if reading.At.Sub(state.DependencyMissingSince) >= limits.EvidenceWithin {
		return state, Decision{Held, DependencyUnavailable, "A dependency of the application is not available, so the version is not to blame."}
	}
	return state, Decision{Observing, DependencyUnavailable, "A dependency of the application does not answer. Waiting for it."}
}

func startWindow(at time.Time, reading Reading) State {
	return State{WindowStart: at, LastReading: reading.At, LastEvidence: reading.At, RestartsBefore: reading.Copies.Restarts}
}

func count(state State, reading Reading, limits Limits) (State, bool) {
	if reading.Evidence == nil {
		return state, false
	}
	state.LastEvidence = reading.At
	enough := reading.Evidence.Requests >= limits.MinimumRequests
	warm := reading.Copies.Ready && !state.ReadySince.IsZero() && reading.At.Sub(state.ReadySince) >= limits.WarmUp+shortestWindow
	errors := enough && reading.Evidence.Now.ErrorPercent > limits.ErrorPercent
	slow := enough && warm && !reading.Evidence.WithWarmUp && reading.Evidence.Now.Time95 > limits.Slow
	suspicious := state.ErrorReadings > 0 || state.SlowReadings > 0
	if (errors || slow || suspicious) && reading.At.Add(-reading.Evidence.Window).Before(state.LastBadReading) {
		return state, enough // The same requests would confirm or forget the bad reading.
	}
	state.ErrorReadings = inARow(state.ErrorReadings, errors)
	state.SlowReadings = inARow(state.SlowReadings, slow)
	if enough {
		state.Readings++
	}
	if errors || slow {
		state.BadReadings++
		state.LastBadReading = reading.At
	}
	return state, enough
}

func blame(state State, evidence *Evidence, limits Limits) (Decision, bool) {
	if evidence == nil {
		return Decision{}, false
	}
	now, before := evidence.Now, evidence.Before
	switch {
	case state.ErrorReadings >= repetitions && before != nil && before.ErrorPercent > limits.ErrorPercent && now.ErrorPercent <= comparable*before.ErrorPercent:
		return Decision{Held, ExistedBefore, fmt.Sprintf("%.1f%% of the answers are errors, but in the last approved version they were already %.1f%%.", now.ErrorPercent, before.ErrorPercent)}, true
	case state.ErrorReadings >= repetitions:
		return Decision{Rejected, TooManyErrors, join(fmt.Sprintf("%.1f%% of the answers are errors. The limit is %g%%.", now.ErrorPercent, limits.ErrorPercent), comparison(before, func(m Measurement) string { return fmt.Sprintf("%.1f%%", m.ErrorPercent) }))}, true
	case state.SlowReadings >= repetitions && before != nil && before.Time95 > limits.Slow && now.Time95 <= comparable*before.Time95:
		return Decision{Held, ExistedBefore, fmt.Sprintf("95%% of the requests take up to %s, but in the last approved version they already took %s.", round(now.Time95), round(before.Time95))}, true
	case state.SlowReadings >= repetitions:
		return Decision{Rejected, TooSlow, join(fmt.Sprintf("95%% of the requests take up to %s. The limit is %s.", round(now.Time95), limits.Slow), comparison(before, func(m Measurement) string { return round(m.Time95).String() }))}, true
	}
	return Decision{}, false
}

func comparison(before *Measurement, describe func(Measurement) string) string {
	if before == nil {
		return "There are no numbers of an approved version to compare."
	}
	return "In the last approved version: " + describe(*before) + "."
}

func waitForCopies(state State, reading Reading, limits Limits) (State, Decision) {
	state.ReadySince = time.Time{}
	state.LastEvidence = reading.At
	state.ImageMissing = state.ImageMissing || reading.Copies.ImageMissing
	lastTryIsOld := reading.Copies.BackingOff && !reading.Copies.LastStart.IsZero() && reading.Copies.LastStart.Before(state.WindowStart)
	if state.NotReadySince.IsZero() || lastTryIsOld {
		state.NotReadySince = reading.At
	}
	late := reading.At.Sub(state.NotReadySince) >= limits.ReadyWithin
	switch {
	case late && reading.Copies.NoRoom:
		return state, Decision{Held, NoRoom, join("The cluster has no room for the copies, so the version is not to blame.", reading.Copies.Detail)}
	case late && state.ImageMissing:
		return state, Decision{Rejected, ImageNotDownloaded, join("The image does not exist.", reading.Copies.Detail)}
	case late && reading.Copies.ImagePending:
		return state, Decision{Held, ImagePending, join("No copy started, and nothing says that the image does not exist, so the version is not to blame.", reading.Copies.Detail)}
	case late:
		return state, Decision{Rejected, CopiesNotReady, join(fmt.Sprintf("The copies were not ready in %s.", limits.ReadyWithin), reading.Copies.Detail)}
	case reading.At.Sub(state.WindowStart) >= patience*limits.ReadyWithin:
		return state, Decision{Held, NotStable, join("The copies become ready and stop being ready again.", reading.Copies.Detail)}
	}
	return state, Decision{Observing, WaitingForCopies, join("Waiting for the copies to be ready.", reading.Copies.Detail)}
}

func judge(state State, reading Reading, limits Limits, enough bool) (State, Decision) {
	state.NotReadySince, state.ImageMissing = time.Time{}, false
	if state.ReadySince.IsZero() {
		state.ReadySince = reading.At
	}
	if reading.Evidence == nil {
		if reading.At.Sub(state.LastEvidence) >= limits.EvidenceWithin {
			return state, Decision{Held, NoEvidence, "Prometheus did not give the numbers of this version."}
		}
		return state, Decision{Observing, NoEvidence, "Prometheus did not give the numbers of this version. Waiting."}
	}

	evidence := reading.Evidence
	suspicious := state.ErrorReadings > 0 || state.SlowReadings > 0
	observed := reading.At.Sub(state.ReadySince)
	if suspicious && reading.At.Sub(state.LastBadReading) >= limits.EvidenceWithin {
		return state, Decision{Held, NotEnoughRequests, "After a bad reading, too few requests arrived to confirm it or to forget it."}
	}
	if observed < limits.ObserveFor || suspicious || (!enough && observed < limits.EvidenceWithin) {
		return state, Decision{Observing, Measuring, fmt.Sprintf("%.0f requests measured.", evidence.Requests)}
	}
	if !enough {
		return state, Decision{Held, NotEnoughRequests, fmt.Sprintf("Only %.0f requests arrived. At least %.0f are necessary.", evidence.Requests, limits.MinimumRequests)}
	}
	if evidence.WholeErrorPercent > limits.ErrorPercent {
		if observed < limits.EvidenceWithin {
			return state, Decision{Observing, Measuring, fmt.Sprintf("%.0f requests measured. %.1f%% of all of them were errors.", evidence.Requests, evidence.WholeErrorPercent)}
		}
		return state, Decision{Held, Intermittent, fmt.Sprintf("%.1f%% of all the answers were errors, but they are too few and too far apart to blame the version.", evidence.WholeErrorPercent)}
	}
	if state.BadReadings > forgiven && state.BadReadings*4 > state.Readings {
		return state, Decision{Held, Intermittent, fmt.Sprintf("The version fails and recovers: %d of %d readings were over the limits.", state.BadReadings, state.Readings)}
	}
	return state, Decision{Passed, Healthy, fmt.Sprintf("%.0f requests measured. In the last ones, %.1f%% were errors and 95%% took up to %s.", evidence.Requests, evidence.Now.ErrorPercent, round(evidence.Now.Time95))}
}

func inARow(count int, happened bool) int {
	if happened {
		return count + 1
	}
	return 0
}

func round(duration time.Duration) time.Duration {
	return duration.Round(time.Millisecond)
}

func join(sentence, detail string) string {
	if detail == "" {
		return sentence
	}
	return sentence + " " + detail
}
