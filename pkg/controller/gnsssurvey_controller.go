package controller

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/gnsssurvey"
	ptp "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const surveyPollInterval = 5 * time.Second

// GnssSurveyHardware provides exclusive access to a matching daemon-managed receiver.
type GnssSurveyHardware interface {
	WithGnssSurveyReceiver(context.Context, string, func(context.Context, *gnsssurvey.Session) error) error
}

// GnssSurveyReconciler runs only surveys assigned to the local node.
type GnssSurveyReconciler struct {
	client.Client
	APIReader client.Reader
	NodeName  string
	Hardware  GnssSurveyHardware
}

// +kubebuilder:rbac:groups=ptp.openshift.io,resources=gnsssurveys,verbs=get;list;watch
// +kubebuilder:rbac:groups=ptp.openshift.io,resources=gnsssurveys/status,verbs=get;patch

// Reconcile advances a survey assigned to the current node.
func (r *GnssSurveyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Read the latest spec and persisted checkpoint before issuing any hardware commands.
	survey := &ptp.GnssSurvey{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, survey); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if survey.Spec.NodeName != r.NodeName || !survey.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // deletion never changes receiver mode
	}
	before := survey.DeepCopy()
	result, stepErr := r.reconcileSurvey(ctx, survey)
	if !apiequality.Semantic.DeepEqual(before.Status, survey.Status) {
		if err := r.Status().Patch(ctx, survey, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, errors.Join(stepErr, err)
		}
	}
	return result, stepErr
}

func (r *GnssSurveyReconciler) reconcileSurvey(ctx context.Context, survey *ptp.GnssSurvey) (ctrl.Result, error) {
	device, ok := surveyDevice(survey.Spec.DeviceName)
	if !ok {
		gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "InvalidDevice", "deviceName must be a device basename or a clean path under /dev")
		return ctrl.Result{}, nil
	}
	// Include node and device in the persisted binding so coordinates can never
	// be replayed on a different receiver due to a spec edit.
	target := fmt.Sprintf("%s:%s", survey.Spec.NodeName, device)
	if binding := meta.FindStatusCondition(survey.Status.Conditions, "SurveyTarget"); binding != nil && binding.Message != target {
		gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "TargetChanged", "Create a new GnssSurvey to target a different node or device")
		return ctrl.Result{}, nil
	}
	var surveys ptp.GnssSurveyList
	if err := r.List(ctx, &surveys, client.InNamespace(survey.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for _, other := range surveys.Items {
		otherDevice, valid := surveyDevice(other.Spec.DeviceName)
		if other.Name != survey.Name && other.DeletionTimestamp.IsZero() && other.Spec.NodeName == r.NodeName && valid && otherDevice == device {
			gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "DuplicateTarget", "More than one GnssSurvey targets this receiver")
			return ctrl.Result{RequeueAfter: surveyPollInterval}, nil
		}
	}
	if !meta.IsStatusConditionTrue(survey.Status.Conditions, "SurveyTarget") {
		gnsssurvey.Condition(survey, "SurveyTarget", metav1.ConditionTrue, "Bound", target)
		survey.Status.Phase = ptp.GnssSurveyPhasePending
		return ctrl.Result{RequeueAfter: surveyPollInterval}, nil
	}
	err := r.Hardware.WithGnssSurveyReceiver(ctx, device, func(ctx context.Context, session *gnsssurvey.Session) error {
		return session.Step(ctx, survey)
	})
	if err != nil {
		if errors.Is(err, gnsssurvey.ErrReceiverUnavailable) {
			gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "ReceiverUnavailable", err.Error())
		} else {
			gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "ReceiverError", err.Error())
			return ctrl.Result{}, err
		}
	} else {
		gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionTrue, "ReceiverAvailable", "Receiver is available through the local GPSD monitor")
	}
	return ctrl.Result{RequeueAfter: surveyPollInterval}, nil
}

func surveyDevice(name string) (string, bool) {
	if name == "" || strings.ContainsAny(name, ":\x00\n\r\t ") {
		return "", false
	}
	if !strings.Contains(name, "/") && name != "." && name != ".." {
		return "/dev/" + name, true
	}
	return name, strings.HasPrefix(name, "/dev/") && name == filepath.Clean(name)
}

// SetupWithManager watches spec changes and schedules telemetry polling via requeues.
func (r *GnssSurveyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	isLocal := func(obj client.Object) bool {
		return obj.(*ptp.GnssSurvey).Spec.NodeName == r.NodeName
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&ptp.GnssSurvey{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(e event.CreateEvent) bool { return isLocal(e.Object) },
			UpdateFunc: func(e event.UpdateEvent) bool {
				return isLocal(e.ObjectNew) && e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
			},
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).Complete(r)
}
