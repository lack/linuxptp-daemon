package dpll

import (
	"math"
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/stretchr/testify/require"
)

func TestLinearHoldoverModelUnitsAndRounding(t *testing.T) {
	t.Parallel()
	model, err := NewLinearHoldoverModel(100, 100*time.Second)
	require.NoError(t, err)
	for _, sample := range []struct {
		elapsed time.Duration
		offset  int64
	}{
		{0, 0}, {1499 * time.Millisecond, 1}, {1500 * time.Millisecond, 2},
		{100 * time.Second, 100}, {100100 * time.Millisecond, 100}, {101 * time.Second, 101},
	} {
		offset, estimateErr := model.Estimate(sample.elapsed)
		require.NoError(t, estimateErr)
		require.Equal(t, sample.offset, offset)
	}
}

func TestLegacyTBCUsesSharedHoldoverModel(t *testing.T) {
	called := make(chan struct{}, 1)
	finished := make(chan struct{})
	dpll := &DpllConfig{
		LocalHoldoverTimeout:   10,
		LocalMaxHoldoverOffSet: 100,
		MaxInSpecOffset:        50,
		dependsOn:              []event.EventSource{event.PTP4l},
		onHoldover:             true,
		holdoverCloseCh:        make(chan bool),
		processConfig: config.ProcessConfig{
			ClockType: event.TBC, ConfigName: "ptp4l.0.config", EventChannel: make(chan event.Event, 8),
		},
	}
	dpll.holdoverModel = holdoverModelFunc(func(elapsed time.Duration) (int64, error) {
		require.Greater(t, elapsed, time.Duration(0))
		called <- struct{}{}
		return 25, nil
	})
	go func() {
		dpll.holdover()
		close(finished)
	}()
	select {
	case <-called:
	case <-time.After(3 * time.Second):
		t.Fatal("T-BC holdover did not evaluate the shared model")
	}
	dpll.holdoverCloseCh <- true
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("T-BC holdover did not stop")
	}
	require.Equal(t, int64(25), dpll.PhaseOffset())
}

func TestLinearHoldoverModelInvalidInputs(t *testing.T) {
	t.Parallel()
	for _, sample := range []struct {
		maxOffset uint64
		timeout   time.Duration
	}{{0, time.Second}, {100, 0}, {100, -time.Second}} {
		_, err := NewLinearHoldoverModel(sample.maxOffset, sample.timeout)
		require.Error(t, err)
	}
	model, err := NewLinearHoldoverModel(math.MaxUint64, time.Nanosecond)
	require.NoError(t, err)
	_, err = model.Estimate(time.Second)
	require.Error(t, err)
	_, err = model.Estimate(-time.Second)
	require.Error(t, err)
}
