package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a check cannot change what it checks"
type ReleaseCheckSpec struct {
	Policy     string      `json:"policy"`
	Deployment string      `json:"deployment"`
	Image      string      `json:"image"`
	Version    string      `json:"version"`
	Digest     string      `json:"digest"`
	StartedAt  metav1.Time `json:"startedAt"`

	// The old versions may not understand the data after this one.
	// +optional
	Irreversible bool `json:"irreversible,omitempty"`
	// Check of the rejected version that this one replaced.
	// +optional
	ReturnOf string `json:"returnOf,omitempty"`
}

// +kubebuilder:validation:Enum=Observing;Passed;Rejected;RolledBack;Held;Superseded
type Verdict string

type ReleaseCheckStatus struct {
	// +optional
	Verdict Verdict `json:"verdict,omitempty"`
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// +optional
	Evidence *Evidence `json:"evidence,omitempty"`
	// +optional
	Rollback *Rollback `json:"rollback,omitempty"`
	// +optional
	Progress *Progress `json:"progress,omitempty"`
}

type Rollback struct {
	Version string      `json:"version"`
	Image   string      `json:"image"`
	Since   metav1.Time `json:"since"`
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// +optional
	RefusedSince *metav1.Time `json:"refusedSince,omitempty"`
	// +optional
	Commit string `json:"commit,omitempty"`
	// +optional
	Problem string `json:"problem,omitempty"`
}

type Evidence struct {
	Requests         int64  `json:"requests"`
	ErrorPercent     string `json:"errorPercent"`
	Time95           string `json:"time95"`
	ErrorPercentPast string `json:"errorPercentPast,omitempty"`
	Time95Past       string `json:"time95Past,omitempty"`
}

// Progress is what the controller needs to continue after a restart.
type Progress struct {
	WindowStart metav1.Time `json:"windowStart"`
	LastReading metav1.Time `json:"lastReading"`
	// +optional
	LastEvidence *metav1.Time `json:"lastEvidence,omitempty"`
	// +optional
	ReadySince *metav1.Time `json:"readySince,omitempty"`
	// +optional
	NotReadySince *metav1.Time `json:"notReadySince,omitempty"`
	// +optional
	DependencyMissingSince *metav1.Time `json:"dependencyMissingSince,omitempty"`
	// +optional
	DependencyFirstMissing *metav1.Time `json:"dependencyFirstMissing,omitempty"`
	// +optional
	ImageMissing bool `json:"imageMissing,omitempty"`
	// +optional
	RestartsBefore int32 `json:"restartsBefore,omitempty"`
	// +optional
	ErrorReadings int32 `json:"errorReadings,omitempty"`
	// +optional
	SlowReadings int32 `json:"slowReadings,omitempty"`
	// +optional
	Readings int32 `json:"readings,omitempty"`
	// +optional
	BadReadings int32 `json:"badReadings,omitempty"`
	// +optional
	LastBadReading *metav1.Time `json:"lastBadReading,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=sternway
// +kubebuilder:printcolumn:name="Application",type=string,JSONPath=`.spec.deployment`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Verdict",type=string,JSONPath=`.status.verdict`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.reason`
// +kubebuilder:printcolumn:name="Requests",type=integer,JSONPath=`.status.evidence.requests`
// +kubebuilder:printcolumn:name="Errors",type=string,JSONPath=`.status.evidence.errorPercent`
// +kubebuilder:printcolumn:name="Time 95%",type=string,JSONPath=`.status.evidence.time95`
// +kubebuilder:printcolumn:name="Returned to",type=string,JSONPath=`.status.rollback.version`
// +kubebuilder:printcolumn:name="Started",type=date,JSONPath=`.spec.startedAt`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
type ReleaseCheck struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ReleaseCheckSpec `json:"spec"`
	// +optional
	Status ReleaseCheckStatus `json:"status,omitzero"`
}

func (c *ReleaseCheck) Open() bool {
	return c.Status.FinishedAt == nil
}

func (c *ReleaseCheck) Returning() bool {
	return c.Status.Rollback != nil && c.Status.Rollback.FinishedAt == nil
}

// +kubebuilder:object:root=true
type ReleaseCheckList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ReleaseCheck `json:"items"`
}
