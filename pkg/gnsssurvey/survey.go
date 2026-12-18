// Package gnsssurvey implements the node-local GnssSurvey lifecycle.
package gnsssurvey

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	ptp "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// ErrReceiverUnavailable means the targeted receiver is not ready for commands.
var ErrReceiverUnavailable = errors.New("GNSS receiver unavailable")

const (
	completeCondition  = "SurveyComplete"
	fixPending         = "FixPending"
	bestEffortPending  = "BestEffortFixPending"
	bestEffortAccepted = "BestEffortAccuracyAccepted"
	manualPending      = "ManualFixPending"
	timedOut           = "SurveyTimedOut"
	aborted            = "SurveyAborted"
	startGrace         = 15 * time.Second
)

// Receiver is the subset of u-blox operations needed by a survey.
type Receiver interface {
	StartSurvey(context.Context, int64, int64) error
	StopSurvey(context.Context) error
	SurveySample(context.Context) (ublox.SurveySample, error)
	SetFixed(context.Context, ublox.FixedPosition, int64) error
	FixedMode(context.Context) (bool, error)
	TimeFix(context.Context) (bool, error)
}

// Session tracks commands acknowledged on an individual GPSD monitor. Status
// in Kubernetes is the durable checkpoint. Callers serialize access to Step.
type Session struct {
	receiver      Receiver
	owner         string
	started       time.Time
	stopped       bool
	fixed         *fixedConfig
	replacedOwner bool
}

type fixedConfig struct {
	position ublox.FixedPosition
	accuracy int64
}

// NewSession starts tracking commands for a receiver attached to GPSD.
func NewSession(receiver Receiver) *Session { return &Session{receiver: receiver} }

// Condition records an observed result without changing transition time on no-op updates.
func Condition(s *ptp.GnssSurvey, typ string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: typ, Status: status, Reason: reason, Message: message, ObservedGeneration: s.Generation,
	})
}

// Step advances the survey. Successful telemetry is checkpointed before
// switching to fixed mode: switching modes can erase the receiver's result.
func (m *Session) Step(ctx context.Context, s *ptp.GnssSurvey) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	spec, status := s.Spec, &s.Status
	if !ublox.SupportsSurveyParameters(spec.MinDurationSeconds, spec.AccLimitMillimeters) ||
		spec.MaxDurationSeconds < spec.MinDurationSeconds || spec.MaxDurationSeconds > math.MaxUint32 {
		Condition(s, "SurveyParametersAccepted", metav1.ConditionFalse, "InvalidParameters", "Survey parameters are outside the receiver's supported range")
		return nil
	}
	meta.RemoveStatusCondition(&status.Conditions, "SurveyParametersAccepted")
	owner := s.Namespace + "/" + s.Name + "/" + string(s.UID)
	if m.owner != owner {
		*m = Session{receiver: m.receiver, owner: owner, replacedOwner: m.owner != ""}
	}
	reason := ""
	condition := meta.FindStatusCondition(status.Conditions, completeCondition)
	if condition != nil {
		reason = condition.Reason
	}
	if manual := spec.ManualCoordinates; manual != nil {
		return m.manualFix(ctx, s, manual)
	}
	meta.RemoveStatusCondition(&status.Conditions, "ManualCoordinatesAccepted")
	switch status.Phase {
	case "", ptp.GnssSurveyPhasePending, ptp.GnssSurveyPhaseManualFixed:
		return m.start(ctx, s)
	}

	if result := status.SurveyedCoordinates; result != nil && (status.Phase == ptp.GnssSurveyPhaseCompleted || reason == fixPending || reason == bestEffortPending) {
		accuracy := int64(math.Ceil(math.Sqrt(float64(result.VarianceSquareMillimeters)) * 10))
		confirmed, err := m.applyFixed(ctx, fixedConfig{position(result.Coordinates, result.HeightEllipsoidMillimeters), accuracy})
		if err != nil {
			return err
		}
		bestEffort := reason == bestEffortPending || reason == bestEffortAccepted
		if confirmed {
			status.Phase = ptp.GnssSurveyPhaseCompleted
			status.ProgressPercent = ptr.To(int32(100))
			if bestEffort {
				Condition(s, completeCondition, metav1.ConditionTrue, bestEffortAccepted, "Receiver reports a time-only fix using the accepted survey result")
			} else {
				Condition(s, completeCondition, metav1.ConditionTrue, "AccuracyThresholdMet", "Receiver reports a time-only fix using the completed survey result")
			}
		} else {
			pending := fixPending
			if bestEffort {
				pending = bestEffortPending
			}
			Condition(s, completeCondition, metav1.ConditionFalse, pending, "Waiting for a time-only fix using the saved survey result")
		}
		return nil
	}
	if status.Phase == ptp.GnssSurveyPhaseFailed {
		if reason == timedOut {
			if result := status.SurveyedCoordinates; result != nil && s.Generation > condition.ObservedGeneration &&
				ptr.Deref(status.CurrentDurationSeconds, 0) >= spec.MinDurationSeconds &&
				result.VarianceSquareMillimeters <= spec.AccLimitMillimeters*spec.AccLimitMillimeters {
				Condition(s, completeCondition, metav1.ConditionFalse, bestEffortPending, "Saved survey result meets the updated accuracy limit")
				return nil
			}
			if !m.stopped {
				if err := m.receiver.StopSurvey(ctx); err != nil {
					return err
				}
				m.stopped = true
			}
		}
		return nil // This attempt failed; create a new object to survey again.
	}

	// When an older in-progress survey is selected again, the receiver's
	// current measurements belong to its previous owner. Don't adopt them.
	if m.replacedOwner {
		return m.start(ctx, s)
	}
	return m.observeSurvey(ctx, s)
}

func (m *Session) manualFix(ctx context.Context, s *ptp.GnssSurvey, manual *ptp.GnssSurveyManualCoordinates) error {
	if manual.HeightEllipsoidMillimeters/10 < math.MinInt32 || manual.HeightEllipsoidMillimeters/10 > math.MaxInt32 {
		Condition(s, "ManualCoordinatesAccepted", metav1.ConditionFalse, "InvalidHeight", "Manual height is outside the receiver's supported range")
		return nil
	}
	meta.RemoveStatusCondition(&s.Status.Conditions, "ManualCoordinatesAccepted")
	confirmed, err := m.applyFixed(ctx, fixedConfig{position: position(manual.Coordinates, manual.HeightEllipsoidMillimeters)})
	if err != nil {
		return err
	}
	resetSurveyStatus(s)
	if confirmed {
		s.Status.Phase = ptp.GnssSurveyPhaseManualFixed
		Condition(s, completeCondition, metav1.ConditionTrue, "ManualCoordinatesApplied", "Receiver reports a time-only fix using manual coordinates")
	} else {
		s.Status.Phase = ptp.GnssSurveyPhasePending
		Condition(s, completeCondition, metav1.ConditionFalse, manualPending, "Waiting for a time-only fix using manual coordinates")
	}
	return nil
}

func (m *Session) observeSurvey(ctx context.Context, s *ptp.GnssSurvey) error {
	spec, status := s.Spec, &s.Status
	sample, err := m.receiver.SurveySample(ctx)
	if err != nil {
		return err
	}
	status.CurrentEstimate = nil
	if !sample.Active && !sample.Valid && m.started.IsZero() {
		return m.start(ctx, s) // A receiver that lost its volatile survey state can resume by starting over.
	}
	// Ignore idle samples immediately after starting; the receiver may not have
	// entered the survey mode in its navigation loop yet.
	if !sample.Active && !sample.Valid && time.Since(m.started) < startGrace {
		return nil
	}
	if m.started.IsZero() {
		m.started = time.Now()
	}
	status.CurrentDurationSeconds = ptr.To(sample.DurationSeconds)
	status.ProgressPercent = ptr.To(int32(min(99, 100*sample.DurationSeconds/spec.MinDurationSeconds)))
	switch {
	case !sample.Active && sample.Valid && sample.DurationSeconds <= spec.MaxDurationSeconds:
		result, conversionErr := coordinates(sample)
		if conversionErr != nil {
			return conversionErr
		}
		status.SurveyedCoordinates = result
		Condition(s, completeCondition, metav1.ConditionFalse, fixPending, "Survey result saved; waiting to configure fixed mode")
	case sample.DurationSeconds >= spec.MaxDurationSeconds:
		// Save the best estimate before disabling survey mode. Some units clear
		// their estimate on the mode transition. Missing coordinates don't prevent abort.
		status.SurveyedCoordinates, _ = coordinates(sample)
		status.Phase = ptp.GnssSurveyPhaseFailed
		Condition(s, completeCondition, metav1.ConditionFalse, timedOut, "Survey reached maxDurationSeconds; increase the accuracy limit to accept the estimate or create a new GnssSurvey to start over")
	case !sample.Active && !sample.Valid:
		status.Phase = ptp.GnssSurveyPhaseFailed
		Condition(s, completeCondition, metav1.ConditionFalse, aborted, "Receiver stopped surveying without a valid result")
	default:
		// A running survey may not have enough observations for a usable estimate yet.
		status.CurrentEstimate, _ = coordinates(sample)
		status.Phase = ptp.GnssSurveyPhaseSurveying
		Condition(s, completeCondition, metav1.ConditionFalse, "SurveyInProgress", "Receiver is collecting survey observations")
	}
	return nil
}

func (m *Session) start(ctx context.Context, s *ptp.GnssSurvey) error {
	if m.started.IsZero() || m.fixed != nil || m.stopped {
		if err := m.receiver.StartSurvey(ctx, s.Spec.MinDurationSeconds, s.Spec.AccLimitMillimeters); err != nil {
			return err
		}
		m.started, m.fixed, m.stopped = time.Now(), nil, false
	}
	m.replacedOwner = false
	resetSurveyStatus(s)
	s.Status.Phase = ptp.GnssSurveyPhaseSurveying
	s.Status.ProgressPercent = ptr.To(int32(0))
	Condition(s, completeCondition, metav1.ConditionFalse, "SurveyInProgress", "Receiver is collecting survey observations")
	return nil
}

func resetSurveyStatus(s *ptp.GnssSurvey) {
	s.Status.ProgressPercent, s.Status.CurrentDurationSeconds = nil, nil
	s.Status.CurrentEstimate, s.Status.SurveyedCoordinates = nil, nil
}

func (m *Session) applyFixed(ctx context.Context, fixed fixedConfig) (bool, error) {
	if m.fixed == nil || *m.fixed != fixed {
		if err := m.receiver.SetFixed(ctx, fixed.position, fixed.accuracy); err != nil {
			return false, err
		}
		m.fixed = &fixed
	}
	confirmed, err := m.receiver.TimeFix(ctx)
	if err != nil || confirmed {
		return confirmed, err
	}
	// A loss of GNSS signal does not warrant rewriting the receiver. Replay
	// the saved position only if the receiver actually left fixed mode.
	mode, err := m.receiver.FixedMode(ctx)
	if err == nil && !mode {
		m.fixed = nil // replay on the next step
	}
	return false, err
}

func position(p ptp.Coordinates, height int64) ublox.FixedPosition {
	return ublox.FixedPosition{LatitudeE7: p.LatitudeE7, LongitudeE7: p.LongitudeE7, HeightMillimeters: height}
}

// coordinates converts the ECEF mean to WGS84 geodetic coordinates using
// Bowring's formula. Keep the original ECEF result for diagnostics.
func coordinates(s ublox.SurveySample) (*ptp.GnssSurveyResult, error) {
	const a = 6378137.0
	const b = 6356752.314245179
	const e2 = 1 - (b*b)/(a*a)
	x, y, z := float64(s.XMillimeters)/1000, float64(s.YMillimeters)/1000, float64(s.ZMillimeters)/1000
	p := math.Hypot(x, y)
	if radius := math.Hypot(p, z); !s.HasPosition || radius < b/2 || radius > a*2 {
		return nil, fmt.Errorf("survey did not report a usable terrestrial ECEF position")
	}
	theta := math.Atan2(z*a, p*b)
	sin, cos := math.Sincos(theta)
	lat := math.Atan2(z+(a*a/(b*b)-1)*b*sin*sin*sin, p-e2*a*cos*cos*cos)
	lon := math.Atan2(y, x)
	sin, cos = math.Sincos(lat)
	height := p*cos + z*sin - a*math.Sqrt(1-e2*sin*sin)
	return &ptp.GnssSurveyResult{
		Coordinates: ptp.Coordinates{
			LatitudeE7:  int64(math.Round(lat * 180 / math.Pi * 1e7)),
			LongitudeE7: int64(math.Round(lon * 180 / math.Pi * 1e7)),
		},
		HeightEllipsoidMillimeters: int64(math.Round(height * 1000)),
		VarianceSquareMillimeters:  s.VarianceSquareMillimeters,
		ECEF:                       &ptp.GnssSurveyECEF{XMillimeters: s.XMillimeters, YMillimeters: s.YMillimeters, ZMillimeters: s.ZMillimeters},
	}, nil
}
