package location

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDestination(t *testing.T) {
	from := Coordinates{Latitude: 37.56, Longitude: 126.97}
	tests := []struct {
		name    string
		heading float64
		check   func(t *testing.T, to Coordinates)
	}{
		{name: "north", heading: 0, check: func(t *testing.T, to Coordinates) {
			assert.Greater(t, to.Latitude, from.Latitude)
			assert.InDelta(t, from.Longitude, to.Longitude, 1e-9)
		}},
		{name: "east", heading: math.Pi / 2, check: func(t *testing.T, to Coordinates) {
			assert.Greater(t, to.Longitude, from.Longitude)
		}},
		{name: "south", heading: math.Pi, check: func(t *testing.T, to Coordinates) {
			assert.Less(t, to.Latitude, from.Latitude)
			assert.InDelta(t, from.Longitude, to.Longitude, 1e-9)
		}},
		{name: "west", heading: 3 * math.Pi / 2, check: func(t *testing.T, to Coordinates) {
			assert.Less(t, to.Longitude, from.Longitude)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			to := destination(from, tt.heading, 5)
			assert.InDelta(t, 5, distanceKM(from, to), 1e-6)
			tt.check(t, to)
		})
	}
}
