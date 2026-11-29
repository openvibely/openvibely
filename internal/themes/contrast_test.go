package themes

import (
	"math"
	"testing"
)

func TestContrastRatio(t *testing.T) {
	tests := []struct {
		name string
		a, b [3]float64
		want float64
	}{
		{"black and white", [3]float64{}, [3]float64{255, 255, 255}, 21},
		{"identical fractional colors", [3]float64{12.5, 80.25, 201.75}, [3]float64{12.5, 80.25, 201.75}, 1},
		// These fixed expectations preserve the historical 0.03928 transfer threshold,
		// including its small discontinuity, and detect rounding of blended channels.
		{"below threshold", [3]float64{10.0163, 10.0163, 10.0163}, [3]float64{}, 1.0608043465064043},
		{"at threshold", [3]float64{10.0164, 10.0164, 10.0164}, [3]float64{}, 1.0608049535603714},
		{"above threshold", [3]float64{10.0165, 10.0165, 10.0165}, [3]float64{}, 1.0607904565779624},
		{"channel weights", [3]float64{10, 20, 30}, [3]float64{}, 1.1317158133612386},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ContrastRatio(tt.a, tt.b)
			if math.Abs(got-tt.want) > 1e-12 {
				t.Errorf("ContrastRatio = %.16g, want %.16g", got, tt.want)
			}
			if reversed := ContrastRatio(tt.b, tt.a); reversed != got {
				t.Errorf("reversed ratio = %.16g, want %.16g", reversed, got)
			}
		})
	}
}
