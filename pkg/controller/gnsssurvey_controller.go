package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/gnsssurvey"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	ptp "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const surveyPollInterval = 5 * time.Second

// GnssSurveyHardware provides exclusive access to a matching daemon-managed receiver.
type GnssSurveyHardware interface {
	WithGnssSurveyReceiver(context.Context, string, func(context.Context, *gnsssurvey.Session) error) error
	HardwareConfigGnssSurvey() (hardwareConfig, device string, config ublox.SurveyInConfig, ok bool)
}

// GnssSurveyReconciler runs only surveys assigned to the local node.
type GnssSurveyReconciler struct {
	client.Client
	APIReader client.Reader
	NodeName  string
	Namespace string
	Hardware  GnssSurveyHardware
}

// +kubebuilder:rbac:groups=ptp.openshift.io,resources=gnsssurveys,verbs=create;get;list;watch
// +kubebuilder:rbac:groups=ptp.openshift.io,resources=gnsssurveys/status,verbs=get;patch

// Reconcile creates missing HardwareConfig surveys and advances the newest survey for each local device.
func (r *GnssSurveyReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	// Read the latest set and its checkpoints directly before selecting any
	// receiver writer or deciding that a legacy survey needs to be created.
	var surveys ptp.GnssSurveyList
	if err := r.APIReader.List(ctx, &surveys, client.InNamespace(r.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	newest := make(map[string]*ptp.GnssSurvey)
	for i := range surveys.Items {
		survey := &surveys.Items[i]
		if survey.Spec.NodeName != r.NodeName || !survey.DeletionTimestamp.IsZero() {
			continue
		}
		device, ok := surveyDevice(survey.Spec.DeviceName)
		if !ok {
			device = survey.Spec.DeviceName // report invalid names without interfering with valid targets
		}
		current := newest[device]
		if current == nil || current.CreationTimestamp.Before(&survey.CreationTimestamp) ||
			(current.CreationTimestamp.Equal(&survey.CreationTimestamp) && current.Name < survey.Name) {
			newest[device] = survey
		}
	}
	stepErr := r.ensureHardwareConfigSurvey(ctx, surveys.Items)
	for _, survey := range newest {
		before := survey.DeepCopy()
		stepErr = errors.Join(stepErr, r.reconcileSurvey(ctx, survey))
		if !apiequality.Semantic.DeepEqual(before.Status, survey.Status) {
			stepErr = errors.Join(stepErr, r.Status().Patch(ctx, survey, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
		}
	}
	return ctrl.Result{RequeueAfter: surveyPollInterval}, stepErr
}

func (r *GnssSurveyReconciler) ensureHardwareConfigSurvey(ctx context.Context, surveys []ptp.GnssSurvey) error {
	hwConfig, name, config, ok := r.Hardware.HardwareConfigGnssSurvey()
	if !ok {
		return nil
	}
	device, ok := surveyDevice(name)
	if !ok {
		return fmt.Errorf("cannot create survey from HardwareConfig %q: invalid GNSS device name %q", hwConfig, name)
	}
	for i := range surveys {
		if other, valid := surveyDevice(surveys[i].Spec.DeviceName); valid && other == device && surveys[i].Spec.NodeName == r.NodeName {
			// An existing resource is authoritative. Wait for terminating resources to disappear before recreating one.
			return nil
		}
	}
	duration, accuracy := int64(config.ObservationTime), int64(config.AccuracyMeters)
	if accuracy < 0 || accuracy > math.MaxUint32/10000 || !ublox.SupportsSurveyParameters(duration, accuracy*1000) {
		return fmt.Errorf("cannot create survey from HardwareConfig %q for %s: parameters exceed receiver range", hwConfig, device)
	}
	survey := &ptp.GnssSurvey{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: hardwareConfigSurveyName(hwConfig, r.NodeName, device)},
		Spec: ptp.GnssSurveySpec{
			NodeName: r.NodeName, DeviceName: device, MinDurationSeconds: duration, AccLimitMillimeters: accuracy * 1000,
			// Legacy HardwareConfig set the receiver's minimum duration, not a hard timeout.
			MaxDurationSeconds: math.MaxUint32,
		},
	}
	if err := r.Create(ctx, survey); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create GnssSurvey from HardwareConfig %q for %s: %w", hwConfig, device, err)
	}
	return nil
}

func hardwareConfigSurveyName(hwConfig, node, device string) string {
	// Hash the full identity to distinguish devices and ambiguous or truncated
	// prefixes. The name stays stable across retries and overlapping daemon pods.
	key := sha256.Sum256([]byte(hwConfig + "\x00" + node + "\x00" + device))
	const hashBytes = 10
	const budget = validation.DNS1123SubdomainMaxLength - 2*hashBytes - 2 // two separators
	if len(hwConfig)+len(node) > budget {
		// Keep a readable prefix of both names; let a long name use space the
		// other does not need. Trim separators if a cut lands on one.
		hwLen := min(len(hwConfig), budget-min(len(node), budget/2))
		hwConfig = strings.TrimRight(hwConfig[:hwLen], "-.")
		node = strings.TrimRight(node[:min(len(node), budget-hwLen)], "-.")
	}
	return fmt.Sprintf("%s-%s-%x", hwConfig, node, key[:hashBytes])
}

func (r *GnssSurveyReconciler) reconcileSurvey(ctx context.Context, survey *ptp.GnssSurvey) error {
	device, ok := surveyDevice(survey.Spec.DeviceName)
	if !ok {
		gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "InvalidDevice", "deviceName must be a device basename or a clean path under /dev")
		return nil
	}
	// Include node and device in the persisted binding so coordinates can never
	// be replayed on a different receiver due to a spec edit.
	target := fmt.Sprintf("%s:%s", survey.Spec.NodeName, device)
	if binding := meta.FindStatusCondition(survey.Status.Conditions, "SurveyTarget"); binding != nil && binding.Message != target {
		gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "TargetChanged", "Create a new GnssSurvey to target a different node or device")
		return nil
	}
	if !meta.IsStatusConditionTrue(survey.Status.Conditions, "SurveyTarget") {
		gnsssurvey.Condition(survey, "SurveyTarget", metav1.ConditionTrue, "Bound", target)
		survey.Status.Phase = ptp.GnssSurveyPhasePending
		return nil
	}
	err := r.Hardware.WithGnssSurveyReceiver(ctx, device, func(ctx context.Context, session *gnsssurvey.Session) error {
		return session.Step(ctx, survey)
	})
	if err != nil {
		if errors.Is(err, gnsssurvey.ErrReceiverUnavailable) {
			gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "ReceiverUnavailable", err.Error())
		} else {
			gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionFalse, "ReceiverError", err.Error())
			return err
		}
	} else {
		gnsssurvey.Condition(survey, "ReceiverReady", metav1.ConditionTrue, "ReceiverAvailable", "Receiver is available through the local GPSD monitor")
	}
	return nil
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
	// One queue key for the node serializes handoffs between surveys. Seed it
	// even on an empty cluster to discover legacy settings as profiles start.
	return ctrl.NewControllerManagedBy(mgr).Named("gnsssurvey").
		WatchesRawSource(source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[ctrl.Request]) error {
			queue.Add(ctrl.Request{})
			return nil
		})).Watches(&ptp.GnssSurvey{}, handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []ctrl.Request {
		return []ctrl.Request{{}}
	}), builder.WithPredicates(predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isLocal(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return (isLocal(e.ObjectOld) || isLocal(e.ObjectNew)) && (e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
				e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero())
		},
		DeleteFunc: func(e event.DeleteEvent) bool { return isLocal(e.Object) },
	})).Complete(r)
}
