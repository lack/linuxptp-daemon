package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/gnsssurvey"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
)

// WithGnssSurveyReceiver runs one step against the active GPSD monitor. Profile
// retirement cancels receiver commands and waits for them before replacing GPSD.
func (dn *Daemon) WithGnssSurveyReceiver(ctx context.Context, device string, fn func(context.Context, *gnsssurvey.Session) error) error {
	if !dn.applyMu.TryLock() {
		return fmt.Errorf("%w: PTP profile is changing", gnsssurvey.ErrReceiverUnavailable)
	}
	if dn.retiring != nil {
		dn.applyMu.Unlock()
		return fmt.Errorf("%w: previous PTP profile is retiring", gnsssurvey.ErrReceiverUnavailable)
	}
	processes := dn.processManager.findProcessesByName(event.GpsdProcessName)
	dn.applyMu.Unlock()
	if len(processes) != 1 {
		return fmt.Errorf("%w: exactly one GPSD process must be configured", gnsssurvey.ErrReceiverUnavailable)
	}
	gpsd, ok := processes[0].(*GPSD)
	if !ok || filepath.Clean(gpsd.SerialPort()) != device {
		return fmt.Errorf("%w: GPSD is not configured for %s", gnsssurvey.ErrReceiverUnavailable, device)
	}
	if cfg := gpsd.gnssInitConfig; cfg != nil {
		if cfg.SurveyIn != nil && cfg.SurveyIn.ObservationTime > 0 {
			return fmt.Errorf("%w: disable the legacy HardwareConfig survey for %s", gnsssurvey.ErrReceiverUnavailable, device)
		}
		for _, command := range cfg.ExtraCommands {
			for _, arg := range command.Args {
				if strings.HasPrefix(arg, "CFG-TMODE") || strings.HasPrefix(arg, "SURVEYIN") {
					return fmt.Errorf("%w: remove conflicting HardwareConfig time-mode commands for %s", gnsssurvey.ErrReceiverUnavailable, device)
				}
			}
		}
	}

	gpsd.surveyMu.Lock()
	defer gpsd.surveyMu.Unlock()
	gpsd.execMutex.RLock()
	running, monitorCtx := gpsd.state == process.Running, gpsd.monitorCtx
	gpsd.execMutex.RUnlock()
	if !running || gpsd.surveyReceiver == nil || monitorCtx.Err() != nil {
		return fmt.Errorf("%w: GPSD monitor is not running", gnsssurvey.ErrReceiverUnavailable)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(monitorCtx, cancel)
	defer stop()
	if monitorCtx.Err() != nil {
		return monitorCtx.Err()
	}
	if gpsd.surveySession == nil {
		gpsd.surveySession = gnsssurvey.NewSession(gpsd.surveyReceiver)
	}
	return fn(ctx, gpsd.surveySession)
}
