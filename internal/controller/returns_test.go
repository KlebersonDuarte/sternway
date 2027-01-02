package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/KlebersonDuarte/Sternway/api/v1alpha1"
	"github.com/KlebersonDuarte/Sternway/internal/gitops"
)

const apiFile = "environments/local/api.yaml"

type falseGit struct {
	image   string
	commits []gitops.Return
	err     error
	lost    bool
	marked  bool
	calls   int
}

func (g *falseGit) Image(context.Context, string) (string, error) { return g.image, g.err }

func (g *falseGit) Return(ctx context.Context, change gitops.Return) (string, error) {
	g.calls++
	if g.err != nil {
		return "", g.err
	}
	if commit, _ := g.Find(ctx, change.File, change.Check); commit != "" {
		return commit, nil
	}
	if g.image != change.From {
		return "", gitops.ErrOtherVersion
	}
	if g.marked {
		return "", gitops.ErrIrreversible
	}
	g.image = change.To
	g.commits = append(g.commits, change)
	if g.lost {
		g.lost = false
		return "", errors.New("the answer was lost")
	}
	return fmt.Sprintf("commit-%d", len(g.commits)), nil
}

func (g *falseGit) Find(_ context.Context, _, check string) (string, error) {
	if g.err != nil {
		return "", g.err
	}
	for i, commit := range g.commits {
		if commit.Check == check {
			return fmt.Sprintf("commit-%d", i+1), nil
		}
	}
	return "", nil
}

func newReturningWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.git = &falseGit{image: imageOf("1.0.0")}
	w.restart()
	w.changePolicy(func(policy *v1alpha1.ReleasePolicy) { policy.Spec.Rollback = &v1alpha1.RollbackPolicy{File: apiFile} })
	return w
}

func (w *world) changePolicy(change func(*v1alpha1.ReleasePolicy)) {
	w.Helper()
	var policy v1alpha1.ReleasePolicy
	w.must(w.client.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "api"}, &policy))
	change(&policy)
	w.must(w.client.Update(context.Background(), &policy))
}

func (w *world) publishInGit(version string) {
	w.Helper()
	w.git.image = imageOf(version)
	w.publish(version)
}

func (w *world) deliver() {
	w.Helper()
	w.publish(strings.Split(strings.TrimPrefix(w.git.image, "registry/api:"), "@")[0])
}

func (w *world) approve(versions ...string) {
	w.Helper()
	w.numbers.errorPercent = 0
	for _, version := range versions {
		w.publishInGit(version)
		w.pass(3 * time.Minute)
	}
}

func (w *world) publishBroken(version string) {
	w.Helper()
	w.numbers.errorPercent = 38
	w.publishInGit(version)
	w.pass(30 * time.Second)
}

func (w *world) recheck() {
	w.Helper()
	check := w.newest()
	check.Annotations = map[string]string{recheckAnnotation: "now"}
	w.must(w.client.Update(context.Background(), &check))
}

func (w *world) newest() v1alpha1.ReleaseCheck {
	w.Helper()
	checks := w.checks()
	return checks[len(checks)-1]
}

func (w *world) expectHeld(reason string, commits int) {
	w.Helper()
	check := w.newest()
	if check.Status.Verdict != "Held" || check.Status.Reason != reason || len(w.git.commits) != commits {
		w.Fatalf("got %s %s with %d commits: %s", check.Status.Verdict, check.Status.Reason, len(w.git.commits), check.Status.Message)
	}
}

func TestABadVersionGoesBackToTheApprovedOne(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.publishBroken("2.0.0")
	w.expect("1.0.0 Passed, 2.0.0 RolledBack")

	check := w.newest()
	commit := w.git.commits[0]
	if w.git.image != imageOf("1.0.0") || commit.File != apiFile || commit.Title != "revert: return api to 1.0.0" ||
		!strings.Contains(commit.Explanation, "Version 2.0.0 was rejected. 38.0% of the answers are errors.") || commit.Check != namespace+"/"+check.Name {
		t.Fatalf("%+v", commit)
	}
	if rollback := check.Status.Rollback; rollback.Commit != "commit-1" || rollback.Version != "1.0.0" || rollback.FinishedAt == nil || rollback.Problem != "" {
		t.Fatalf("%+v", rollback)
	}
	if check.Status.Reason != "TooManyErrors" || check.Status.Evidence.ErrorPercent != "38.0%" {
		t.Fatalf("the reason was lost: %+v", check.Status)
	}

	w.deliver()
	w.approve("1.0.0")
	w.expect("1.0.0 Passed, 2.0.0 RolledBack, 1.0.0 Passed")
	if returned := w.newest(); returned.Spec.ReturnOf != check.Name {
		t.Fatalf("got %q", returned.Spec.ReturnOf)
	}
}

func TestTheDestinationSkipsVersionsThatWereNotApproved(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0", "1.1.0")
	w.publishInGit("1.2.0")
	w.reconcile()
	w.publishBroken("2.0.0")
	w.expect("1.0.0 Passed, 1.1.0 Passed, 1.2.0 Superseded, 2.0.0 RolledBack")
	if w.git.image != imageOf("1.1.0") {
		t.Fatal(w.git.image)
	}
}

func TestOneReturnNeverUndoesAnother(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("0.9.0", "1.0.0")
	w.publishBroken("2.0.0")
	w.deliver()
	w.pass(time.Minute)
	w.expectHeld("ReturnedVersionIsBad", 1)
	w.pass(20 * time.Minute)
	w.expectHeld("ReturnedVersionIsBad", 1)

	w.publishBroken("3.0.0")
	w.expect("0.9.0 Passed, 1.0.0 Passed, 2.0.0 RolledBack, 1.0.0 Held, 3.0.0 RolledBack")
	if w.git.image != imageOf("0.9.0") {
		t.Fatalf("the version that failed after its return was used again: %s", w.git.image)
	}
}

func TestAVersionIsNeverItsOwnDestination(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0", "2.0.0", "1.0.0")
	w.numbers.errorPercent = 0
	w.publishInGit("2.0.0")
	w.reconcile()
	w.numbers.errorPercent = 50
	w.pass(time.Minute)
	if w.git.image != imageOf("1.0.0") || w.newest().Status.Verdict != "RolledBack" {
		t.Fatalf("%s: %s", w.git.image, w.history())
	}
}

func TestTheFirstVersionHasNowhereToGo(t *testing.T) {
	w := newReturningWorld(t)
	w.numbers.errorPercent = 38
	w.pass(time.Minute)
	w.expectHeld("NothingToReturnTo", 0)
}

func TestNothingIsUndoneAfterAChangeOfTheDatabase(t *testing.T) {
	mark := func(w *world, value string) {
		w.changeDeployment(func(d *appsv1.Deployment) { d.Annotations = map[string]string{irreversibleAnnotation: value} })
	}
	t.Run("the version itself", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		mark(w, "true")
		w.publishBroken("2.0.0")
		w.expectHeld("ChangesDatabase", 0)
	})
	t.Run("a version after it", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		mark(w, "true")
		w.publishInGit("2.0.0")
		w.reconcile()
		mark(w, "")
		w.publishBroken("3.0.0")
		w.expectHeld("ChangesDatabase", 0)
	})
	t.Run("after it was approved", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		mark(w, "true")
		w.approve("2.0.0")
		mark(w, "")
		w.publishBroken("3.0.0")
		if w.git.image != imageOf("2.0.0") {
			t.Fatal(w.git.image)
		}
	})
}

func TestWithoutAutomaticReturnThereIsOnlyTheVerdict(t *testing.T) {
	w := newReturningWorld(t)
	w.changePolicy(func(policy *v1alpha1.ReleasePolicy) { policy.Spec.Rollback = nil })
	w.approve("1.0.0")
	w.publishBroken("2.0.0")
	w.pass(5 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected")
	if w.git.calls != 0 || w.newest().Status.Rollback != nil {
		t.Fatal("Git was called")
	}
}

func TestTheReturnWaitsForGit(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.err = errors.New("Git did not answer")
	w.publishBroken("2.0.0")
	w.expect("1.0.0 Passed, 2.0.0 Rejected")
	decided := w.newest().Status.FinishedAt
	w.pass(2 * time.Hour)
	if result := w.reconcile(); result.RequeueAfter != longestRetry {
		t.Fatal(result.RequeueAfter)
	}
	if problem := w.newest().Status.Rollback.Problem; problem != "Git did not answer" {
		t.Fatal(problem)
	}
	w.restart()
	w.git.err = nil
	w.reconcile()
	w.expect("1.0.0 Passed, 2.0.0 RolledBack")
	if check := w.newest(); !check.Status.FinishedAt.Equal(decided) || check.Status.Rollback.Problem != "" {
		t.Fatalf("%+v", check.Status)
	}
}

func TestTheFirstRetriesAreFast(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.err = errors.New("Git did not answer")
	w.numbers.errorPercent = 38
	w.publishInGit("2.0.0")
	w.reconcile()
	w.now = w.now.Add(betweenReadings)
	if result := w.reconcile(); result.RequeueAfter != shortestRetry || !ptr(w.newest()).Returning() {
		t.Fatal(result.RequeueAfter, w.history())
	}
}

func ptr(check v1alpha1.ReleaseCheck) *v1alpha1.ReleaseCheck { return &check }

func TestARefusedReturnCallsAPersonAndCanBeTriedAgain(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.err = fmt.Errorf("%w: answer 403", gitops.ErrRefused)
	w.publishBroken("2.0.0")
	w.pass(2 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected")
	w.pass(2 * time.Minute)
	w.expectHeld("ReturnRefused", 0)
	if message := w.newest().Status.Message; !strings.Contains(message, "38.0%") || !strings.Contains(message, "answer 403") {
		t.Fatal(message)
	}
	calls := w.git.calls
	w.pass(10 * time.Minute)
	if w.git.calls != calls {
		t.Fatal("Git is still being called")
	}

	w.git.err = nil
	w.recheck()
	w.pass(time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Held, 2.0.0 RolledBack")
}

func TestSomeoneFasterThanTheReturn(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.numbers.errorPercent = 38
	w.publishInGit("2.0.0")
	w.git.image = imageOf("3.0.0")
	w.pass(30 * time.Second)
	w.expect("1.0.0 Passed, 2.0.0 Rejected")
	if w.git.image != imageOf("3.0.0") || w.newest().Status.Rollback.Problem != "Git already asks for another version." {
		t.Fatalf("%s %+v", w.git.image, w.newest().Status.Rollback)
	}
	w.numbers.errorPercent = 0
	w.deliver()
	w.pass(3 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected, 3.0.0 Passed")
}

func TestANewVersionWhileTheReturnWaits(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.err = errors.New("Git did not answer")
	w.publishBroken("2.0.0")
	w.publish("3.0.0")
	w.reconcile()
	w.expect("1.0.0 Passed, 2.0.0 Rejected, 3.0.0 Observing")
	if check := w.checks()[1]; check.Returning() || check.Status.Rollback.Problem != notConfirmed {
		t.Fatalf("%+v", check.Status.Rollback)
	}
	w.git.err = nil
	w.reconcile()
	if check := w.checks()[1]; check.Status.Verdict != "Rejected" || check.Status.Rollback.Problem != anotherVersionFirst {
		t.Fatalf("%+v", check.Status.Rollback)
	}
}

func TestACommitThatWasNotRecorded(t *testing.T) {
	t.Run("found in the next attempt", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		w.git.lost = true
		w.publishBroken("2.0.0")
		w.pass(time.Minute)
		w.expect("1.0.0 Passed, 2.0.0 RolledBack")
		if len(w.git.commits) != 1 || w.newest().Status.Rollback.Commit != "commit-1" {
			t.Fatalf("%d commits, %+v", len(w.git.commits), w.newest().Status.Rollback)
		}
	})
	t.Run("already in the cluster", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		w.git.lost = true
		w.numbers.errorPercent = 38
		w.publishInGit("2.0.0")
		w.reconcile()
		w.now = w.now.Add(betweenReadings)
		w.reconcile()
		w.deliver()
		w.restart()
		w.numbers.errorPercent = 0
		w.pass(3 * time.Minute)
		w.expect("1.0.0 Passed, 2.0.0 RolledBack, 1.0.0 Passed")
		if checks := w.checks(); len(w.git.commits) != 1 || checks[2].Spec.ReturnOf != checks[1].Name {
			t.Fatalf("%d commits, %+v", len(w.git.commits), checks[2].Spec)
		}
	})
}

func TestTwoControllersMakeOneCommit(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.err = errors.New("stopped")
	w.publishBroken("2.0.0")
	w.git.err = nil
	first, second := w.newest(), w.newest()
	var policy v1alpha1.ReleasePolicy
	w.must(w.client.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "api"}, &policy))
	_, err := w.releases.goBack(context.Background(), &policy, &first, w.now)
	w.must(err)
	if _, err := w.releases.goBack(context.Background(), &policy, &second, w.now); err == nil {
		t.Fatal("the second controller recorded over the first")
	}
	if len(w.git.commits) != 1 || w.newest().Status.Rollback.Commit != "commit-1" {
		t.Fatalf("%d commits", len(w.git.commits))
	}
}

func TestTheSameBadVersionPublishedAgain(t *testing.T) {
	t.Run("after the return", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		w.publishBroken("2.0.0")
		w.approve("1.0.0")
		w.publishBroken("2.0.0")
		w.expect("1.0.0 Passed, 2.0.0 RolledBack, 1.0.0 Passed, 2.0.0 RolledBack")
		if len(w.git.commits) != 2 {
			t.Fatal(len(w.git.commits))
		}
	})
	t.Run("before the cluster leaves it", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		w.publishBroken("2.0.0")
		w.git.image = imageOf("2.0.0")
		w.git.err = errors.New("stopped")
		w.pass(10 * time.Minute)
		w.expect("1.0.0 Passed, 2.0.0 RolledBack")
		w.git.err = nil
		w.pass(time.Minute)
		w.expect("1.0.0 Passed, 2.0.0 RolledBack, 2.0.0 RolledBack")
		if len(w.git.commits) != 2 {
			t.Fatal(len(w.git.commits))
		}
	})
}

func TestTheClusterIsLateToReceiveTheReturn(t *testing.T) {
	tests := map[string]func(*world){
		"the computer slept":            func(w *world) { w.now = w.now.Add(8 * time.Hour); w.reconcile() },
		"Argo CD stopped for some time": func(w *world) { w.numbers.errorPercent = 0; w.pass(20 * time.Minute) },
	}
	for name, wait := range tests {
		t.Run(name, func(t *testing.T) {
			w := newReturningWorld(t)
			w.approve("0.9.0", "1.0.0")
			w.publishBroken("2.0.0")
			wait(w)
			w.expect("0.9.0 Passed, 1.0.0 Passed, 2.0.0 RolledBack")
			w.numbers.errorPercent = 38
			w.deliver()
			w.pass(time.Minute)
			w.expectHeld("ReturnedVersionIsBad", 1)
			if w.git.image != imageOf("1.0.0") {
				t.Fatal(w.git.image)
			}
		})
	}
}

func TestCheckedAgainTheHistoryStays(t *testing.T) {
	t.Run("the returned version is still a returned version", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("0.9.0", "1.0.0")
		w.publishBroken("2.0.0")
		w.deliver()
		w.pass(time.Minute)
		w.recheck()
		w.pass(2 * time.Minute)
		w.expect("0.9.0 Passed, 1.0.0 Passed, 2.0.0 RolledBack, 1.0.0 Held, 1.0.0 Held")
		w.expectHeld("ReturnedVersionIsBad", 1)
	})
	t.Run("a failure is not forgotten", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("0.9.0", "1.0.0")
		w.publishBroken("2.0.0")
		w.deliver()
		w.pass(time.Minute)
		w.recheck()
		w.reconcile()
		w.publishBroken("3.0.0")
		if w.git.image != imageOf("0.9.0") {
			t.Fatalf("%s: %s", w.git.image, w.history())
		}
	})
	t.Run("a change of the database is not forgotten", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		w.changeDeployment(func(d *appsv1.Deployment) { d.Annotations = map[string]string{irreversibleAnnotation: "true"} })
		w.publishBroken("2.0.0")
		w.recheck()
		w.changeDeployment(func(d *appsv1.Deployment) { d.Annotations = nil })
		w.publishBroken("3.0.0")
		w.expectHeld("ChangesDatabase", 0)
	})
	t.Run("the approved version is compared at the same moment", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		end := w.now
		w.numbers.err = errors.New("stopped")
		w.publishInGit("2.0.0")
		w.pass(6 * time.Minute)
		w.numbers.err = nil
		w.recheck()
		w.pass(time.Minute)
		questions := w.numbers.questions
		if got := questions[len(questions)-1].ApprovedEnd; got.Sub(end) > time.Minute {
			t.Fatalf("the approved version ended at %s, not at %s", end, got)
		}
	})
	t.Run("only one more time", func(t *testing.T) {
		w := newReturningWorld(t)
		w.numbers.errorPercent = 38
		w.pass(time.Minute)
		w.recheck()
		w.pass(20 * time.Minute)
		w.expect("1.0.0 Held, 1.0.0 Held")
	})
}

func TestTheApprovedVersionEndsAtTheSameMomentAfterALongHistory(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.publishInGit("2.0.0")
	w.reconcile()
	end := w.newest().Spec.StartedAt.Time
	for i := range 30 {
		w.publishInGit(fmt.Sprintf("3.%d.0", i))
		w.reconcile()
	}
	w.pass(time.Minute)
	if got := w.numbers.questions[len(w.numbers.questions)-1].ApprovedEnd; !got.Equal(end) {
		t.Fatalf("got %s, want %s", got, end)
	}
}

func TestAMarkInGitHoldsTheReturnAtOnce(t *testing.T) {
	t.Run("while it is measured", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		w.git.marked = true
		w.publishBroken("2.0.0")
		w.expectHeld("ChangesDatabase", 0)
	})
	t.Run("while the return waits", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		w.git.err = errors.New("stopped")
		w.publishBroken("2.0.0")
		w.expect("1.0.0 Passed, 2.0.0 Rejected")
		w.git.marked, w.git.err = true, nil
		w.pass(time.Minute)
		w.expectHeld("ChangesDatabase", 0)
	})
}

func TestTheSameVersionPublishedAgainAfterALostAnswerIsMeasured(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.lost = true
	w.numbers.errorPercent = 38
	w.publishInGit("2.0.0")
	w.reconcile()
	w.now = w.now.Add(betweenReadings)
	w.reconcile()
	w.git.image = imageOf("2.0.0")
	w.numbers.errorPercent = 0
	w.pass(5 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 RolledBack, 2.0.0 Passed")
	if len(w.git.commits) != 1 || w.git.image != imageOf("2.0.0") || w.checks()[1].Status.Rollback.Commit != "commit-1" {
		t.Fatalf("%d commits, Git has %s", len(w.git.commits), w.git.image)
	}
}

func TestACommitIsConfirmedWhenGitReturns(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.lost = true
	w.numbers.errorPercent = 38
	w.publishInGit("2.0.0")
	w.reconcile()
	w.now = w.now.Add(betweenReadings)
	w.reconcile()
	w.git.err = errors.New("stopped")
	w.numbers.errorPercent = 0
	w.deliver()
	w.pass(time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected, 1.0.0 Observing")
	if problem := w.checks()[1].Status.Rollback.Problem; problem != notConfirmed {
		t.Fatal(problem)
	}
	w.git.err = nil
	w.pass(3 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 RolledBack, 1.0.0 Passed")
	if rollback := w.checks()[1].Status.Rollback; rollback.Commit != "commit-1" || rollback.Problem != "" {
		t.Fatalf("%+v", rollback)
	}
}

func TestTheToleranceCountsFromTheFirstRefusal(t *testing.T) {
	refused := fmt.Errorf("%w: answer 401", gitops.ErrRefused)
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.err = errors.New("stopped")
	w.publishBroken("2.0.0")
	w.pass(10 * time.Minute)
	w.git.err = refused
	w.pass(2 * time.Minute)
	w.git.err = errors.New("stopped")
	w.pass(time.Minute)
	w.git.err = refused
	w.pass(2 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected")
	w.git.err = nil
	w.pass(time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 RolledBack")
}

func TestAVersionThatGitAsksForAgainIsMeasuredAgain(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.numbers.errorPercent = 38
	w.publishInGit("2.0.0")
	w.git.image = imageOf("3.0.0")
	w.pass(10 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected")
	w.git.image = imageOf("2.0.0")
	w.pass(time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected, 2.0.0 RolledBack")
}

func TestAnApplicationThatIsCreatedAgainIsCheckedAgain(t *testing.T) {
	recreate := func(w *world, version string) {
		w.must(w.client.Delete(context.Background(), deployment(version)))
		w.reconcile()
		w.must(w.client.Create(context.Background(), deployment(version)))
		w.pass(time.Minute)
	}
	t.Run("a bad version goes back", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("1.0.0")
		w.numbers.errorPercent = 38
		w.publishInGit("2.0.0")
		w.reconcile()
		recreate(w, "2.0.0")
		w.expect("1.0.0 Passed, 2.0.0 Superseded, 2.0.0 RolledBack")
	})
	t.Run("a returned version does not go back again", func(t *testing.T) {
		w := newReturningWorld(t)
		w.approve("0.9.0", "1.0.0")
		w.publishBroken("2.0.0")
		w.deliver()
		w.reconcile()
		recreate(w, "1.0.0")
		w.expectHeld("ReturnedVersionIsBad", 1)
	})
}

func TestTheReturnTurnedOffInTheMiddle(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.git.err = errors.New("stopped")
	w.publishBroken("2.0.0")
	w.git.err = nil
	w.changePolicy(func(policy *v1alpha1.ReleasePolicy) { policy.Spec.Rollback = nil })
	w.pass(5 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected")
	if len(w.git.commits) != 0 || ptr(w.newest()).Returning() {
		t.Fatal("the return continued")
	}
}

func TestTheReturnTurnedOffBeforeItsCommitWasConfirmed(t *testing.T) {
	for name, delivered := range map[string]bool{"the cluster already returned": true, "the cluster is late": false} {
		t.Run(name, func(t *testing.T) {
			w := newReturningWorld(t)
			w.approve("1.0.0")
			w.git.lost = true
			w.numbers.errorPercent = 38
			w.publishInGit("2.0.0")
			w.reconcile()
			w.now = w.now.Add(betweenReadings)
			w.reconcile()
			w.changePolicy(func(policy *v1alpha1.ReleasePolicy) { policy.Spec.Rollback = nil })
			if delivered {
				w.deliver()
			}
			w.pass(time.Minute)
			if rollback := w.checks()[1].Status.Rollback; rollback.Problem != turnedOff || rollback.FinishedAt == nil || len(w.git.commits) != 1 {
				t.Fatalf("%+v", rollback)
			}
		})
	}
}

type failsToCreate struct {
	client.Client
	failures int
}

func (c *failsToCreate) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	if c.failures > 0 {
		c.failures--
		return errors.New("the controller died")
	}
	return c.Client.Create(ctx, object, options...)
}

func TestAVersionThatReturnsAfterTheNextCheckWasNotCreatedIsChecked(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.numbers.errorPercent = 38
	w.publishInGit("2.0.0")
	w.reconcile()
	w.releases.Client = &failsToCreate{Client: w.client, failures: 1}
	w.publishInGit("3.0.0")
	if _, err := w.releases.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: "api"}}); err == nil {
		t.Fatal("the check was created")
	}
	w.expect("1.0.0 Passed, 2.0.0 Superseded")
	w.publishInGit("2.0.0")
	w.pass(time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Superseded, 2.0.0 RolledBack")
}

func TestTheDestinationSurvivesALongHistory(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("0.9.0", "1.0.0")
	w.publishBroken("2.0.0")
	w.deliver()
	w.pass(time.Minute)
	w.expectHeld("ReturnedVersionIsBad", 1)
	w.numbers.errorPercent = 0
	for i := range 30 {
		w.publishInGit(fmt.Sprintf("3.%d.0", i))
		w.reconcile()
	}
	w.publishBroken("4.0.0")
	if w.git.image != imageOf("0.9.0") {
		t.Fatalf("%s: %s", w.git.image, w.history())
	}
}

func TestAChangeOfTheDatabaseIsNeverForgotten(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.changeDeployment(func(d *appsv1.Deployment) { d.Annotations = map[string]string{irreversibleAnnotation: "true"} })
	w.publishInGit("2.0.0")
	w.reconcile()
	w.changeDeployment(func(d *appsv1.Deployment) { d.Annotations = nil })
	for i := range 30 {
		w.publishInGit(fmt.Sprintf("3.%d.0", i))
		w.reconcile()
	}
	w.publishBroken("4.0.0")
	w.expectHeld("ChangesDatabase", 0)
}

func TestTheDestinationReachesPrometheus(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.publishBroken("2.0.0")
	metrics := make(chan prometheus.Metric, 10)
	(&Metrics{Reader: w.client, Namespaces: []string{namespace}}).Collect(metrics)
	close(metrics)
	destinations := map[string]string{}
	for metric := range metrics {
		var written dto.Metric
		w.must(metric.Write(&written))
		labels := map[string]string{}
		for _, label := range written.Label {
			labels[label.GetName()] = label.GetValue()
		}
		destinations[labels["version"]+" "+labels["verdict"]] = labels["returned_to"]
	}
	if len(destinations) != 2 || destinations["1.0.0 Passed"] != "" || destinations["2.0.0 RolledBack"] != "1.0.0" {
		t.Fatal(destinations)
	}
}

func TestStoppedEvidenceOrDatabaseNeverReturns(t *testing.T) {
	w := newReturningWorld(t)
	w.approve("1.0.0")
	w.numbers.err = errors.New("connection refused")
	w.publishInGit("2.0.0")
	w.pass(6 * time.Minute)
	w.expectHeld("NoEvidence", 0)
}
