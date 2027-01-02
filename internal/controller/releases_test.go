package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/KlebersonDuarte/Sternway/api/v1alpha1"
	"github.com/KlebersonDuarte/Sternway/internal/evidence"
	"github.com/KlebersonDuarte/Sternway/internal/verdict"
)

const namespace = "shop"

var noon = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

type numbers struct {
	errorPercent float64
	err          error
	questions    []evidence.Question
}

func (n *numbers) Read(_ context.Context, question evidence.Question) (*verdict.Evidence, error) {
	n.questions = append(n.questions, question)
	if n.err != nil {
		return nil, n.err
	}
	return &verdict.Evidence{Requests: 500, Now: verdict.Measurement{ErrorPercent: n.errorPercent, Time95: 40 * time.Millisecond}}, nil
}

type world struct {
	*testing.T
	client   client.Client
	numbers  *numbers
	git      *falseGit
	now      time.Time
	releases *Releases
}

func newWorld(t *testing.T) *world {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	policy := &v1alpha1.ReleasePolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "api", UID: "policy"},
		Spec: v1alpha1.ReleasePolicySpec{
			Deployment: "api",
			DependsOn:  []string{"database"},
			Limits: v1alpha1.Limits{ErrorPercent: 5, SlowMilliseconds: 500, MinimumRequests: 50,
				ObserveSeconds: 120, ReadySeconds: 180, EvidenceSeconds: 300, WarmUpSeconds: 30},
		},
	}
	database := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "database"},
		Spec:       appsv1.StatefulSetSpec{Selector: selector("database")},
	}
	w := &world{T: t, numbers: &numbers{}, now: noon}
	w.client = fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.ReleaseCheck{}, &appsv1.Deployment{}).
		WithObjects(policy, database, pod("database-0", "database", "postgres", noon.Add(-time.Hour)), deployment("1.0.0")).Build()
	w.restart()
	return w
}

func (w *world) restart() {
	w.releases = &Releases{Client: w.client, Evidence: w.numbers, Git: w.git, Now: func() time.Time { return w.now }}
}

func selector(name string) *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}
}

func pod(name, app, image string, readySince time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{"app": app}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: image}}},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(readySince)}}},
	}
}

func imageOf(version string) string { return "registry/api:" + version + "@sha256:" + version }

func deployment(version string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "api"},
		Spec: appsv1.DeploymentSpec{
			Selector: selector("api"),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api", versionLabel: version, digestLabel: "d" + version}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: imageOf(version)}}},
			},
		},
		Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
	}
}

func (w *world) must(err error) {
	w.Helper()
	if err != nil {
		w.Fatal(err)
	}
}

func (w *world) changeDeployment(change func(*appsv1.Deployment)) {
	w.Helper()
	var current appsv1.Deployment
	w.must(w.client.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: "api"}, &current))
	change(&current)
	w.must(w.client.Update(context.Background(), &current))
}

func (w *world) publish(version string) {
	w.Helper()
	w.changeDeployment(func(d *appsv1.Deployment) { d.Spec.Template = deployment(version).Spec.Template })
}

func (w *world) reconcile() ctrl.Result {
	w.Helper()
	result, err := w.releases.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "api"}})
	w.must(err)
	return result
}

func (w *world) pass(duration time.Duration) {
	w.Helper()
	for end := w.now.Add(duration); w.now.Before(end); {
		w.now = w.now.Add(betweenReadings)
		w.reconcile()
	}
}

func (w *world) checks() []v1alpha1.ReleaseCheck {
	w.Helper()
	checks, err := w.releases.checksOf(context.Background(), &v1alpha1.ReleasePolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "api"}})
	w.must(err)
	return checks
}

func (w *world) history() string {
	w.Helper()
	var history []string
	for _, check := range w.checks() {
		history = append(history, check.Spec.Version+" "+string(check.Status.Verdict))
	}
	return strings.Join(history, ", ")
}

func (w *world) expect(history string) {
	w.Helper()
	if got := w.history(); got != history {
		w.Fatalf("got %q, want %q", got, history)
	}
}

func TestEachVersionReceivesItsVerdict(t *testing.T) {
	w := newWorld(t)
	w.reconcile()
	w.expect("1.0.0 Observing")
	w.pass(2 * time.Minute)
	w.expect("1.0.0 Passed")

	w.numbers.errorPercent = 38
	w.publish("2.0.0")
	w.pass(30 * time.Second)
	w.expect("1.0.0 Passed, 2.0.0 Rejected")

	check := w.checks()[1]
	if check.Status.Reason != "TooManyErrors" || check.Status.Evidence.ErrorPercent != "38.0%" || check.Status.Evidence.Requests != 500 || check.Status.FinishedAt == nil {
		t.Fatalf("the verdict does not have its numbers: %+v", check.Status)
	}
	if check.Spec.Image != imageOf("2.0.0") || check.Spec.Digest != "d2.0.0" || check.OwnerReferences[0].Name != "api" {
		t.Fatalf("the check does not say what it checked: %+v", check)
	}
}

func TestADecidedVersionIsNotReadAgain(t *testing.T) {
	w := newWorld(t)
	w.pass(3 * time.Minute)
	readings := len(w.numbers.questions)
	w.numbers.errorPercent = 100
	if result := w.reconcile(); result.RequeueAfter != betweenVisits {
		t.Fatalf("got %s", result.RequeueAfter)
	}
	w.pass(10 * time.Minute)
	w.expect("1.0.0 Passed")
	if len(w.numbers.questions) != readings {
		t.Fatal("a decided version continued to be read")
	}
}

func TestOnlyAnotherImageOpensACheck(t *testing.T) {
	w := newWorld(t)
	w.pass(3 * time.Minute)
	w.changeDeployment(func(d *appsv1.Deployment) {
		replicas := int32(4)
		d.Spec.Replicas = &replicas
		d.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "COLOR", Value: "blue"}}
	})
	w.pass(time.Minute)
	w.expect("1.0.0 Passed")

	w.changeDeployment(func(d *appsv1.Deployment) {
		d.Spec.Replicas = nil
		d.Spec.Template.Spec.Containers[0].Image = "registry/api:1.0.0@sha256:other"
	})
	w.pass(3 * time.Minute)
	w.expect("1.0.0 Passed, 1.0.0 Passed")
}

func TestTheSameVersionPublishedAgainIsCheckedAgain(t *testing.T) {
	w := newWorld(t)
	w.pass(3 * time.Minute)
	w.publish("2.0.0")
	w.pass(3 * time.Minute)
	w.publish("1.0.0")
	w.pass(3 * time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Passed, 1.0.0 Passed")
}

func TestANewerVersionEndsTheOlderCheck(t *testing.T) {
	w := newWorld(t)
	w.pass(30 * time.Second)
	w.publish("2.0.0")
	w.reconcile()
	w.publish("3.0.0")
	w.reconcile()
	w.reconcile()
	w.expect("1.0.0 Superseded, 2.0.0 Superseded, 3.0.0 Observing")
}

func TestVersionsThatArriveWhenTheClockGoesBackStayInOrder(t *testing.T) {
	w := newWorld(t)
	w.pass(3 * time.Minute)
	w.now = w.now.Add(-time.Hour)
	w.publish("2.0.0")
	w.reconcile()
	w.expect("1.0.0 Passed, 2.0.0 Observing")
	w.pass(150 * time.Second)
	w.expect("1.0.0 Passed, 2.0.0 Passed")
}

func TestReadingsKeepTheirDistance(t *testing.T) {
	w := newWorld(t)
	w.numbers.errorPercent = 90
	w.reconcile()
	w.now = w.now.Add(4 * time.Second)
	if result := w.reconcile(); result.RequeueAfter != 11*time.Second || len(w.numbers.questions) != 1 {
		t.Fatalf("got %s and %d readings", result.RequeueAfter, len(w.numbers.questions))
	}
	w.expect("1.0.0 Observing")
}

func TestARestartContinuesFromTheRecordedTime(t *testing.T) {
	w := newWorld(t)
	w.pass(75 * time.Second)
	start := w.checks()[0].Status.Progress.WindowStart
	w.restart()
	w.pass(60 * time.Second)
	w.expect("1.0.0 Passed")
	check := w.checks()[0]
	if !check.Status.Progress.WindowStart.Equal(&start) || check.Status.FinishedAt.Sub(check.Spec.StartedAt.Time) != 2*time.Minute {
		t.Fatalf("the time started again: %+v", check.Status)
	}
}

func TestEveryPartOfTheStateSurvivesARestart(t *testing.T) {
	var state verdict.State
	fields := reflect.ValueOf(&state).Elem()
	for i := range fields.NumField() {
		switch field := fields.Field(i); field.Interface().(type) {
		case time.Time:
			field.Set(reflect.ValueOf(noon.Add(time.Duration(i) * time.Minute)))
		case int:
			field.SetInt(int64(i + 1))
		case bool:
			field.SetBool(true)
		default:
			t.Fatalf("%s has a type that this test does not know", fields.Type().Field(i).Name)
		}
	}
	check := &v1alpha1.ReleaseCheck{Status: v1alpha1.ReleaseCheckStatus{Progress: progressOf(state)}}
	if restored := stateOf(check, noon); restored != state {
		t.Fatalf("got %+v, want %+v", restored, state)
	}
}

func TestACheckWithoutStatusContinues(t *testing.T) {
	w := newWorld(t)
	w.reconcile()
	check := w.checks()[0]
	check.Status = v1alpha1.ReleaseCheckStatus{}
	w.must(w.client.Status().Update(context.Background(), &check))
	w.now = w.now.Add(5 * time.Hour)
	w.reconcile()
	if question := w.numbers.questions[1]; question.SinceStart > time.Minute {
		t.Fatalf("the window has %s from before the controller returned", question.SinceStart)
	}
	w.pass(2 * time.Minute)
	w.expect("1.0.0 Passed")
}

func TestAfterHoursOffOnlyTheCurrentVersionIsChecked(t *testing.T) {
	w := newWorld(t)
	w.pass(45 * time.Second)
	w.publish("2.0.0")
	w.publish("3.0.0")
	w.now = w.now.Add(9 * time.Hour)
	w.reconcile()
	w.expect("1.0.0 Superseded, 3.0.0 Observing")
}

func TestTheComparisonIsWithTheLastApprovedVersion(t *testing.T) {
	w := newWorld(t)
	w.pass(3 * time.Minute)
	w.numbers.errorPercent = 50
	w.publish("2.0.0")
	w.pass(time.Minute)
	w.publish("3.0.0")
	w.pass(time.Minute)
	w.expect("1.0.0 Passed, 2.0.0 Rejected, 3.0.0 Rejected")
	question := w.numbers.questions[len(w.numbers.questions)-1]
	if question.Version.Version != "3.0.0" || question.Approved.Version != "1.0.0" || !question.ApprovedEnd.Equal(w.checks()[1].Spec.StartedAt.Time) {
		t.Fatalf("%+v %+v", question, question.Approved)
	}
}

func TestTheLastBadReadingReachesPrometheus(t *testing.T) {
	w := newWorld(t)
	w.numbers.errorPercent = 38
	w.reconcile()
	w.now = w.now.Add(betweenReadings)
	w.restart()
	w.reconcile()
	if questions := w.numbers.questions; questions[0].SinceBad != 0 || questions[1].SinceBad != betweenReadings || questions[1].Enough != 50 {
		t.Fatalf("%+v", questions)
	}
}

func TestStoppedPrometheusIsHeld(t *testing.T) {
	w := newWorld(t)
	w.numbers.err = errors.New("connection refused")
	w.pass(6 * time.Minute)
	w.expect("1.0.0 Held")
	if reason := w.checks()[0].Status.Reason; reason != "NoEvidence" {
		t.Fatal(reason)
	}
}

func TestStoppedOrRemovedDatabaseIsNotTheFaultOfTheVersion(t *testing.T) {
	database := client.ObjectKey{Namespace: namespace, Name: "database-0"}
	tests := map[string]func(*world){
		"not ready": func(w *world) {
			var pod corev1.Pod
			w.must(w.client.Get(context.Background(), database, &pod))
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
			w.must(w.client.Status().Update(context.Background(), &pod))
		},
		"without pod": func(w *world) {
			w.must(w.client.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: database.Namespace, Name: database.Name}}))
		},
		"removed": func(w *world) {
			w.must(w.client.Delete(context.Background(), &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "database"}}))
		},
	}
	for name, stop := range tests {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.numbers.errorPercent = 100
			stop(w)
			w.pass(6 * time.Minute)
			w.expect("1.0.0 Held")
			if reason := w.checks()[0].Status.Reason; reason != "DependencyUnavailable" {
				t.Fatal(reason)
			}
		})
	}
}

func TestProblemsOfTheCopiesAreExplained(t *testing.T) {
	waiting := func(reason, message string) corev1.ContainerState {
		return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}}
	}
	crashed := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 3, Reason: "Error"}}
	tests := map[string]struct {
		status  corev1.PodStatus
		verdict string
		reason  string
		detail  string
	}{
		"registry that does not answer": {corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: waiting("ErrImagePull", "dial tcp: lookup ghcr.io: no such host")}}},
			"Held", "ImagePending", "no such host"},
		"disk without room for the image": {corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: waiting("ImagePullBackOff", "no space left on device")}}},
			"Held", "ImagePending", "no space left on device"},
		"registry that refuses for some time": {corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: waiting("ErrImagePull", "429 Too Many Requests")}}},
			"Held", "ImagePending", "429"},
		"image that is still arriving": {corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: waiting("ContainerCreating", "")}}},
			"Held", "ImagePending", "No copy started"},
		"image that is still arriving, with a step before": {corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "prepare", State: waiting("PodInitializing", "")}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: waiting("PodInitializing", "")}}},
			"Held", "ImagePending", "No copy started"},
		"step before with a wrong setting": {corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "prepare", State: waiting("CreateContainerConfigError", "secret not found")}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: waiting("PodInitializing", "")}}},
			"Rejected", "CopiesNotReady", "CreateContainerConfigError"},
		"step before that never ends": {corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "prepare", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(noon)}}}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: waiting("PodInitializing", "")}}},
			"Rejected", "CopiesNotReady", "not ready in 3m0s"},
		"image with an invalid name": {corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: waiting("InvalidImageName", "")}}},
			"Rejected", "ImageNotDownloaded", "InvalidImageName"},
		"copy that runs and is never ready": {corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "web", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(noon)}}}, {Name: "other", State: waiting("ContainerCreating", "")}}},
			"Rejected", "CopiesNotReady", "not ready in 3m0s"},
		"image that does not exist": {corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "prepare", State: waiting("ImagePullBackOff", "not found")}}},
			"Rejected", "ImageNotDownloaded", "Container prepare: ImagePullBackOff not found."},
		"crash in a loop": {corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "web", RestartCount: 4, State: waiting("CrashLoopBackOff", ""), LastTerminationState: crashed}}},
			"Rejected", "CopiesNotReady", "Container web: CrashLoopBackOff, last exit code 3 (Error)."},
		"cluster without room": {corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "Insufficient memory."}}},
			"Held", "NoRoom", "Insufficient memory."},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			broken := pod("api-1", "api", imageOf("1.0.0"), noon)
			broken.Status = test.status
			old := pod("api-0", "api", imageOf("0.9.0"), noon)
			old.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "web", RestartCount: 50}}
			w.must(w.client.Create(context.Background(), broken))
			w.must(w.client.Create(context.Background(), old))
			w.numbers.err = errors.New("no numbers")
			w.changeDeployment(func(d *appsv1.Deployment) {})
			var current appsv1.Deployment
			w.must(w.client.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: "api"}, &current))
			current.Status.AvailableReplicas = 0
			w.must(w.client.Status().Update(context.Background(), &current))

			w.pass(4 * time.Minute)
			w.expect("1.0.0 " + test.verdict)
			if status := w.checks()[0].Status; status.Reason != test.reason || !strings.Contains(status.Message, test.detail) {
				t.Fatalf("got %s: %s", status.Reason, status.Message)
			}
		})
	}
}

func TestRemovedApplicationEndsItsCheck(t *testing.T) {
	w := newWorld(t)
	w.reconcile()
	w.must(w.client.Delete(context.Background(), deployment("1.0.0")))
	for range 3 {
		if result := w.reconcile(); result.RequeueAfter != 0 {
			t.Fatal("a removed application continues to be visited")
		}
	}
	w.expect("1.0.0 Superseded")
	w.must(w.client.Delete(context.Background(), &v1alpha1.ReleasePolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "api"}}))
	w.reconcile()
}

func TestHistoryKeepsTheLastChecksAndTheApprovedOne(t *testing.T) {
	w := newWorld(t)
	w.pass(3 * time.Minute)
	w.numbers.errorPercent = 90
	for i := range 30 {
		w.publish(fmt.Sprintf("2.%d.0", i))
		w.pass(30 * time.Second)
	}
	checks := w.checks()
	if len(checks) != checksKept+2 || checks[0].Spec.Version != "1.0.0" || checks[1].Spec.Version != "2.0.0" || last(checks).Spec.Version != "2.29.0" {
		t.Fatalf("%d checks: %s", len(checks), w.history())
	}
}

func TestACheckRemovedByAPersonIsDoneAgain(t *testing.T) {
	w := newWorld(t)
	w.numbers.err = errors.New("stopped")
	w.pass(6 * time.Minute)
	w.expect("1.0.0 Held")
	w.numbers.err = nil
	check := w.checks()[0]
	w.must(w.client.Delete(context.Background(), &check))
	w.pass(150 * time.Second)
	w.expect("1.0.0 Passed")
}

func TestTwoControllersNeverRecordTheSameReading(t *testing.T) {
	w := newWorld(t)
	w.reconcile()
	first, second := w.checks()[0], w.checks()[0]
	w.must(w.releases.record(context.Background(), &first, verdict.Decision{Verdict: verdict.Passed, Reason: verdict.Healthy, Message: "first"}, w.now))
	if err := w.releases.record(context.Background(), &second, verdict.Decision{Verdict: verdict.Rejected, Reason: verdict.TooSlow, Message: "second"}, w.now); err == nil {
		t.Fatal("the second controller overwrote the verdict of the first")
	}
	w.expect("1.0.0 Passed")
}
