/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v2alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// GnssSurveyPhase describes the current phase of a GNSS survey.
// +kubebuilder:validation:Enum=Pending;Surveying;Completed;Failed;ManualFixed
// +kubebuilder:validation:Type=string
type GnssSurveyPhase string

const (
	// GnssSurveyPhasePending indicates that no survey is currently running.
	GnssSurveyPhasePending GnssSurveyPhase = "Pending"
	// GnssSurveyPhaseSurveying indicates that the receiver is collecting survey data.
	GnssSurveyPhaseSurveying GnssSurveyPhase = "Surveying"
	// GnssSurveyPhaseCompleted indicates that the receiver completed the survey.
	GnssSurveyPhaseCompleted GnssSurveyPhase = "Completed"
	// GnssSurveyPhaseFailed indicates that the survey failed or exceeded its timeout.
	GnssSurveyPhaseFailed GnssSurveyPhase = "Failed"
	// GnssSurveyPhaseManualFixed indicates that manually supplied coordinates are in use.
	GnssSurveyPhaseManualFixed GnssSurveyPhase = "ManualFixed"
)

// GnssSurveySpec defines the desired survey configuration.
// +kubebuilder:validation:XValidation:rule="self.maxDurationSeconds >= self.minDurationSeconds",message="maxDurationSeconds must be greater than or equal to minDurationSeconds"
type GnssSurveySpec struct {
	// NodeName is the node containing the GNSS receiver to survey.
	// +kubebuilder:validation:MinLength=1
	NodeName string `json:"nodeName"`

	// DeviceName identifies the GNSS receiver interface on the node.
	// +kubebuilder:validation:MinLength=1
	DeviceName string `json:"deviceName"`

	// MinDurationSeconds is the minimum survey duration in seconds.
	// +kubebuilder:validation:Minimum=1
	MinDurationSeconds int64 `json:"minDurationSeconds"`

	// AccLimitMillimeters is the target survey accuracy limit in millimeters.
	// +kubebuilder:validation:Minimum=0
	AccLimitMillimeters int64 `json:"accLimitMillimeters"`

	// MaxDurationSeconds is the hard timeout for the survey in seconds.
	// +kubebuilder:validation:Minimum=1
	MaxDurationSeconds int64 `json:"maxDurationSeconds"`

	// ManualCoordinates optionally supplies fixed coordinates instead of performing a survey.
	// +optional
	ManualCoordinates *GnssSurveyManualCoordinates `json:"manualCoordinates,omitempty"`
}

// Coordinates contains latitude and longitude in degrees multiplied by 10^7.
type Coordinates struct {
	// LatitudeE7 is latitude in degrees multiplied by 10^7 (e.g., 426712345 = 42.6712345° N).
	// +kubebuilder:validation:Minimum=-900000000
	// +kubebuilder:validation:Maximum=900000000
	LatitudeE7 int64 `json:"latitudeE7"`

	// LongitudeE7 is longitude in degrees multiplied by 10^7 (e.g., -714823456 = -71.4823456° W).
	// +kubebuilder:validation:Minimum=-1800000000
	// +kubebuilder:validation:Maximum=1800000000
	LongitudeE7 int64 `json:"longitudeE7"`
}

// GnssSurveyManualCoordinates contains manually supplied geodetic coordinates.
type GnssSurveyManualCoordinates struct {
	Coordinates `json:",inline"`

	// HeightEllipsoidMillimeters is the height above the reference ellipsoid in millimeters.
	HeightEllipsoidMillimeters int64 `json:"heightEllipsoidMillimeters"`
}

// GnssSurveyResult contains the survey's geodetic result and diagnostic telemetry.
type GnssSurveyResult struct {
	Coordinates `json:",inline"`

	// HeightEllipsoidMillimeters is the height above the reference ellipsoid in millimeters.
	HeightEllipsoidMillimeters int64 `json:"heightEllipsoidMillimeters"`

	// VarianceSquareMillimeters is the measured survey variance in square millimeters.
	// +kubebuilder:validation:Minimum=0
	VarianceSquareMillimeters int64 `json:"varianceSquareMillimeters"`

	// ECEF optionally contains raw Earth-Centered, Earth-Fixed coordinates for diagnostics.
	// +optional
	ECEF *GnssSurveyECEF `json:"ecef,omitempty"`
}

// GnssSurveyECEF contains raw Earth-Centered, Earth-Fixed coordinates in millimeters.
type GnssSurveyECEF struct {
	// XMillimeters is the X coordinate in millimeters.
	XMillimeters int64 `json:"xMillimeters"`

	// YMillimeters is the Y coordinate in millimeters.
	YMillimeters int64 `json:"yMillimeters"`

	// ZMillimeters is the Z coordinate in millimeters.
	ZMillimeters int64 `json:"zMillimeters"`
}

// GnssSurveyStatus defines the observed state of a GNSS survey.
type GnssSurveyStatus struct {
	// Phase is the current survey lifecycle phase.
	// +optional
	Phase GnssSurveyPhase `json:"phase,omitempty"`

	// ProgressPercent is the survey progress from 0 to 100 percent.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	ProgressPercent *int32 `json:"progressPercent,omitempty"`

	// CurrentDurationSeconds is the elapsed survey duration in seconds.
	// +kubebuilder:validation:Minimum=0
	// +optional
	CurrentDurationSeconds *int64 `json:"currentDurationSeconds,omitempty"`

	// CurrentEstimate contains the latest position estimate reported while the survey is running.
	// +optional
	CurrentEstimate *GnssSurveyResult `json:"currentEstimate,omitempty"`

	// SurveyedCoordinates contains the geodetic result and optional diagnostic telemetry.
	// +optional
	SurveyedCoordinates *GnssSurveyResult `json:"surveyedCoordinates,omitempty"`

	// Conditions represent the latest observations of the GNSS survey's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
//+kubebuilder:printcolumn:name="Progress (%)",type="integer",JSONPath=".status.progressPercent"
//+kubebuilder:printcolumn:name="Latitude E7",type="integer",JSONPath=".status['surveyedCoordinates.latitudeE7','currentEstimate.latitudeE7']"
//+kubebuilder:printcolumn:name="Longitude E7",type="integer",JSONPath=".status['surveyedCoordinates.longitudeE7','currentEstimate.longitudeE7']"
//+kubebuilder:printcolumn:name="Height Ellipsoid (mm)",type="integer",JSONPath=".status['surveyedCoordinates.heightEllipsoidMillimeters','currentEstimate.heightEllipsoidMillimeters']"
//+kubebuilder:printcolumn:name="Variance (mm²)",type="integer",JSONPath=".status['surveyedCoordinates.varianceSquareMillimeters','currentEstimate.varianceSquareMillimeters']"
//+kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// GnssSurvey manages the survey and persistence of a GNSS receiver's fixed position.
type GnssSurvey struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GnssSurveySpec   `json:"spec,omitempty"`
	Status GnssSurveyStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// GnssSurveyList contains a list of GnssSurvey resources.
type GnssSurveyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GnssSurvey `json:"items"`
}

func init() {
	SchemeBuilder.Register(&GnssSurvey{}, &GnssSurveyList{})
}
