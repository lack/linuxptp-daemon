# Manage a GNSS receiver with `GnssSurvey`

The GnssSurvey and HardwareConfig controllers both run when `--use-controller`
is enabled (the default), with either file-based or controller-managed PTP
profiles. Install the `ptp.openshift.io/v2alpha1` GnssSurvey CRD from ptp-operator
before starting the daemon in either controller mode. The daemon service account needs
`get/list/watch` on `gnsssurveys` and `get/patch` on `gnsssurveys/status` in its PTP
namespace. These rules are in `deploy/02-rbac.yaml` for standalone deployments;
operator-managed deployments need the equivalent operator-managed RBAC.

The target node must already have a PTP profile running GPSD for a u-blox timing
receiver with CFG-TMODE support. Use the GPSD device name (`gnss0` and
`/dev/gnss0` are equivalent). Use one resource per receiver; this controller
requires a single configured GPSD process on the node. Disable any legacy
HardwareConfig `gnssConfig.init.survey` and remove plugin or initialization
commands that change the receiver's time mode. Once the controller binds a
resource to a node/device, use a new resource to target a different node/device.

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
on both supported u-blox F9 TIM protocol versions (29.20 and 29.25). It saves the
result to status before programming fixed mode, then checks NAV-PVT for a
time-only fix. The saved result is replayed when the receiver comes back after
a reboot. Latitude and longitude in status are degrees × 10⁷; ellipsoid height
and ECEF are in millimeters; variance is in mm².

If the survey exceeds its time budget, the daemon checkpoints the best available
estimate, marks the survey `Failed`, and disables survey mode. To accept that
estimate, raise `accLimitMillimeters` so its square covers the reported
`varianceSquareMillimeters`. The estimate must also meet the minimum duration.
To start over, create a new `GnssSurvey` with a different name for the same node
and device. The new object takes over the receiver and uses its own duration
and accuracy settings. The previous object retains its status and any saved
result. Deleting an object discards that saved result but does not itself stop
or reset the receiver.

To bypass the survey, set `spec.manualCoordinates` with `latitudeE7`,
`longitudeE7`, and `heightEllipsoidMillimeters`. The phase becomes `ManualFixed`
after the receiver confirms a time-only fix. Removing the override starts a new
automatic survey.
