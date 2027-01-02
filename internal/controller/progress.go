package controller

import (
	"fmt"
	"math"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/KlebersonDuarte/Sternway/api/v1alpha1"
	"github.com/KlebersonDuarte/Sternway/internal/verdict"
)

func stateOf(check *v1alpha1.ReleaseCheck, now time.Time) verdict.State {
	progress := check.Status.Progress
	if progress == nil {
		started := check.Spec.StartedAt.Time
		if started.After(now) || now.Sub(started) > betweenVisits {
			started = now
		}
		return verdict.Start(started)
	}
	return verdict.State{
		WindowStart:            progress.WindowStart.Time,
		LastReading:            progress.LastReading.Time,
		LastEvidence:           timeOf(progress.LastEvidence),
		ReadySince:             timeOf(progress.ReadySince),
		NotReadySince:          timeOf(progress.NotReadySince),
		DependencyMissingSince: timeOf(progress.DependencyMissingSince),
		DependencyFirstMissing: timeOf(progress.DependencyFirstMissing),
		ImageMissing:           progress.ImageMissing,
		RestartsBefore:         int(progress.RestartsBefore),
		ErrorReadings:          int(progress.ErrorReadings),
		SlowReadings:           int(progress.SlowReadings),
		Readings:               int(progress.Readings),
		BadReadings:            int(progress.BadReadings),
		LastBadReading:         timeOf(progress.LastBadReading),
	}
}

func progressOf(state verdict.State) *v1alpha1.Progress {
	return &v1alpha1.Progress{
		WindowStart:            metav1.NewTime(state.WindowStart),
		LastReading:            metav1.NewTime(state.LastReading),
		LastEvidence:           optionalTime(state.LastEvidence),
		ReadySince:             optionalTime(state.ReadySince),
		NotReadySince:          optionalTime(state.NotReadySince),
		DependencyMissingSince: optionalTime(state.DependencyMissingSince),
		DependencyFirstMissing: optionalTime(state.DependencyFirstMissing),
		ImageMissing:           state.ImageMissing,
		RestartsBefore:         int32(state.RestartsBefore),
		ErrorReadings:          int32(state.ErrorReadings),
		SlowReadings:           int32(state.SlowReadings),
		Readings:               int32(state.Readings),
		BadReadings:            int32(state.BadReadings),
		LastBadReading:         optionalTime(state.LastBadReading),
	}
}

func timeOf(moment *metav1.Time) time.Time {
	if moment == nil {
		return time.Time{}
	}
	return moment.Time
}

func optionalTime(moment time.Time) *metav1.Time {
	if moment.IsZero() {
		return nil
	}
	stored := metav1.NewTime(moment)
	return &stored
}

func evidenceOf(evidence verdict.Evidence) *v1alpha1.Evidence {
	if evidence.Requests == 0 {
		return &v1alpha1.Evidence{ErrorPercent: "-", Time95: "-"}
	}
	stored := &v1alpha1.Evidence{
		Requests:     int64(math.Round(evidence.Requests)),
		ErrorPercent: percent(evidence.Now),
		Time95:       milliseconds(evidence.Now),
	}
	if evidence.Before != nil {
		stored.ErrorPercentPast = percent(*evidence.Before)
		stored.Time95Past = milliseconds(*evidence.Before)
	}
	return stored
}

func percent(measurement verdict.Measurement) string {
	return fmt.Sprintf("%.1f%%", measurement.ErrorPercent)
}

func milliseconds(measurement verdict.Measurement) string {
	return measurement.Time95.Round(time.Millisecond).String()
}
