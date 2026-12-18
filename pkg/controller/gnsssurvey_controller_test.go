package controller

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/gnsssurvey"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	ptp "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type surveyHardwareStub struct {
	calls   int
	device  string
	session *gnsssurvey.Session
	legacy  *ublox.SurveyInConfig
}

func (h *surveyHardwareStub) WithGnssSurveyReceiver(ctx context.Context, device string, fn func(context.Context, *gnsssurvey.Session) error) error {
	h.calls++
	h.device = device
	return fn(ctx, h.session)
}

func (h *surveyHardwareStub) HardwareConfigGnssSurvey() (string, string, ublox.SurveyInConfig, bool) {
	if h.legacy == nil {
		return "", "", ublox.SurveyInConfig{}, false
	}
	return "gnss-hardware", "/dev/gnss0", *h.legacy, true
}

type surveyReceiverStub struct {
	gnsssurvey.Receiver
	starts int
	fixed  *ublox.FixedPosition
}

func (r *surveyReceiverStub) StartSurvey(context.Context, int64, int64) error { r.starts++; return nil }
func (r *surveyReceiverStub) SurveySample(context.Context) (ublox.SurveySample, error) {
	return ublox.SurveySample{Active: true, DurationSeconds: 5}, nil
}

func (r *surveyReceiverStub) SetFixed(_ context.Context, position ublox.FixedPosition, _ int64) error {
	r.fixed = &position
	return nil
}

func (r *surveyReceiverStub) TimeFix(context.Context) (bool, error) { return true, nil }

type gnssSurveyClient struct {
	client.Client
	objects map[string]*ptp.GnssSurvey
	patches int
	creates int
}

func (c *gnssSurveyClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	c.creates++
	survey := obj.(*ptp.GnssSurvey).DeepCopy()
	if c.objects[survey.Name] != nil {
		return apierrors.NewAlreadyExists(schema.GroupResource{Group: "ptp.openshift.io", Resource: "gnsssurveys"}, survey.Name)
	}
	survey.ResourceVersion = "1"
	c.objects[survey.Name] = survey
	return nil
}

func (c *gnssSurveyClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	for _, s := range c.objects {
		l := list.(*ptp.GnssSurveyList)
		l.Items = append(l.Items, *s.DeepCopy())
	}
	return nil
}

func (c *gnssSurveyClient) Status() client.SubResourceWriter { return gnssSurveyStatusWriter{c: c} }

type gnssSurveyStatusWriter struct {
	client.SubResourceWriter
	c *gnssSurveyClient
}

func (w gnssSurveyStatusWriter) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
	// Ensure the optimistic-lock patch can be serialized with a resource version.
	if _, err := patch.Data(obj); err != nil {
		return err
	}
	survey := obj.(*ptp.GnssSurvey)
	w.c.patches++
	w.c.objects[survey.Name].Status = *survey.Status.DeepCopy()
	return nil
}

func TestGnssSurveyReconcilerNodeBindingAndDeletion(t *testing.T) {
	ctx := context.Background()
	survey := &ptp.GnssSurvey{ObjectMeta: metav1.ObjectMeta{Name: "survey", Namespace: "openshift-ptp", ResourceVersion: "1"},
		Spec: ptp.GnssSurveySpec{NodeName: "worker-0", DeviceName: "gnss0", MinDurationSeconds: 10, MaxDurationSeconds: 20, AccLimitMillimeters: 5}}
	c := &gnssSurveyClient{objects: map[string]*ptp.GnssSurvey{survey.Name: survey}}
	receiver := &surveyReceiverStub{}
	hardware := &surveyHardwareStub{session: gnsssurvey.NewSession(receiver)}
	r := &GnssSurveyReconciler{Client: c, APIReader: c, NodeName: "worker-1", Namespace: survey.Namespace, Hardware: hardware}
	step := func() {
		t.Helper()
		_, err := r.Reconcile(ctx, ctrl.Request{})
		require.NoError(t, err)
	}
	step()
	require.Zero(t, hardware.calls)
	r.NodeName = "worker-0"
	step()
	require.Zero(t, hardware.calls, "persist target before issuing commands")
	step()
	step()
	require.Equal(t, 1, receiver.starts)
	require.Equal(t, "/dev/gnss0", hardware.device)
	require.Equal(t, ptp.GnssSurveyPhaseSurveying, survey.Status.Phase)
	require.Equal(t, int32(50), *survey.Status.ProgressPercent)
	patches := c.patches
	step()
	require.Equal(t, patches, c.patches, "unchanged telemetry must not write status")

	// Legacy parameters never overwrite or replace the existing survey.
	hardware.legacy = &ublox.SurveyInConfig{ObservationTime: 600, AccuracyMeters: 5}
	step()
	require.Zero(t, c.creates)
	require.Equal(t, int64(10), survey.Spec.MinDurationSeconds)
	require.Equal(t, 1, receiver.starts)

	other := &ptp.GnssSurvey{ObjectMeta: metav1.ObjectMeta{Name: "newer", Namespace: survey.Namespace, ResourceVersion: "1",
		CreationTimestamp: metav1.NewTime(time.Unix(2, 0))}, Spec: survey.Spec}
	other.Spec.DeviceName = "/dev/gnss0"
	c.objects[other.Name] = other
	calls := hardware.calls
	step()
	require.Equal(t, calls, hardware.calls, "bind the newest survey before any receiver commands")
	require.Equal(t, ptp.GnssSurveyPhasePending, other.Status.Phase)
	step()
	require.Equal(t, calls+1, hardware.calls, "only the newest survey addresses this receiver")
	require.Equal(t, 2, receiver.starts)
	delete(c.objects, other.Name)
	step()
	require.Equal(t, calls+2, hardware.calls, "deleting the newest selects the older survey")
	require.Equal(t, 3, receiver.starts, "do not adopt measurements started for the deleted survey")
	require.Zero(t, c.creates)

	hardware.legacy = nil
	calls = hardware.calls
	survey.Spec.DeviceName = "gnss1"
	step()
	require.Equal(t, calls, hardware.calls)
	require.Equal(t, "TargetChanged", meta.FindStatusCondition(survey.Status.Conditions, "ReceiverReady").Reason)
	delete(c.objects, survey.Name)
	step()
	require.Equal(t, calls, hardware.calls)
}

func TestLegacySettingsReuseCompletedSurveyAtStartup(t *testing.T) {
	survey := &ptp.GnssSurvey{
		ObjectMeta: metav1.ObjectMeta{Name: "saved-survey", Namespace: "openshift-ptp", ResourceVersion: "1"},
		Spec:       ptp.GnssSurveySpec{NodeName: "worker-0", DeviceName: "gnss0", MinDurationSeconds: 100, MaxDurationSeconds: 200},
		Status: ptp.GnssSurveyStatus{
			Phase:               ptp.GnssSurveyPhaseCompleted,
			Conditions:          []metav1.Condition{{Type: "SurveyTarget", Status: metav1.ConditionTrue, Reason: "Bound", Message: "worker-0:/dev/gnss0"}},
			SurveyedCoordinates: &ptp.GnssSurveyResult{Coordinates: ptp.Coordinates{LatitudeE7: 420000000, LongitudeE7: -710000000}, HeightEllipsoidMillimeters: 15800},
		},
	}
	c := &gnssSurveyClient{objects: map[string]*ptp.GnssSurvey{survey.Name: survey}}
	receiver := &surveyReceiverStub{}
	hardware := &surveyHardwareStub{session: gnsssurvey.NewSession(receiver), legacy: &ublox.SurveyInConfig{ObservationTime: 600, AccuracyMeters: 5}}
	r := &GnssSurveyReconciler{Client: c, APIReader: c, NodeName: survey.Spec.NodeName, Namespace: survey.Namespace, Hardware: hardware}
	_, err := r.Reconcile(context.Background(), ctrl.Request{})
	require.NoError(t, err)
	require.Zero(t, c.creates)
	require.Zero(t, receiver.starts)
	require.Equal(t, &ublox.FixedPosition{LatitudeE7: 420000000, LongitudeE7: -710000000, HeightMillimeters: 15800}, receiver.fixed)
	require.Equal(t, ptp.GnssSurveyPhaseCompleted, survey.Status.Phase)
}

func TestCreateHardwareConfigGnssSurveyWhenMissing(t *testing.T) {
	ctx := context.Background()
	c := &gnssSurveyClient{objects: map[string]*ptp.GnssSurvey{}}
	receiver := &surveyReceiverStub{}
	hardware := &surveyHardwareStub{session: gnsssurvey.NewSession(receiver), legacy: &ublox.SurveyInConfig{ObservationTime: 600, AccuracyMeters: 5}}
	r := &GnssSurveyReconciler{Client: c, APIReader: c, NodeName: "worker-0", Namespace: "openshift-ptp", Hardware: hardware}
	step := func() {
		t.Helper()
		result, err := r.Reconcile(ctx, ctrl.Request{})
		require.NoError(t, err)
		require.Equal(t, surveyPollInterval, result.RequeueAfter)
	}
	step()
	require.Equal(t, 1, c.creates)
	require.Len(t, c.objects, 1)
	require.Zero(t, receiver.starts, "create the CR before issuing hardware commands")
	for name, survey := range c.objects {
		require.True(t, strings.HasPrefix(name, "gnss-hardware-worker-0-"), "unexpected name: %s", name)
		require.Equal(t, r.Namespace, survey.Namespace)
		require.Equal(t, ptp.GnssSurveySpec{NodeName: "worker-0", DeviceName: "/dev/gnss0",
			MinDurationSeconds: 600, MaxDurationSeconds: math.MaxUint32, AccLimitMillimeters: 5000}, survey.Spec)
	}
	step()
	step()
	require.Equal(t, 1, c.creates)
	require.Equal(t, 1, receiver.starts)

	// The same HardwareConfig and receiver path on another node get a separate CR.
	r.NodeName = "worker-1"
	step()
	require.Equal(t, 2, c.creates)
	require.Len(t, c.objects, 2)
	name := hardwareConfigSurveyName("gnss-hardware", "worker-1", "/dev/gnss0")
	require.Contains(t, c.objects, name)
	require.Equal(t, "worker-1", c.objects[name].Spec.NodeName)
}

func TestHardwareConfigSurveyName(t *testing.T) {
	const device = "/dev/gnss0"
	hwConfig := strings.Repeat("gnss-config.", 12) + "config"
	node := strings.Repeat("worker-zone.", 12) + "node"
	name := hardwareConfigSurveyName(hwConfig, node, device)
	require.Empty(t, validation.IsDNS1123Subdomain(name))
	require.True(t, strings.HasPrefix(name, "gnss-config."))
	require.Contains(t, name, "-worker-zone.")
	require.Equal(t, name, hardwareConfigSurveyName(hwConfig, node, device))
	require.NotEqual(t, name, hardwareConfigSurveyName(hwConfig, node, "/dev/gnss1"))
	require.NotEqual(t, name, hardwareConfigSurveyName(hwConfig, node+"2", device))
	require.NotEqual(t, name, hardwareConfigSurveyName(hwConfig+"2", node, device))
}
