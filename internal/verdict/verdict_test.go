package verdict

import (
	"strings"
	"testing"
	"time"
)

var (
	start  = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	limits = Limits{
		ErrorPercent:    5,
		Slow:            500 * time.Millisecond,
		MinimumRequests: 50,
		ObserveFor:      2 * time.Minute,
		ReadyWithin:     3 * time.Minute,
		EvidenceWithin:  5 * time.Minute,
		WarmUp:          30 * time.Second,
	}
)

const interval = 15 * time.Second

func good() Reading {
	return Reading{
		Copies:     Copies{Ready: true},
		Dependency: Dependency{Available: true, Since: start.Add(-time.Hour)},
		Evidence:   &Evidence{Requests: 500, Now: Measurement{Time95: 40 * time.Millisecond}, Before: &Measurement{Time95: 40 * time.Millisecond}},
	}
}

func with(changes ...func(*Reading)) Reading {
	reading := good()
	for _, change := range changes {
		change(&reading)
	}
	return reading
}

func errorPercent(now float64) func(*Reading) {
	return func(r *Reading) { r.Evidence.Now.ErrorPercent = now }
}
func errorPercentBefore(before float64) func(*Reading) {
	return func(r *Reading) { r.Evidence.Before.ErrorPercent = before }
}
func time95(now time.Duration) func(*Reading) {
	return func(r *Reading) { r.Evidence.Now.Time95 = now }
}
func time95Before(before time.Duration) func(*Reading) {
	return func(r *Reading) { r.Evidence.Before.Time95 = before }
}
func requests(quantity float64) func(*Reading) {
	return func(r *Reading) { r.Evidence.Requests = quantity }
}
func restarts(quantity int) func(*Reading) { return func(r *Reading) { r.Copies.Restarts = quantity } }
func notReadyYet(r *Reading)               { r.Copies.Ready = false }
func imageMissing(r *Reading)              { r.Copies.Ready, r.Copies.ImageMissing = false, true }
func imagePending(r *Reading)              { r.Copies.Ready, r.Copies.ImagePending = false, true }
func withWarmUp(r *Reading)                { r.Evidence.WithWarmUp = true }
func lastTry(at time.Duration) func(*Reading) {
	return func(r *Reading) { r.Copies.Ready, r.Copies.BackingOff, r.Copies.LastStart = false, true, start.Add(at) }
}
func noRoom(r *Reading)            { r.Copies.Ready, r.Copies.NoRoom = false, true }
func nothingBefore(r *Reading)     { r.Evidence.Before = nil }
func blind(r *Reading)             { r.Evidence = nil }
func dependencyStopped(r *Reading) { r.Dependency.Available = false }
func dependencySince(at time.Duration) func(*Reading) {
	return func(r *Reading) { r.Dependency.Since = start.Add(at) }
}

func repeat(reading Reading, times int) []Reading {
	readings := make([]Reading, times)
	for i := range readings {
		readings[i] = reading
	}
	return readings
}

func sequence(groups ...[]Reading) []Reading {
	var all []Reading
	for _, group := range groups {
		all = append(all, group...)
	}
	return all
}

func run(t *testing.T, readings []Reading) (Decision, time.Duration) {
	t.Helper()
	state := Start(start)
	var decision Decision
	for i, reading := range readings {
		if reading.At.IsZero() {
			reading.At = start.Add(time.Duration(i) * interval)
		}
		state, decision = Decide(state, reading, limits)
		if decision.Verdict != Observing {
			return decision, reading.At.Sub(start)
		}
	}
	return decision, time.Duration(len(readings)-1) * interval
}

func TestVerdicts(t *testing.T) {
	tests := map[string]struct {
		readings []Reading
		verdict  Verdict
		reason   Reason
		after    time.Duration
	}{
		"good version passes after two minutes": {repeat(good(), 20), Passed, Healthy, 2 * time.Minute},
		"time counts only after the copies are ready": {
			sequence(repeat(with(notReadyYet), 4), repeat(good(), 20)), Passed, Healthy, 3 * time.Minute},
		"broken version is rejected in two readings": {
			sequence(repeat(with(notReadyYet, blind), 2), repeat(with(errorPercent(38)), 10)), Rejected, TooManyErrors, 45 * time.Second},
		"errors count while one copy is still starting": {
			repeat(with(notReadyYet, errorPercent(100)), 10), Rejected, TooManyErrors, 15 * time.Second},
		"errors at the limit are accepted": {repeat(with(errorPercent(5)), 20), Passed, Healthy, 2 * time.Minute},
		"one bad reading alone does not decide": {
			sequence(repeat(good(), 3), repeat(with(errorPercent(90)), 1), repeat(good(), 20)), Passed, Healthy, 2 * time.Minute},
		"bad readings that are not in a row do not add": {
			sequence(repeat(with(errorPercent(90)), 1), repeat(good(), 1), repeat(with(errorPercent(90)), 1), repeat(good(), 20)), Passed, Healthy, 2 * time.Minute},
		"a bad reading at the end asks for one more": {
			sequence(repeat(good(), 8), repeat(with(errorPercent(90)), 1), repeat(good(), 5)), Passed, Healthy, 135 * time.Second},
		"a bad reading without evidence after it continues suspicious": {
			sequence(repeat(good(), 7), repeat(with(errorPercent(90)), 1), repeat(with(blind), 1), repeat(with(errorPercent(90)), 1)), Rejected, TooManyErrors, 135 * time.Second},
		"slow version is rejected": {
			repeat(with(time95(900*time.Millisecond)), 20), Rejected, TooSlow, time.Minute},
		"slow only while it starts is accepted": {
			sequence(repeat(with(time95(3*time.Second)), 3), repeat(good(), 20)), Passed, Healthy, 2 * time.Minute},
		"few requests with one error wait for more": {
			repeat(with(requests(3), errorPercent(33)), 30), Held, NotEnoughRequests, 5 * time.Minute},
		"no requests is held": {repeat(with(requests(0)), 30), Held, NotEnoughRequests, 5 * time.Minute},
		"requests that arrive late are used": {
			sequence(repeat(with(requests(3)), 12), repeat(good(), 5)), Passed, Healthy, 3 * time.Minute},
		"no evidence is held": {
			repeat(with(blind), 30), Held, NoEvidence, 5 * time.Minute},
		"evidence that returns in time is used": {
			sequence(repeat(with(blind), 7), repeat(good(), 20)), Passed, Healthy, 2 * time.Minute},
		"evidence lost in the middle never approves": {
			sequence(repeat(good(), 5), repeat(with(blind), 30)), Held, NoEvidence, 6 * time.Minute},
		"errors that existed before are not its fault": {
			repeat(with(errorPercent(40), errorPercentBefore(39)), 5), Held, ExistedBefore, 15 * time.Second},
		"slowness that existed before is not its fault": {
			repeat(with(time95(time.Second), time95Before(time.Second)), 9), Held, ExistedBefore, time.Minute},
		"slowness before does not excuse errors": {
			repeat(with(errorPercent(40), time95Before(time.Second)), 5), Rejected, TooManyErrors, 15 * time.Second},
		"bad first version has nothing to compare": {
			repeat(with(errorPercent(40), nothingBefore), 5), Rejected, TooManyErrors, 15 * time.Second},
		"cluster without room is not its fault": {
			repeat(with(noRoom, blind), 20), Held, NoRoom, 3 * time.Minute},
		"dependency still starting in a new cluster": {
			sequence(repeat(with(dependencyStopped, notReadyYet, blind), 15), repeat(with(dependencySince(215*time.Second)), 20)), Passed, Healthy, 6 * time.Minute},
		"never ready is rejected at the limit": {
			repeat(with(notReadyYet, blind), 20), Rejected, CopiesNotReady, 3 * time.Minute},
		"image that does not exist": {
			repeat(with(imageMissing, blind), 20), Rejected, ImageNotDownloaded, 3 * time.Minute},
		"image that did not arrive is not its fault": {
			repeat(with(imagePending, blind), 20), Held, ImagePending, 3 * time.Minute},
		"image that the registry denied once does not exist": {
			sequence(repeat(with(imageMissing, blind), 1), repeat(with(imagePending, blind), 20)), Rejected, ImageNotDownloaded, 3 * time.Minute},
		"image that arrives late is measured": {
			sequence(repeat(with(imagePending, blind), 11), repeat(good(), 20)), Passed, Healthy, 285 * time.Second},
		"no attempt to start since the window opened": {
			repeat(with(lastTry(-time.Minute), blind), 40), Held, NotStable, 9 * time.Minute},
		"one attempt after a long wait is enough to recover": {
			sequence(repeat(with(lastTry(-time.Minute), blind), 20), repeat(with(notReadyYet, blind), 2), repeat(good(), 20)), Passed, Healthy, 450 * time.Second},
		"attempts that fail in the window are its fault": {
			repeat(with(lastTry(time.Second), blind), 20), Rejected, CopiesNotReady, 3 * time.Minute},
		"bad and good in turns is never approved": {
			inTurns(with(errorPercent(100)), good(), 30), Held, Intermittent, 2*time.Minute + interval},
		"errors much worse than before are its fault": {
			repeat(with(errorPercent(100), errorPercentBefore(6)), 5), Rejected, TooManyErrors, 15 * time.Second},
		"slowness much worse than before is its fault": {
			repeat(with(time95(30*time.Second), time95Before(501*time.Millisecond)), 9), Rejected, TooSlow, time.Minute},
		"a failure that started just before is not its fault": {
			repeat(with(errorPercent(100), errorPercentBefore(66)), 5), Held, ExistedBefore, 15 * time.Second},
		"the slow start of few requests does not count": {
			repeat(with(time95(900*time.Millisecond), withWarmUp), 20), Passed, Healthy, 2 * time.Minute},
		"dependency that stops and returns without end": {
			inGroups(repeat(good(), 7), repeat(with(dependencyStopped), 1), 20), Held, DependencyUnavailable, 17*time.Minute + 3*interval},
		"not ready for a moment, late, is forgiven": {
			sequence(repeat(with(notReadyYet), 10), repeat(good(), 5), repeat(with(notReadyYet), 1), repeat(good(), 20)), Passed, Healthy, 6 * time.Minute},
		"ready and not ready without end is held": {
			sequence(alternating(40)), Held, NotStable, 9 * time.Minute},
		"copy that restarts twice": {
			sequence(repeat(with(notReadyYet, blind), 2), repeat(with(notReadyYet, blind, restarts(1)), 1), repeat(with(notReadyYet, blind, restarts(2)), 3)), Rejected, CopiesRestart, 45 * time.Second},
		"restarts older than the check do not count": {repeat(with(restarts(7)), 20), Passed, Healthy, 2 * time.Minute},
		"one restart is accepted":                    {sequence(repeat(good(), 2), repeat(with(restarts(1)), 20)), Passed, Healthy, 2 * time.Minute},
		"restarts count from the smallest number": {
			sequence(repeat(with(restarts(7)), 1), repeat(with(restarts(0)), 1), repeat(with(restarts(2)), 5)), Rejected, CopiesRestart, 30 * time.Second},
		"stopped dependency is held, even with errors": {
			sequence(repeat(good(), 2), repeat(with(dependencyStopped, errorPercent(100)), 30)), Held, DependencyUnavailable, 330 * time.Second},
		"dependency that misses one reading starts the window again": {
			sequence(repeat(good(), 2), repeat(with(dependencyStopped, errorPercent(100)), 1), repeat(good(), 20)), Passed, Healthy, 3 * time.Minute},
		"dependency that restarted between readings excuses the errors": {
			sequence(repeat(good(), 2), repeat(with(errorPercent(80), dependencySince(25*time.Second)), 2), repeat(with(dependencySince(25*time.Second)), 20)), Passed, Healthy, 165 * time.Second},
		"errors that continue after the dependency returned are its fault": {
			sequence(repeat(good(), 2), repeat(with(errorPercent(80), dependencySince(25*time.Second)), 9)), Rejected, TooManyErrors, time.Minute},
		"healthy dependency and version that cannot reach it": {
			repeat(with(errorPercent(100)), 5), Rejected, TooManyErrors, 15 * time.Second},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			decision, after := run(t, test.readings)
			if decision.Verdict != test.verdict || decision.Reason != test.reason || after != test.after {
				t.Fatalf("got %s %s after %s, want %s %s after %s", decision.Verdict, decision.Reason, after, test.verdict, test.reason, test.after)
			}
			if decision.Message == "" {
				t.Fatal("a verdict without an explanation")
			}
		})
	}
}

func inTurns(first, second Reading, quantity int) []Reading {
	return inGroups([]Reading{first}, []Reading{second}, quantity)
}

func inGroups(first, second []Reading, times int) []Reading {
	var all []Reading
	for range times {
		all = sequence(all, first, second)
	}
	return all
}

func alternating(quantity int) []Reading {
	readings := make([]Reading, quantity)
	for i := range readings {
		readings[i] = with(notReadyYet, blind)
		if i%4 == 3 {
			readings[i] = good()
		}
	}
	return readings
}

func TestTimeThatJumpsStartsTheWindowAgain(t *testing.T) {
	for name, jump := range map[string]time.Duration{"the computer slept": 8 * time.Hour, "the clock went back": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			state := Start(start)
			for i := range 7 {
				state, _ = Decide(state, at(with(errorPercent(float64(90*(i/6)))), time.Duration(i)*interval), limits)
			}
			if state.ErrorReadings != 1 {
				t.Fatalf("the sequence before the jump is wrong: %+v", state)
			}

			woke := 90*time.Second + jump
			state, decision := Decide(state, at(with(errorPercent(90), restarts(1)), woke), limits)
			if decision.Verdict != Observing || state.ErrorReadings != 1 || state.RestartsBefore != 1 {
				t.Fatalf("old readings were used after the jump: %+v %+v", decision, state)
			}

			for i := 1; i < 8; i++ {
				state, decision = Decide(state, at(with(restarts(1)), woke+time.Duration(i)*interval), limits)
				if decision.Verdict != Observing {
					t.Fatalf("decided %s only %s after waking", decision.Verdict, time.Duration(i)*interval)
				}
			}
			if _, decision = Decide(state, at(with(restarts(1)), woke+2*time.Minute), limits); decision.Verdict != Passed {
				t.Fatalf("got %s two minutes after waking", decision.Verdict)
			}
		})
	}
}

func at(reading Reading, after time.Duration) Reading {
	reading.At = start.Add(after)
	return reading
}

func TestWindowsNeverUseTheSameRequestsTwice(t *testing.T) {
	state := State{WindowStart: start, LastReading: start.Add(40 * time.Second)}
	sinceStart, sinceLast := state.Windows(start.Add(60 * time.Second))
	if sinceStart != time.Minute || sinceLast != 20*time.Second {
		t.Fatalf("got %s and %s", sinceStart, sinceLast)
	}
	if sinceStart, sinceLast = state.Windows(start.Add(3 * time.Hour)); sinceStart != shortestWindow || sinceLast != shortestWindow {
		t.Fatalf("after an interruption got %s and %s", sinceStart, sinceLast)
	}
	if sinceStart, sinceLast = Start(start).Windows(start); sinceStart != shortestWindow || sinceLast != shortestWindow {
		t.Fatalf("at the first reading got %s and %s", sinceStart, sinceLast)
	}
}

func TestTheWarmUpIsNotInTheWindowOfTheTimes(t *testing.T) {
	ready := State{WindowStart: start, ReadySince: start.Add(time.Minute), LastReading: start.Add(3 * time.Minute)}
	notReady := State{WindowStart: start, LastReading: start.Add(3 * time.Minute)}
	tests := []struct {
		state State
		after time.Duration
		want  time.Duration
	}{
		{ready, 195 * time.Second, 105 * time.Second},
		{State{ReadySince: start, LastReading: start}, 40 * time.Second, 0},
		{ready, 8 * time.Hour, 0},
		{notReady, 195 * time.Second, 0},
	}
	for _, test := range tests {
		if got := test.state.SinceWarm(start.Add(test.after), limits.WarmUp); got != test.want {
			t.Errorf("after %s got %s, want %s", test.after, got, test.want)
		}
	}
}

func measuredIn(window time.Duration) func(*Reading) {
	return func(r *Reading) { r.Evidence.Window = window }
}

func TestTheSameBadRequestsNeverCountTwice(t *testing.T) {
	sinceStart := func(after time.Duration) Reading { return at(with(errorPercent(10), measuredIn(after)), after) }
	var overlapping []Reading
	for after := interval; after <= 10*time.Minute; after += interval {
		overlapping = append(overlapping, sinceStart(after))
	}
	if decision, after := run(t, overlapping); decision.Verdict != Held || decision.Reason != NotEnoughRequests || after != interval+limits.EvidenceWithin {
		t.Fatalf("got %s %s after %s", decision.Verdict, decision.Reason, after)
	}
	separate := []Reading{sinceStart(interval), sinceStart(2 * interval), at(with(errorPercent(10), measuredIn(2*interval)), 3*interval)}
	if decision, _ := run(t, separate); decision.Reason != TooManyErrors {
		t.Fatalf("got %s %s", decision.Verdict, decision.Reason)
	}
}

func TestACleanReadingWithTheSameRequestsDoesNotForget(t *testing.T) {
	bad := at(with(errorPercent(10), measuredIn(interval)), interval)
	sameRequests := at(with(measuredIn(2*interval)), 2*interval)
	if decision, _ := run(t, []Reading{bad, sameRequests, at(with(errorPercent(10), measuredIn(interval)), 3*interval)}); decision.Reason != TooManyErrors {
		t.Fatalf("got %s %s", decision.Verdict, decision.Reason)
	}
	otherRequests := at(with(measuredIn(interval)), 2*interval)
	if decision, _ := run(t, []Reading{bad, otherRequests, at(with(errorPercent(10), measuredIn(interval)), 3*interval)}); decision.Verdict != Observing {
		t.Fatalf("got %s %s", decision.Verdict, decision.Reason)
	}
}

func TestMessagesCarryTheNumbers(t *testing.T) {
	decision, _ := run(t, repeat(with(errorPercent(38.04)), 5))
	if !strings.Contains(decision.Message, "38.0%") || !strings.Contains(decision.Message, "limit is 5%") {
		t.Fatal(decision.Message)
	}
	decision, _ = run(t, repeat(with(time95(912345*time.Microsecond)), 9))
	if !strings.Contains(decision.Message, "912ms") || !strings.Contains(decision.Message, "40ms") {
		t.Fatal(decision.Message)
	}
}
