package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/KlebersonDuarte/Sternway/api/v1alpha1"
	"github.com/KlebersonDuarte/Sternway/internal/gitops"
	"github.com/KlebersonDuarte/Sternway/internal/verdict"
)

const (
	refusedWithin   = 3 * time.Minute
	shortestRetry   = 5 * time.Second
	longestRetry    = time.Minute
	returnedVerdict = v1alpha1.Verdict(verdict.RolledBack)

	anotherVersionFirst = "Another version arrived first."
	turnedOff           = "The automatic return was turned off before its commit was confirmed."
	notConfirmed        = "Git did not answer, so the commit of the return was not confirmed."
)

func decideReturn(policy *v1alpha1.ReleasePolicy, checks []v1alpha1.ReleaseCheck, decision verdict.Decision, now time.Time) (verdict.Decision, *v1alpha1.Rollback) {
	if decision.Verdict != verdict.Rejected || policy.Spec.Rollback == nil {
		return decision, nil
	}
	held := func(reason verdict.Reason, why string) (verdict.Decision, *v1alpha1.Rollback) {
		return verdict.Decision{Verdict: verdict.Held, Reason: reason, Message: decision.Message + " " + why}, nil
	}
	if last(checks).Spec.ReturnOf != "" {
		return held(verdict.ReturnedVersionIsBad, "It came from a return, and one return never undoes another.")
	}
	target := destination(checks)
	if target < 0 {
		return held(verdict.NothingToReturnTo, "There is no approved version to return to.")
	}
	for _, later := range checks[target+1:] {
		if later.Spec.Irreversible {
			return held(verdict.ChangesDatabase, fmt.Sprintf("Version %s changed the database, and %s may not understand it.", later.Spec.Version, checks[target].Spec.Version))
		}
	}
	return decision, &v1alpha1.Rollback{Version: checks[target].Spec.Version, Image: checks[target].Spec.Image, Since: metav1.NewTime(now)}
}

// destination is the last approved version that did not fail later. The one being checked is never its own destination.
func destination(checks []v1alpha1.ReleaseCheck) int {
	if len(checks) == 0 {
		return -1
	}
	failed := []string{last(checks).Spec.Image}
	for i := len(checks) - 1; i >= 0; i-- {
		check := &checks[i]
		if slices.Contains(failed, check.Spec.Image) {
			continue
		}
		switch {
		case check.Status.Verdict == v1alpha1.Verdict(verdict.Passed):
			return i
		case wasBad(check):
			failed = append(failed, check.Spec.Image)
		}
	}
	return -1
}

// failureAfter keeps an approved version that failed later from looking like a good destination when the history is shortened.
func failureAfter(checks []v1alpha1.ReleaseCheck, approved int) int {
	for i := len(checks) - 1; i > approved && approved >= 0; i-- {
		if checks[i].Spec.Image == checks[approved].Spec.Image && wasBad(&checks[i]) {
			return i
		}
	}
	return -1
}

func wasBad(check *v1alpha1.ReleaseCheck) bool {
	switch check.Status.Verdict {
	case v1alpha1.Verdict(verdict.Rejected), returnedVerdict:
		return true
	case v1alpha1.Verdict(verdict.Held):
		return slices.Contains([]verdict.Reason{verdict.ReturnedVersionIsBad, verdict.NothingToReturnTo, verdict.ChangesDatabase, verdict.ReturnRefused}, verdict.Reason(check.Status.Reason))
	}
	return false
}

func returnOf(previous *v1alpha1.ReleaseCheck, image string) string {
	if previous == nil || previous.Status.Rollback == nil || previous.Status.Rollback.Image != image {
		return ""
	}
	return previous.Name
}

// mustCheckAgain decides about a version that continues in the cluster after the end of its check.
// A superseded one is only there when the application returned or when the next check was never created.
func (r *Releases) mustCheckAgain(ctx context.Context, policy *v1alpha1.ReleasePolicy, check *v1alpha1.ReleaseCheck) bool {
	status := check.Status
	switch {
	case check.Open() || check.Returning():
		return false
	case status.Verdict == v1alpha1.Verdict(verdict.Held):
		return check.Annotations[recheckAnnotation] != ""
	case status.Verdict == v1alpha1.Verdict(verdict.Superseded):
		return true
	}
	return status.Rollback != nil && r.gitAsksFor(ctx, policy, check)
}

// gitAsksFor separates a version that someone published again from a cluster that is late to receive the return.
func (r *Releases) gitAsksFor(ctx context.Context, policy *v1alpha1.ReleasePolicy, check *v1alpha1.ReleaseCheck) bool {
	if policy.Spec.Rollback == nil {
		return false
	}
	image, err := r.Git.Image(ctx, policy.Spec.Rollback.File)
	if err != nil {
		log.FromContext(ctx).Info("the version in Git was not read", "check", check.Name, "reason", err.Error())
		return false
	}
	return image == check.Spec.Image
}

func (r *Releases) goBack(ctx context.Context, policy *v1alpha1.ReleasePolicy, check *v1alpha1.ReleaseCheck, now time.Time) (ctrl.Result, error) {
	rollback := check.Status.Rollback
	if policy.Spec.Rollback == nil {
		return ctrl.Result{RequeueAfter: betweenVisits}, r.finishReturn(ctx, check, "", turnedOff, now)
	}
	commit, err := r.Git.Return(ctx, gitops.Return{
		File:        policy.Spec.Rollback.File,
		From:        check.Spec.Image,
		To:          rollback.Image,
		Title:       fmt.Sprintf("revert: return %s to %s", check.Spec.Deployment, rollback.Version),
		Explanation: fmt.Sprintf("Version %s was rejected. %s", check.Spec.Version, check.Status.Message),
		Check:       identifierOf(check),
	})
	waited := now.Sub(rollback.Since.Time)
	refusedBefore := rollback.RefusedSince
	if !errors.Is(err, gitops.ErrRefused) {
		rollback.RefusedSince = nil
	} else if refusedBefore == nil {
		rollback.RefusedSince = optionalTime(now)
	}
	switch {
	case err == nil:
		return ctrl.Result{RequeueAfter: betweenVisits}, r.finishReturn(ctx, check, commit, "", now)
	case errors.Is(err, gitops.ErrOtherVersion):
		return ctrl.Result{RequeueAfter: betweenVisits}, r.finishReturn(ctx, check, "", "Git already asks for another version.", now)
	case errors.Is(err, gitops.ErrIrreversible):
		return ctrl.Result{RequeueAfter: betweenVisits}, r.holdReturn(ctx, check, verdict.ChangesDatabase, err, now)
	case errors.Is(err, gitops.ErrRefused) && now.Sub(rollback.RefusedSince.Time) >= refusedWithin:
		return ctrl.Result{RequeueAfter: betweenVisits}, r.holdReturn(ctx, check, verdict.ReturnRefused, err, now)
	}
	log.FromContext(ctx).Info("the return will be tried again", "check", check.Name, "reason", err.Error())
	if rollback.Problem != err.Error() || !rollback.RefusedSince.Equal(refusedBefore) {
		rollback.Problem = err.Error()
		if err := r.Status().Update(ctx, check); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: min(max(waited, shortestRetry), longestRetry)}, nil
}

func (r *Releases) holdReturn(ctx context.Context, check *v1alpha1.ReleaseCheck, reason verdict.Reason, cause error, now time.Time) error {
	check.Status.Rollback.FinishedAt = optionalTime(now)
	check.Status.Rollback.Problem = cause.Error()
	return r.record(ctx, check, verdict.Decision{
		Verdict: verdict.Held, Reason: reason, Message: fmt.Sprintf("%s The return was not made: %s.", check.Status.Message, cause),
	}, now)
}

// stopReturning runs when the cluster already has another version, which may be the result of a commit that was not recorded.
func (r *Releases) stopReturning(ctx context.Context, policy *v1alpha1.ReleasePolicy, check *v1alpha1.ReleaseCheck, now time.Time) error {
	if check == nil || !check.Returning() {
		return nil
	}
	commit, problem := r.searchReturn(ctx, policy, check)
	return r.finishReturn(ctx, check, commit, problem, now)
}

func (r *Releases) searchReturn(ctx context.Context, policy *v1alpha1.ReleasePolicy, check *v1alpha1.ReleaseCheck) (commit, problem string) {
	if policy.Spec.Rollback == nil {
		return "", turnedOff
	}
	commit, err := r.Git.Find(ctx, policy.Spec.Rollback.File, identifierOf(check))
	if err != nil {
		log.FromContext(ctx).Info("the commit of the return was not searched", "check", check.Name, "reason", err.Error())
		return "", notConfirmed
	}
	return commit, anotherVersionFirst
}

// confirmReturns searches again for the commits that could not be searched when the next version arrived.
func (r *Releases) confirmReturns(ctx context.Context, policy *v1alpha1.ReleasePolicy, checks []v1alpha1.ReleaseCheck, now time.Time) error {
	for i := range checks {
		check := &checks[i]
		if check.Status.Rollback == nil || check.Status.Rollback.Problem != notConfirmed {
			continue
		}
		commit, problem := r.searchReturn(ctx, policy, check)
		if problem == notConfirmed {
			return nil
		}
		if err := r.finishReturn(ctx, check, commit, problem, now); err != nil {
			return err
		}
	}
	return nil
}

func (r *Releases) finishReturn(ctx context.Context, check *v1alpha1.ReleaseCheck, commit, problem string, now time.Time) error {
	rollback := check.Status.Rollback
	rollback.FinishedAt = optionalTime(now)
	rollback.Commit, rollback.Problem = commit, problem
	decision := verdict.Decision{Verdict: verdict.Rejected, Reason: verdict.Reason(check.Status.Reason), Message: check.Status.Message}
	if commit != "" {
		decision.Verdict, rollback.Problem = verdict.RolledBack, ""
	}
	return r.record(ctx, check, decision, now)
}

func identifierOf(check *v1alpha1.ReleaseCheck) string { return check.Namespace + "/" + check.Name }
