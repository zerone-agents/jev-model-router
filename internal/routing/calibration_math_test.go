package routing

import (
	"math"
	"testing"
)

func TestAdjustedInputTokensRoundingAndSaturation(t *testing.T) {
	for _, tt := range []struct{ input, factor, want int64 }{
		{0, 12500, 0}, {3, 12500, 4}, {4, 12500, 5}, {239896, 12500, 299870},
		{17, 10000, 17}, {17, 40000, 68}, {math.MaxInt64, 10000, math.MaxInt64},
		{math.MaxInt64, 40000, math.MaxInt64}, {math.MaxInt64 / 2, 40000, math.MaxInt64},
		{math.MaxInt64 / 4, 40000, math.MaxInt64 - 3}, {7, 9999, 7}, {7, 40001, 7},
	} {
		if got := adjustInputTokens(tt.input, tt.factor); got != tt.want {
			t.Errorf("%d at %d: got %d want %d", tt.input, tt.factor, got, tt.want)
		}
	}
}
