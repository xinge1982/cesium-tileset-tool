package road

import (
	"fmt"
	"math"
)

// BarrierSweepProfile supplies the fixed cross-section dimensions in metres.
// Zero values use the subtype defaults.
type BarrierSweepProfile struct {
	Width  float32
	Height float32
}

func barrierSweepProfile(kind string, profiles map[string]BarrierSweepProfile) (BarrierSweepProfile, error) {
	profile := profiles[kind]
	for _, v := range []float32{profile.Width, profile.Height} {
		if v < 0 || math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return BarrierSweepProfile{}, fmt.Errorf("barrierSweeps.%s dimensions must be finite and non-negative", kind)
		}
	}
	var defaults BarrierSweepProfile
	switch kind {
	case "road_curb":
		defaults = BarrierSweepProfile{Width: .13, Height: .15}
	case "concrete_wall":
		defaults = BarrierSweepProfile{Width: .30, Height: 1}
	default:
		return BarrierSweepProfile{}, fmt.Errorf("unsupported barrier sweep subtype %q", kind)
	}
	if profile.Width == 0 {
		profile.Width = defaults.Width
	}
	if profile.Height == 0 {
		profile.Height = defaults.Height
	}
	return profile, nil
}

// BarrierSweepPadding bounds the lateral reach of configured sweeps for database
// partition counts. Road curb miters can extend to four times the section width.
func BarrierSweepPadding(opt RoadModelOptions) (float64, error) {
	for kind := range opt.BarrierSweeps {
		if _, err := barrierSweepProfile(kind, opt.BarrierSweeps); err != nil {
			return 0, err
		}
	}

	var padding float64
	for _, kind := range []string{"road_curb", "concrete_wall"} {
		if opt.WaveSubtypeField != "" && len(opt.WaveSubtypeMapping) > 0 {
			selected := false
			for _, value := range opt.WaveSubtypeMapping {
				if value == kind {
					selected = true
					break
				}
			}
			if !selected {
				continue
			}
		} else if opt.WaveSubtypeField == "" && opt.WaveSubtype != "" && opt.WaveSubtype != kind {
			continue
		}
		profile, err := barrierSweepProfile(kind, opt.BarrierSweeps)
		if err != nil {
			return 0, err
		}
		width := float64(profile.Width)
		if kind == "road_curb" {
			width *= 4
		}
		padding = math.Max(padding, width)
	}
	return padding, nil
}
