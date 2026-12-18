package gnsssurvey

import (
	"context"
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	ptp "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type mockReceiver struct {
	sample                       ublox.SurveySample
	starts, stops, writes, reads int
	duration, accuracy           int64
	position                     ublox.FixedPosition
	timeFix, fixed               bool
}

func (r *mockReceiver) StartSurvey(_ context.Context, duration, accuracy int64) error {
	r.starts++
	r.duration, r.accuracy = duration, accuracy
	return nil
}
func (r *mockReceiver) StopSurvey(context.Context) error { r.stops++; return nil }
func (r *mockReceiver) SurveySample(context.Context) (ublox.SurveySample, error) {
	r.reads++
	return r.sample, nil
}
func (r *mockReceiver) SetFixed(_ context.Context, p ublox.FixedPosition, _ int64) error {
	r.writes++
	r.position, r.fixed = p, true
	return nil
}
func (r *mockReceiver) FixedMode(context.Context) (bool, error) { return r.fixed, nil }
func (r *mockReceiver) TimeFix(context.Context) (bool, error)   { return r.timeFix, nil }

func testSurvey() *ptp.GnssSurvey {
	return &ptp.GnssSurvey{ObjectMeta: metav1.ObjectMeta{Name: "worker-0-gnss0", Namespace: "openshift-ptp", Generation: 1},
		Spec: ptp.GnssSurveySpec{MinDurationSeconds: 10, MaxDurationSeconds: 20, AccLimitMillimeters: 5}}
}

func TestSurveyLifecycleAndReplay(t *testing.T) {
	ctx := context.Background()
	r := &mockReceiver{}
	s, survey := NewSession(r), testSurvey()
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 1, r.starts)
	require.Equal(t, int64(10), r.duration)
	require.Equal(t, int64(5), r.accuracy)
	require.Equal(t, ptp.GnssSurveyPhaseSurveying, survey.Status.Phase)

	r.sample = ublox.SurveySample{Active: true, DurationSeconds: 6}
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, int32(60), *survey.Status.ProgressPercent)
	require.Nil(t, survey.Status.CurrentEstimate, "no position yet")

	r.sample.HasPosition = true
	r.sample.YMillimeters = -6378138000
	r.sample.VarianceSquareMillimeters = 100
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, &ptp.GnssSurveyResult{
		Coordinates:                ptp.Coordinates{LongitudeE7: -900000000},
		HeightEllipsoidMillimeters: 1000,
		VarianceSquareMillimeters:  100,
		ECEF:                       &ptp.GnssSurveyECEF{YMillimeters: -6378138000},
	}, survey.Status.CurrentEstimate)
	require.Nil(t, survey.Status.SurveyedCoordinates)
	require.Zero(t, r.writes, "a preliminary estimate must not be applied to the receiver")

	// Recreate the session while hardware is still surveying. Do not restart it.
	s = NewSession(r)
	r.sample.VarianceSquareMillimeters = 64
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 1, r.starts)
	require.Equal(t, int64(64), survey.Status.CurrentEstimate.VarianceSquareMillimeters)
	r.sample = ublox.SurveySample{Valid: true, HasPosition: true, DurationSeconds: 10,
		YMillimeters: -6378138245, VarianceSquareMillimeters: 9}
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 0, r.writes, "persist the coordinates before switching modes")
	require.Nil(t, survey.Status.CurrentEstimate, "the completed sample takes the place of the preliminary estimate")
	result := survey.Status.SurveyedCoordinates
	require.NotNil(t, result)
	require.Equal(t, int64(-900000000), result.LongitudeE7)
	require.Equal(t, int64(1245), result.HeightEllipsoidMillimeters)

	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 1, r.writes)
	require.Equal(t, ptp.GnssSurveyPhaseSurveying, survey.Status.Phase)
	r.timeFix = true
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, ptp.GnssSurveyPhaseCompleted, survey.Status.Phase)
	require.Equal(t, int32(100), *survey.Status.ProgressPercent)
	require.Equal(t, 1, r.writes)

	// Signal loss does not rewrite a correctly configured receiver. Loss of RAM mode does.
	r.timeFix = false
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 1, r.writes)
	r.fixed = false
	require.NoError(t, s.Step(ctx, survey))
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 2, r.writes)

	replacement := &mockReceiver{timeFix: true}
	require.NoError(t, NewSession(replacement).Step(ctx, survey))
	require.Equal(t, r.position, replacement.position)
	require.Zero(t, replacement.reads)
	require.Zero(t, replacement.starts)
}

func TestSurveyTimeoutBestEffortAndResurvey(t *testing.T) {
	ctx := context.Background()
	r := &mockReceiver{}
	s, survey := NewSession(r), testSurvey()
	require.NoError(t, s.Step(ctx, survey))
	r.sample = ublox.SurveySample{Active: true, HasPosition: true, DurationSeconds: 19,
		ZMillimeters: 6356752314, VarianceSquareMillimeters: 144}
	require.NoError(t, s.Step(ctx, survey))
	require.NotNil(t, survey.Status.CurrentEstimate)
	r.sample.DurationSeconds++
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, ptp.GnssSurveyPhaseFailed, survey.Status.Phase)
	require.Nil(t, survey.Status.CurrentEstimate)
	require.Equal(t, int64(900000000), survey.Status.SurveyedCoordinates.LatitudeE7)
	require.NoError(t, s.Step(ctx, survey))
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 1, r.stops)
	require.Equal(t, 1, r.starts)

	survey.Spec.AccLimitMillimeters = 12
	survey.Generation++
	r.timeFix = true
	require.NoError(t, s.Step(ctx, survey))
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, ptp.GnssSurveyPhaseCompleted, survey.Status.Phase)
	require.Equal(t, bestEffortAccepted, meta.FindStatusCondition(survey.Status.Conditions, completeCondition).Reason)
	require.Equal(t, 1, r.starts)

	previousStatus := survey.Status.DeepCopy()
	next := testSurvey()
	next.Name += "-retry"
	next.Status.Phase = ptp.GnssSurveyPhasePending
	require.NoError(t, s.Step(ctx, next))
	require.Equal(t, 2, r.starts, "a new object starts a fresh attempt")
	require.Nil(t, next.Status.SurveyedCoordinates)
	require.Equal(t, previousStatus, &survey.Status, "the previous result stays intact")

	// If this attempt is removed, the previous completed result can be replayed.
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 2, r.starts)
	require.Equal(t, 2, r.writes)
	require.Equal(t, ptp.GnssSurveyPhaseCompleted, survey.Status.Phase)
}

func TestNewSurveyStartsWithoutPreviousEstimate(t *testing.T) {
	ctx := context.Background()
	r := &mockReceiver{sample: ublox.SurveySample{Active: true, HasPosition: true, DurationSeconds: 6, XMillimeters: 6378137000}}
	s, survey := NewSession(r), testSurvey()
	require.NoError(t, s.Step(ctx, survey))
	require.NoError(t, s.Step(ctx, survey))
	estimate := survey.Status.CurrentEstimate.DeepCopy()
	require.NotNil(t, estimate)

	next := testSurvey()
	next.Name += "-retry"
	next.Spec.MinDurationSeconds = 15
	require.NoError(t, s.Step(ctx, next))
	require.Equal(t, 2, r.starts)
	require.Equal(t, int64(15), r.duration)
	require.Nil(t, next.Status.CurrentEstimate)
	require.Equal(t, estimate, survey.Status.CurrentEstimate)
}

func TestManualOverrideAndRemoval(t *testing.T) {
	ctx := context.Background()
	r := &mockReceiver{timeFix: true}
	s, survey := NewSession(r), testSurvey()
	survey.Spec.ManualCoordinates = &ptp.GnssSurveyManualCoordinates{
		Coordinates: ptp.Coordinates{LatitudeE7: 423600825, LongitudeE7: -710588801}, HeightEllipsoidMillimeters: -1245,
	}
	require.NoError(t, s.Step(ctx, survey))
	require.Zero(t, r.starts)
	require.Equal(t, ublox.FixedPosition{LatitudeE7: 423600825, LongitudeE7: -710588801, HeightMillimeters: -1245}, r.position)
	require.Equal(t, ptp.GnssSurveyPhaseManualFixed, survey.Status.Phase)
	survey.Spec.ManualCoordinates = nil
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, 1, r.starts)

	s.started = time.Now().Add(-startGrace - time.Second)
	require.NoError(t, s.Step(ctx, survey))
	require.Equal(t, ptp.GnssSurveyPhaseFailed, survey.Status.Phase)
	require.Equal(t, aborted, meta.FindStatusCondition(survey.Status.Conditions, completeCondition).Reason)
}
