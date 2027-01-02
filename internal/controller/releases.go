package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/KlebersonDuarte/Sternway/api/v1alpha1"
	"github.com/KlebersonDuarte/Sternway/internal/evidence"
	"github.com/KlebersonDuarte/Sternway/internal/gitops"
	"github.com/KlebersonDuarte/Sternway/internal/verdict"
)

const (
	betweenReadings = 15 * time.Second
	betweenVisits   = time.Minute
	checksKept      = 20
	policyLabel     = "sternway.internal/policy"
	versionLabel    = "app.kubernetes.io/version"
	digestLabel     = "sternway/digest"

	irreversibleAnnotation = "sternway.internal/irreversible"
	recheckAnnotation      = "sternway.internal/recheck"
)

type EvidenceReader interface {
	Read(ctx context.Context, question evidence.Question) (*verdict.Evidence, error)
}

type Repository interface {
	Return(ctx context.Context, change gitops.Return) (string, error)
	Find(ctx context.Context, file, check string) (string, error)
	Image(ctx context.Context, file string) (string, error)
}

type Releases struct {
	client.Client
	Evidence EvidenceReader
	Git      Repository
	Now      func() time.Time
}

func (r *Releases) SetupWithManager(manager ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(manager).
		Named("releases").
		For(&v1alpha1.ReleasePolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.policiesOf), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

func (r *Releases) policiesOf(ctx context.Context, deployment client.Object) []reconcile.Request {
	var policies v1alpha1.ReleasePolicyList
	if err := r.List(ctx, &policies, client.InNamespace(deployment.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "the policies were not read")
		return nil
	}
	var requests []reconcile.Request
	for _, policy := range policies.Items {
		if policy.Spec.Deployment == deployment.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&policy)})
		}
	}
	return requests
}

func (r *Releases) Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
	var policy v1alpha1.ReleasePolicy
	if err := r.Get(ctx, request.NamespacedName, &policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	checks, err := r.checksOf(ctx, &policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	now := r.Now().Truncate(time.Second)

	var deployment appsv1.Deployment
	err = r.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: policy.Spec.Deployment}, &deployment)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, r.supersede(ctx, last(checks), verdict.ApplicationRemoved, "The application was removed.", now)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(deployment.Spec.Template.Spec.Containers) == 0 {
		return ctrl.Result{}, errors.New("the deployment has no container")
	}

	image := deployment.Spec.Template.Spec.Containers[0].Image
	if err := r.confirmReturns(ctx, &policy, checks, now); err != nil {
		return ctrl.Result{}, err
	}
	current := last(checks)
	if current == nil || current.Spec.Image != image || r.mustCheckAgain(ctx, &policy, current) {
		if err := r.stopReturning(ctx, &policy, current, now); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.supersede(ctx, current, verdict.NewerVersion, "A newer version arrived first.", now); err != nil {
			return ctrl.Result{}, err
		}
		current, err = r.open(ctx, &policy, &deployment, current, now)
		if err != nil {
			return ctrl.Result{}, err
		}
		checks = append(checks, *current)
		if err := r.forgetOld(ctx, checks); err != nil {
			return ctrl.Result{}, err
		}
	}
	if current.Returning() {
		return r.goBack(ctx, &policy, current, now)
	}
	if !current.Open() {
		return ctrl.Result{RequeueAfter: betweenVisits}, nil
	}
	return r.observe(ctx, &policy, &deployment, checks, now)
}

func (r *Releases) checksOf(ctx context.Context, policy *v1alpha1.ReleasePolicy) ([]v1alpha1.ReleaseCheck, error) {
	var list v1alpha1.ReleaseCheckList
	if err := r.List(ctx, &list, client.InNamespace(policy.Namespace), client.MatchingLabels{policyLabel: policy.Name}); err != nil {
		return nil, err
	}
	sort.Slice(list.Items, func(i, j int) bool {
		return list.Items[i].Spec.StartedAt.Before(&list.Items[j].Spec.StartedAt)
	})
	return list.Items, nil
}

func last(checks []v1alpha1.ReleaseCheck) *v1alpha1.ReleaseCheck {
	if len(checks) == 0 {
		return nil
	}
	return &checks[len(checks)-1]
}

func (r *Releases) supersede(ctx context.Context, check *v1alpha1.ReleaseCheck, reason verdict.Reason, message string, now time.Time) error {
	if check == nil || !check.Open() {
		return nil
	}
	return r.record(ctx, check, verdict.Decision{Verdict: verdict.Superseded, Reason: reason, Message: message}, now)
}

func (r *Releases) open(ctx context.Context, policy *v1alpha1.ReleasePolicy, deployment *appsv1.Deployment, previous *v1alpha1.ReleaseCheck, now time.Time) (*v1alpha1.ReleaseCheck, error) {
	startedAt := now
	if previous != nil && !startedAt.After(previous.Spec.StartedAt.Time) {
		startedAt = previous.Spec.StartedAt.Add(time.Second)
	}
	labels := deployment.Spec.Template.Labels
	image := deployment.Spec.Template.Spec.Containers[0].Image
	irreversible := deployment.Annotations[irreversibleAnnotation] == "true"
	origin := returnOf(previous, image)
	if previous != nil && previous.Spec.Image == image {
		irreversible = irreversible || previous.Spec.Irreversible
		origin = previous.Spec.ReturnOf
	}
	controlled := true
	check := &v1alpha1.ReleaseCheck{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: policy.Namespace,
			Name:      fmt.Sprintf("%s-%s", policy.Name, startedAt.UTC().Format("20060102-150405")),
			Labels:    map[string]string{policyLabel: policy.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(), Kind: "ReleasePolicy", Name: policy.Name, UID: policy.UID, Controller: &controlled,
			}},
		},
		Spec: v1alpha1.ReleaseCheckSpec{
			Policy:     policy.Name,
			Deployment: deployment.Name,
			Image:      image,
			Version:    labels[versionLabel],
			Digest:     labels[digestLabel],
			StartedAt:  metav1.NewTime(startedAt),

			Irreversible: irreversible,
			ReturnOf:     origin,
		},
	}
	if err := r.Create(ctx, check); err != nil {
		return nil, err
	}
	log.FromContext(ctx).Info("new version", "check", check.Name, "version", check.Spec.Version, "digest", check.Spec.Digest)
	return check, nil
}

func (r *Releases) forgetOld(ctx context.Context, checks []v1alpha1.ReleaseCheck) error {
	approved, returnsTo := lastApproved(checks), destination(checks)
	kept := []int{approved, returnsTo, failureAfter(checks, approved)}
	if approved >= 0 {
		kept = append(kept, approved+1)
	}
	for i := range len(checks) - checksKept {
		changedDatabase := checks[i].Spec.Irreversible && i > returnsTo
		if changedDatabase || slices.Contains(kept, i) {
			continue
		}
		if err := r.Delete(ctx, &checks[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func lastApproved(checks []v1alpha1.ReleaseCheck) int {
	for i := len(checks) - 1; i >= 0; i-- {
		if checks[i].Status.Verdict == v1alpha1.Verdict(verdict.Passed) {
			return i
		}
	}
	return -1
}

func (r *Releases) observe(ctx context.Context, policy *v1alpha1.ReleasePolicy, deployment *appsv1.Deployment, checks []v1alpha1.ReleaseCheck, now time.Time) (ctrl.Result, error) {
	check := last(checks)
	state := stateOf(check, now)
	if elapsed := now.Sub(state.LastReading); !state.LastReading.IsZero() && elapsed >= 0 && elapsed < betweenReadings {
		return ctrl.Result{RequeueAfter: betweenReadings - elapsed}, nil
	}

	reading := verdict.Reading{At: now}
	var err error
	if reading.Copies, err = r.copies(ctx, deployment); err != nil {
		return ctrl.Result{}, err
	}
	if reading.Dependency, err = r.dependencies(ctx, policy); err != nil {
		return ctrl.Result{}, err
	}
	if reading.Evidence, err = r.Evidence.Read(ctx, question(policy, checks, state, now)); err != nil {
		log.FromContext(ctx).Info("no evidence in this reading", "check", check.Name, "reason", err.Error())
	}

	state, decision := verdict.Decide(state, reading, limitsOf(policy))
	check.Status.Progress = progressOf(state)
	if reading.Evidence != nil {
		check.Status.Evidence = evidenceOf(*reading.Evidence)
	}
	decision, check.Status.Rollback = decideReturn(policy, checks, decision, now)
	if err := r.record(ctx, check, decision, now); err != nil {
		return ctrl.Result{}, err
	}
	if check.Returning() {
		return r.goBack(ctx, policy, check, now)
	}
	return ctrl.Result{RequeueAfter: betweenReadings}, nil
}

func (r *Releases) record(ctx context.Context, check *v1alpha1.ReleaseCheck, decision verdict.Decision, now time.Time) error {
	check.Status.Verdict = v1alpha1.Verdict(decision.Verdict)
	check.Status.Reason = string(decision.Reason)
	check.Status.Message = decision.Message
	if decision.Verdict != verdict.Observing && check.Open() {
		finished := metav1.NewTime(now)
		check.Status.FinishedAt = &finished
	}
	if err := r.Status().Update(ctx, check); err != nil {
		return err
	}
	if !check.Open() {
		log.FromContext(ctx).Info("verdict", "check", check.Name, "version", check.Spec.Version,
			"verdict", decision.Verdict, "reason", decision.Reason, "message", decision.Message)
	}
	return nil
}

func question(policy *v1alpha1.ReleasePolicy, checks []v1alpha1.ReleaseCheck, state verdict.State, now time.Time) evidence.Question {
	names := policy.Spec.Measurements
	sinceStart, sinceLast := state.Windows(now)
	sinceWarm := state.SinceWarm(now, limitsOf(policy).WarmUp)
	question := evidence.Question{
		Names:      evidence.Names{Requests: names.Requests, StatusLabel: names.StatusLabel, Duration: names.Duration},
		Version:    versionOf(last(checks)),
		SinceStart: sinceStart,
		SinceLast:  sinceLast,
		SinceWarm:  sinceWarm,
		SinceBad:   state.SinceBad(now),
		Enough:     limitsOf(policy).MinimumRequests,
	}
	if approved := lastApproved(checks); approved >= 0 {
		version := versionOf(&checks[approved])
		question.Approved = &version
		question.ApprovedEnd = checks[approved+1].Spec.StartedAt.Time
	}
	return question
}

func versionOf(check *v1alpha1.ReleaseCheck) evidence.Version {
	return evidence.Version{Application: check.Spec.Deployment, Version: check.Spec.Version, Digest: check.Spec.Digest}
}

func limitsOf(policy *v1alpha1.ReleasePolicy) verdict.Limits {
	limits := policy.Spec.Limits
	return verdict.Limits{
		ErrorPercent:    float64(limits.ErrorPercent),
		Slow:            time.Duration(limits.SlowMilliseconds) * time.Millisecond,
		MinimumRequests: float64(limits.MinimumRequests),
		ObserveFor:      time.Duration(limits.ObserveSeconds) * time.Second,
		ReadyWithin:     time.Duration(limits.ReadySeconds) * time.Second,
		EvidenceWithin:  time.Duration(limits.EvidenceSeconds) * time.Second,
		WarmUp:          time.Duration(limits.WarmUpSeconds) * time.Second,
	}
}

func (r *Releases) dependencies(ctx context.Context, policy *v1alpha1.ReleasePolicy) (verdict.Dependency, error) {
	all := verdict.Dependency{Available: true}
	for _, name := range policy.Spec.DependsOn {
		var owner appsv1.StatefulSet
		err := r.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: name}, &owner)
		if apierrors.IsNotFound(err) {
			return verdict.Dependency{}, nil
		}
		if err != nil {
			return verdict.Dependency{}, err
		}
		pods, err := r.pods(ctx, policy.Namespace, owner.Spec.Selector)
		if err != nil {
			return verdict.Dependency{}, err
		}
		since, available := readySince(pods)
		if !available {
			return verdict.Dependency{}, nil
		}
		if since.After(all.Since) {
			all.Since = since
		}
	}
	return all, nil
}

func (r *Releases) pods(ctx context.Context, namespace string, selector *metav1.LabelSelector) ([]corev1.Pod, error) {
	chosen, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil, err
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: chosen}); err != nil {
		return nil, err
	}
	return pods.Items, nil
}
