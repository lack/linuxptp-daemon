package ublox

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSurveySampleUnits(t *testing.T) {
	tim, err := decodeSurveySample([]string{
		"dur 600 meanX 99772435 meanY -507557958 meanZ 371904696 meanV 86339224",
		"obs 601 valid 1 active 0",
	})
	require.NoError(t, err)
	require.Equal(t, SurveySample{DurationSeconds: 600, XMillimeters: 997724350, YMillimeters: -5075579580,
		ZMillimeters: 3719046960, VarianceSquareMillimeters: 86339224, HasPosition: true, Valid: true}, tim)

	_, err = decodeSurveySample([]string{"dur 600 obs 1 valid 1 active 0"})
	require.Error(t, err)
	_, err = decodeSurveySample([]string{"dur 600 meanX 1 meanY 2 meanZ 3 meanV 4294967296 obs 1 valid 1 active 0"})
	require.Error(t, err)
}

func TestSurveyPollsOnSupportedF9TimingProtocols(t *testing.T) {
	for _, version := range []string{ProtoVersion29dot20, ProtoVersion29dot25} {
		t.Run(version, func(t *testing.T) {
			u := &UBlox{broker: newMessageBroker(), protoVersion: version}
			r := u.SurveyReceiver("/dev/ttyGNSS0")
			var calls [][]string
			r.runner.issueFn = func(_ context.Context, cmd Command) (<-chan error, error) {
				calls = append(calls, cmd.Args)
				var lines []string
				switch len(calls) {
				case 1:
					lines = []string{"UBX-TIM-SVIN:", "dur 15 meanX 1 meanY 2 meanZ 3 meanV 81", "obs 15 valid 0 active 1"}
				case 2:
					lines = []string{"UBX-NAV-PVT:", "tAcc 10 nano 0 fixType 5 flags x01 flags2 x0"}
				case 3:
					lines = []string{"UBX-CFG-VALGET:", "version 1 layer 0 position 0", "item CFG-TMODE-MODE/0x20030001 val 2"}
				default:
					return nil, errors.New("failed to poll receiver")
				}
				for _, msg := range ParseMessages(lines) {
					u.broker.Publish(msg)
				}
				return nil, nil
			}

			ctx := context.Background()
			sample, err := r.SurveySample(ctx)
			require.NoError(t, err)
			require.True(t, sample.Active)
			fix, err := r.TimeFix(ctx)
			require.NoError(t, err)
			require.True(t, fix)
			fixed, err := r.FixedMode(ctx)
			require.NoError(t, err)
			require.True(t, fixed)
			_, err = r.SurveySample(ctx)
			require.ErrorContains(t, err, "failed to poll receiver")
			require.Equal(t, [][]string{{"-p", "TIM-SVIN"}, {"-p", "NAV-PVT"}, {"-g", "CFG-TMODE-MODE,0"}, {"-p", "TIM-SVIN"}}, calls)
		})
	}
}

func TestSurveyCommandsRequireValsetACK(t *testing.T) {
	u := &UBlox{broker: newMessageBroker()}
	r := u.SurveyReceiver("/dev/ttyGNSS0")
	var calls [][]string
	var summaries []string
	r.runner.issueFn = func(_ context.Context, cmd Command) (<-chan error, error) {
		calls = append(calls, cmd.Args)
		summaries = append(summaries, cmd.logDescription)
		for _, message := range ParseMessages([]string{
			"UBX-ACK-NAK:", "  NAK to Class x06 (CFG) ID x01 (MSG)",
			"UBX-ACK-ACK:", "  ACK to Class x06 (CFG) ID x8a (VALSET)",
		}) {
			u.broker.Publish(message)
		}
		return nil, nil
	}
	require.NoError(t, r.StartSurvey(context.Background(), 10, 15))
	require.Equal(t, [][]string{{"-c", "06,8a,00,01,00,00,01,00,03,20,00"}, // disable survey
		{"-c", "06,8a,00,01,00,00,10,00,03,40,0a,00,00,00,11,00,03,40,96,00,00,00,01,00,03,20,01"}}, calls)
	require.NoError(t, r.SetFixed(context.Background(), FixedPosition{LatitudeE7: 123, LongitudeE7: -456, HeightMillimeters: -1245}, 30))
	require.Equal(t, []string{"-c", "06,8a,00,01,00,00,02,00,03,20,01,09,00,03,40,7b,00,00,00,0c,00,03,20,00," +
		"0a,00,03,40,38,fe,ff,ff,0d,00,03,20,00,0b,00,03,40,84,ff,ff,ff,0e,00,03,20,ce,0f,00,03,40,1e,00,00,00,01,00,03,20,02"}, calls[2])
	require.Equal(t, []string{
		"UBX-CFG-VALSET (RAM): CFG-TMODE-MODE=0",
		"UBX-CFG-VALSET (RAM): CFG-TMODE-SVIN_MIN_DUR=10, CFG-TMODE-SVIN_ACC_LIMIT=150, CFG-TMODE-MODE=1",
		"UBX-CFG-VALSET (RAM): CFG-TMODE-POS_TYPE=1, CFG-TMODE-LAT=123, CFG-TMODE-LAT_HP=0, " +
			"CFG-TMODE-LON=-456, CFG-TMODE-LON_HP=0, CFG-TMODE-HEIGHT=-124, CFG-TMODE-HEIGHT_HP=-50, " +
			"CFG-TMODE-FIXED_POS_ACC=30, CFG-TMODE-MODE=2",
	}, summaries)
}

func TestSurveyCommandReportsValsetNAK(t *testing.T) {
	u := &UBlox{broker: newMessageBroker()}
	r := u.SurveyReceiver("/dev/ttyGNSS0")
	r.runner.issueFn = func(context.Context, Command) (<-chan error, error) {
		for _, message := range ParseMessages([]string{"UBX-ACK-NAK:", "  NAK to Class x06 (CFG) ID x8a (VALSET)"}) {
			u.broker.Publish(message)
		}
		return nil, nil
	}
	var nak *CommandNAKError
	require.ErrorAs(t, r.StopSurvey(context.Background()), &nak)
	require.Equal(t, 1, nak.Count)
}
