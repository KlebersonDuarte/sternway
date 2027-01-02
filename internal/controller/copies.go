package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/KlebersonDuarte/Sternway/internal/verdict"
)

const longestDetail = 300

var (
	imageReasons  = []string{"ContainerCreating", "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull", "ImageInspectError", "RegistryUnavailable"}
	imageDenials  = []string{"not found", "manifest unknown", "name unknown"}
	crashLoopWait = "CrashLoopBackOff"
)

func (r *Releases) copies(ctx context.Context, deployment *appsv1.Deployment) (verdict.Copies, error) {
	pods, err := r.pods(ctx, deployment.Namespace, deployment.Spec.Selector)
	if err != nil {
		return verdict.Copies{}, err
	}
	image := deployment.Spec.Template.Spec.Containers[0].Image
	pods = slices.DeleteFunc(pods, func(pod corev1.Pod) bool {
		return pod.DeletionTimestamp != nil || len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Image != image
	})

	copies := verdict.Copies{Ready: replaced(deployment)}
	waitsForImage := false
	for _, pod := range pods {
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
				copies.NoRoom = true
				copies.Detail = condition.Message
			}
		}
		waitsForImage = waitsForImage || firstStepWaits(pod)
		for _, container := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
			copies.Restarts = max(copies.Restarts, int(container.RestartCount))
			if started := lastStart(container); started.After(copies.LastStart) {
				copies.LastStart = started
			}
			if waiting := container.State.Waiting; waiting != nil {
				waitsForImage = waitsForImage || slices.Contains(imageReasons, waiting.Reason)
				copies.ImageMissing = copies.ImageMissing || imageDoesNotExist(waiting)
				copies.BackingOff = copies.BackingOff || waiting.Reason == crashLoopWait
			}
			if problem := problemOf(container); problem != "" {
				copies.Detail = problem
			}
		}
	}
	copies.ImagePending = waitsForImage && copies.LastStart.IsZero()
	copies.Detail = shorten(copies.Detail)
	return copies, nil
}

// firstStepWaits is true while nothing of the pod ran: with init containers, a download appears as PodInitializing.
func firstStepWaits(pod corev1.Pod) bool {
	steps := pod.Status.InitContainerStatuses
	return len(steps) > 0 && steps[0].State.Waiting != nil && steps[0].State.Waiting.Reason == "PodInitializing"
}

func imageDoesNotExist(waiting *corev1.ContainerStateWaiting) bool {
	if waiting.Reason == "InvalidImageName" {
		return true
	}
	message := strings.ToLower(waiting.Message)
	return slices.Contains(imageReasons, waiting.Reason) && slices.ContainsFunc(imageDenials, func(denial string) bool { return strings.Contains(message, denial) })
}

func lastStart(container corev1.ContainerStatus) time.Time {
	var last time.Time
	for _, state := range []corev1.ContainerState{container.State, container.LastTerminationState} {
		if state.Running != nil && state.Running.StartedAt.After(last) {
			last = state.Running.StartedAt.Time
		}
		if state.Terminated != nil && state.Terminated.StartedAt.After(last) {
			last = state.Terminated.StartedAt.Time
		}
	}
	return last
}

func replaced(deployment *appsv1.Deployment) bool {
	desired := int32(1)
	if deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}
	status := deployment.Status
	return status.ObservedGeneration >= deployment.Generation &&
		status.Replicas == desired && status.UpdatedReplicas == desired && status.AvailableReplicas == desired
}

func problemOf(container corev1.ContainerStatus) string {
	var parts []string
	if waiting := container.State.Waiting; waiting != nil && waiting.Reason != "PodInitializing" && waiting.Reason != "ContainerCreating" {
		parts = append(parts, strings.TrimSpace(waiting.Reason+" "+waiting.Message))
	}
	ended := container.LastTerminationState.Terminated
	if ended == nil {
		ended = container.State.Terminated
	}
	if ended != nil && ended.ExitCode != 0 {
		parts = append(parts, fmt.Sprintf("last exit code %d (%s)", ended.ExitCode, ended.Reason))
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("Container %s: %s.", container.Name, strings.Join(parts, ", "))
}

func shorten(text string) string {
	characters := []rune(text)
	if len(characters) <= longestDetail {
		return text
	}
	return string(characters[:longestDetail]) + "..."
}

func readySince(pods []corev1.Pod) (time.Time, bool) {
	var latest time.Time
	available := false
	for _, pod := range pods {
		for _, condition := range pod.Status.Conditions {
			if condition.Type != corev1.PodReady {
				continue
			}
			if condition.Status != corev1.ConditionTrue || pod.DeletionTimestamp != nil {
				return time.Time{}, false
			}
			available = true
			if condition.LastTransitionTime.After(latest) {
				latest = condition.LastTransitionTime.Time
			}
		}
	}
	return latest, available
}
