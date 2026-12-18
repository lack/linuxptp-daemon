package ublox

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

const (
	navPVTType  MessageType = "UBX-NAV-PVT"
	valGetType  MessageType = "UBX-CFG-VALGET"
	timeModeKey             = "CFG-TMODE-MODE"

	// UBX-CFG-VALSET key IDs from the u-blox F9 TIM Interface Descriptions,
	// "CFG-TMODE: Time mode configuration":
	//   Protocol 29.20: UBX-21048598 R01, section 5.9.26, table 61.
	//   Protocol 29.25: UBXDOC-963802114-13231 R01, section 5.9.23, table 64.
	// The keys and value encodings below are identical in both versions.
	cfgTimeMode       uint32 = 0x20030001
	cfgPositionType   uint32 = 0x20030002
	cfgLatitude       uint32 = 0x40030009
	cfgLongitude      uint32 = 0x4003000a
	cfgHeight         uint32 = 0x4003000b
	cfgLatitudeHP     uint32 = 0x2003000c
	cfgLongitudeHP    uint32 = 0x2003000d
	cfgHeightHP       uint32 = 0x2003000e
	cfgFixedAccuracy  uint32 = 0x4003000f
	cfgSurveyDuration uint32 = 0x40030010
	cfgSurveyAccuracy uint32 = 0x40030011
)

var cfgTimeModeKeyNames = map[uint32]string{
	cfgTimeMode:       timeModeKey,
	cfgPositionType:   "CFG-TMODE-POS_TYPE",
	cfgLatitude:       "CFG-TMODE-LAT",
	cfgLongitude:      "CFG-TMODE-LON",
	cfgHeight:         "CFG-TMODE-HEIGHT",
	cfgLatitudeHP:     "CFG-TMODE-LAT_HP",
	cfgLongitudeHP:    "CFG-TMODE-LON_HP",
	cfgHeightHP:       "CFG-TMODE-HEIGHT_HP",
	cfgFixedAccuracy:  "CFG-TMODE-FIXED_POS_ACC",
	cfgSurveyDuration: "CFG-TMODE-SVIN_MIN_DUR",
	cfgSurveyAccuracy: "CFG-TMODE-SVIN_ACC_LIMIT",
}

// SurveySample represents TIM-SVIN telemetry in API units.
type SurveySample struct {
	DurationSeconds                          int64
	XMillimeters, YMillimeters, ZMillimeters int64
	VarianceSquareMillimeters                int64
	HasPosition, Valid, Active               bool
}

// FixedPosition is the position to program into the receiver, in API units.
type FixedPosition struct {
	LatitudeE7, LongitudeE7, HeightMillimeters int64
}

// SurveyReceiver uses the existing GPSD receiver and message broker, never the
// serial device directly. The caller must serialize its use and retire it with
// the GPSD monitor. Only use it with a single device attached to GPSD.
type SurveyReceiver struct {
	runner *CommandRunner
}

// SurveyReceiver creates a command path for the device already managed by GPSD.
func (u *UBlox) SurveyReceiver(device string) *SurveyReceiver {
	return &SurveyReceiver{runner: &CommandRunner{
		protoVersion: u.protoVersion, receiver: u, gpsdSource: "localhost:2947:" + device,
		ackFilter: isValsetAck,
	}}
}

func isValsetAck(msg Message) bool {
	switch ack := msg.Payload.(type) {
	case AckAck:
		return ack.ClassID == 0x06 && ack.MessageID == 0x8a
	case AckNak:
		return ack.ClassID == 0x06 && ack.MessageID == 0x8a
	default:
		return false
	}
}

// SupportsSurveyParameters checks the CFG-TMODE U4 register ranges. The
// accuracy register is expressed in tenths of a millimeter.
func SupportsSurveyParameters(duration, accuracy int64) bool {
	return duration > 0 && duration <= math.MaxUint32 && accuracy >= 0 && accuracy <= math.MaxUint32/10
}

// StartSurvey clears the previous survey and starts a new one.
func (r *SurveyReceiver) StartSurvey(ctx context.Context, duration, accuracy int64) error {
	if !SupportsSurveyParameters(duration, accuracy) {
		return errors.New("survey parameters exceed receiver range")
	}
	// An explicit transition out of survey mode is needed for resurvey.
	if err := r.StopSurvey(ctx); err != nil {
		return err
	}
	return r.setRAM(ctx, configValue{cfgSurveyDuration, duration},
		configValue{cfgSurveyAccuracy, accuracy * 10}, configValue{cfgTimeMode, 1})
}

// StopSurvey disables the receiver's time mode.
func (r *SurveyReceiver) StopSurvey(ctx context.Context) error {
	return r.setRAM(ctx, configValue{cfgTimeMode, 0})
}

// SetFixed applies geodetic coordinates and enters fixed time mode.
func (r *SurveyReceiver) SetFixed(ctx context.Context, p FixedPosition, accuracyTenthsMM int64) error {
	if p.HeightMillimeters/10 < math.MinInt32 || p.HeightMillimeters/10 > math.MaxInt32 ||
		accuracyTenthsMM < 0 || accuracyTenthsMM > math.MaxUint32 {
		return errors.New("fixed position exceeds receiver range")
	}
	return r.setRAM(ctx,
		configValue{cfgPositionType, 1}, // LLH rather than ECEF
		configValue{cfgLatitude, p.LatitudeE7}, configValue{cfgLatitudeHP, 0},
		configValue{cfgLongitude, p.LongitudeE7}, configValue{cfgLongitudeHP, 0},
		configValue{cfgHeight, p.HeightMillimeters / 10}, configValue{cfgHeightHP, (p.HeightMillimeters % 10) * 10},
		configValue{cfgFixedAccuracy, accuracyTenthsMM}, configValue{cfgTimeMode, 2})
}

type configValue struct {
	key   uint32
	value int64
}

func (r *SurveyReceiver) setRAM(ctx context.Context, items ...configValue) error {
	// Explicitly send one atomic VALSET; ubxtool versions differ in whether
	// multiple -z options produce one packet or one packet per key.
	// -c takes class, ID and payload; ubxtool supplies length and checksum.
	data := []byte{0x06, 0x8a, 0, 1, 0, 0} // version 0; RAM only
	settings := make([]string, 0, len(items))
	for _, item := range items {
		settings = append(settings, fmt.Sprintf("%s=%d", cfgTimeModeKeyNames[item.key], item.value))
		data = binary.LittleEndian.AppendUint32(data, item.key)
		if item.key>>28 == 2 { // key size ID 2 is a one-byte value
			data = append(data, byte(item.value))
		} else { // all remaining CFG-TMODE keys used here are four bytes
			data = binary.LittleEndian.AppendUint32(data, uint32(item.value))
		}
	}
	hex := make([]string, 0, len(data))
	for _, b := range data {
		hex = append(hex, fmt.Sprintf("%02x", b))
	}
	_, err := r.runner.runContext(ctx, Command{
		Args:           []string{"-c", strings.Join(hex, ",")},
		logDescription: "UBX-CFG-VALSET (RAM): " + strings.Join(settings, ", "),
	})
	return err
}

// SurveySample polls TIM-SVIN (0x0d 0x04). Both supported F9 TIM protocols
// (29.20 and 29.25) document this report, not NAV-SVIN (0x01 0x3b).
func (r *SurveyReceiver) SurveySample(ctx context.Context) (SurveySample, error) {
	msg, err := r.runner.pollContext(ctx, Command{Args: []string{"-p", surveyInPollType}}, TimSvinType)
	if err != nil {
		return SurveySample{}, err
	}
	return decodeSurveySample(msg.Raw)
}

func decodeSurveySample(lines []string) (SurveySample, error) {
	duration, durOK := fieldUint64Value(lines, "dur")
	obs, obsOK := fieldUint64Value(lines, "obs")
	valid, validOK := fieldValue(lines, "valid")
	active, activeOK := fieldValue(lines, "active")
	if !durOK || duration > math.MaxUint32 || !obsOK || obs > math.MaxUint32 || !validOK || !activeOK ||
		!isSurveyFlag(valid) || !isSurveyFlag(active) {
		return SurveySample{}, errors.New("incomplete or invalid TIM-SVIN telemetry")
	}
	s := SurveySample{DurationSeconds: int64(duration), Valid: fieldBool(lines, "valid"), Active: fieldBool(lines, "active")}
	if obs == 0 && !s.Valid {
		return s, nil
	}
	coords := [...]*int64{&s.XMillimeters, &s.YMillimeters, &s.ZMillimeters}
	for i, axis := range [...]string{"X", "Y", "Z"} {
		cm := fieldInt64(lines, "mean"+axis, math.MaxInt64)
		if cm < math.MinInt32 || cm > math.MaxInt32 {
			return SurveySample{}, fmt.Errorf("invalid TIM-SVIN coordinate %s", axis)
		}
		*coords[i] = cm * 10
	}
	// TIM-SVIN meanV is a U4 variance in square millimeters, not an accuracy radius.
	variance, ok := fieldUint64Value(lines, "meanV")
	if !ok || variance > math.MaxUint32 {
		return SurveySample{}, errors.New("invalid TIM-SVIN variance")
	}
	s.HasPosition, s.VarianceSquareMillimeters = true, int64(variance)
	return s, nil
}

func isSurveyFlag(value string) bool {
	return value == "0" || value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "false")
}

// FixedMode reports the receiver's current RAM time mode, independently of fix availability.
func (r *SurveyReceiver) FixedMode(ctx context.Context) (bool, error) {
	msg, err := r.runner.pollContext(ctx, Command{Args: []string{"-g", timeModeKey + ",0"}}, valGetType)
	if err != nil {
		return false, err
	}
	for _, line := range msg.Raw {
		if strings.Contains(line, "item "+timeModeKey+"/") {
			mode := fieldInt64([]string{line}, "val", -1)
			if mode >= 0 && mode <= 2 {
				return mode == 2, nil
			}
		}
	}
	return false, errors.New("missing or invalid CFG-TMODE-MODE")
}

// TimeFix checks for a time-only fix via NAV-PVT.
func (r *SurveyReceiver) TimeFix(ctx context.Context) (bool, error) {
	msg, err := r.runner.pollContext(ctx, Command{Args: []string{"-p", "NAV-PVT"}}, navPVTType)
	if err != nil {
		return false, err
	}
	fix := fieldInt64(msg.Raw, "fixType", -1)
	if fix < 0 || fix > 5 {
		return false, errors.New("missing or invalid NAV-PVT fixType")
	}
	return fix == 5, nil
}
