package controller

import (
	"context"
	"testing"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/gnsssurvey"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	ptp "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type surveyHardwareStub struct {
	calls   int
	device  string
	session *gnsssurvey.Session
}

func (h *surveyHardwareStub) WithGnssSurveyReceiver(ctx context.Context, device string, fn func(context.Context, *gnsssurvey.Session) error) error {
	h.calls++
	h.device = device
	return fn(ctx, h.session)
}

type surveyReceiverStub struct {
	gnsssurvey.Receiver
	starts int
}

func (r *surveyReceiverStub) StartSurvey(context.Context, int64, int64) error { r.starts++; return nil }
func (r *surveyReceiverStub) SurveySample(context.Context) (ublox.SurveySample, error) {
	return ublox.SurveySample{Active: true, DurationSeconds: 5}, nil
}

type gnssSurveyClient struct {
	client.Client
	objects map[string]*ptp.GnssSurvey
	patches int
}

func (c *gnssSurveyClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if survey := c.objects[key.Name]; survey != nil {
		survey.DeepCopyInto(obj.(*ptp.GnssSurvey))
		return nil
	}
	return apierrors.NewNotFound(schema.GroupResource{Group: "ptp.openshift.io", Resource: "gnsssurveys"}, key.Name)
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
	r := &GnssSurveyReconciler{Client: c, APIReader: c, NodeName: "worker-1", Hardware: hardware}
	key := client.ObjectKeyFromObject(survey)
	step := func() {
		t.Helper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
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

	other := &ptp.GnssSurvey{ObjectMeta: metav1.ObjectMeta{Name: "duplicate", Namespace: key.Namespace}, Spec: survey.Spec}
	other.Spec.DeviceName = "/dev/gnss0"
	c.objects[other.Name] = other
	calls := hardware.calls
	step()
	require.Equal(t, calls, hardware.calls)
	require.Equal(t, "DuplicateTarget", meta.FindStatusCondition(survey.Status.Conditions, "ReceiverReady").Reason)

	survey.Spec.DeviceName = "gnss1"
	step()
	require.Equal(t, calls, hardware.calls)
	require.Equal(t, "TargetChanged", meta.FindStatusCondition(survey.Status.Conditions, "ReceiverReady").Reason)
	delete(c.objects, survey.Name)
	step()
	require.Equal(t, calls, hardware.calls)
}
