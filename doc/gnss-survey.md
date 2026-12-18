# Manage a GNSS receiver with `GnssSurvey`

The GnssSurvey and HardwareConfig controllers both run when `--use-controller`
is enabled (the default), with either file-based or controller-managed PTP
profiles. Install the `ptp.openshift.io/v2alpha1` GnssSurvey CRD from ptp-operator
before starting the daemon in either controller mode. The daemon service account needs
`create/get/list/watch` on `gnsssurveys` and `get/patch` on `gnsssurveys/status` in its PTP
namespace. These rules are in `deploy/02-rbac.yaml` for standalone deployments;
operator-managed deployments need the equivalent operator-managed RBAC.

The target node must already have a PTP profile running GPSD for a u-blox timing
receiver with CFG-TMODE support. Use the GPSD device name (`gnss0` and
`/dev/gnss0` are equivalent). The controller requires a single configured GPSD
process on the node. Remove plugin or initialization commands that change the
receiver's time mode. Once the controller binds a resource to a node/device,
use a new resource to target a different node/device.

If an active `HardwareConfig` specifies `gnssConfig.init.survey` with a positive
observation time, the daemon creates a `GnssSurvey` for the resolved node and
device only when no survey exists for that target. The generated name includes
the HardwareConfig and node names plus a stable suffix that distinguishes
receivers. An existing survey keeps its name. The daemon uses the HardwareConfig
observation time as the minimum duration and converts the accuracy from meters
to millimeters.
The generated survey has the largest supported timeout because the legacy
commands did not enforce a timeout. Existing surveys aren't changed by edits to
the legacy settings; edit the `GnssSurvey` directly. If more than one resource
targets the same node/device, only the newest is reconciled (ties go to the
lexicographically greatest name).

```yaml
apiVersion: ptp.openshift.io/v2alpha1
kind: GnssSurvey
metadata:
  name: worker-0-gnss0
  namespace: openshift-ptp
spec:
  nodeName: worker-0
  deviceName: gnss0
  minDurationSeconds: 86400
  accLimitMillimeters: 2000
  maxDurationSeconds: 129600
```

The daemon polls TIM-SVIN for elapsed time, progress, and the receiver's result
on both supported u-blox F9 TIM protocol versions (29.20 and 29.25). While the
survey is running, `status.currentEstimate` shows the latest usable position and
variance. It is preliminary and is never used to program fixed mode.

The daemon saves the result to `status.surveyedCoordinates` before programming
fixed mode, then checks NAV-PVT for a time-only fix. The saved result is replayed
when the receiver comes back after a reboot. Latitude and longitude in status
are degrees × 10⁷; ellipsoid height and ECEF are in millimeters; variance is in
mm². TIM-SVIN reports ECEF in whole centimeters, so those ECEF values appear in
status as multiples of 10 mm.

If the survey exceeds its time budget, the daemon checkpoints the best available
estimate, marks the survey `Failed`, and disables survey mode. To accept that
estimate, raise `accLimitMillimeters` so its square covers the reported
`varianceSquareMillimeters`. The estimate must also meet the minimum duration.

To start over, create a new `GnssSurvey` with a different name for the same node
and device. The new object takes over the receiver and uses its own duration
and accuracy settings. The previous object retains its status and any saved
result.

Deleting a survey discards its saved result but does not itself stop or reset
the receiver. The next newest survey takes over if one exists. If there are no
surveys left and `HardwareConfig` still requests a survey, the controller creates
a new one. To remove the last survey without recreating it, clear the
`HardwareConfig` observation time first.

To bypass the survey, set `spec.manualCoordinates` with `latitudeE7`,
`longitudeE7`, and `heightEllipsoidMillimeters`. The phase becomes `ManualFixed`
after the receiver confirms a time-only fix. Removing the override starts a new
automatic survey.
