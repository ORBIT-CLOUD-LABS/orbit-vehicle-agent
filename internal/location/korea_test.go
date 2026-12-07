package location

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSouthKorea_Contains(t *testing.T) {
	tests := []struct {
		name  string
		point Coordinates
		want  bool
	}{
		{name: "seoul", point: Coordinates{Latitude: 37.56, Longitude: 126.97}, want: true},
		{name: "daejeon", point: Coordinates{Latitude: 36.35, Longitude: 127.38}, want: true},
		{name: "busan", point: Coordinates{Latitude: 35.18, Longitude: 129.07}, want: true},
		{name: "gangneung", point: Coordinates{Latitude: 37.75, Longitude: 128.88}, want: true},
		{name: "jeju", point: Coordinates{Latitude: 33.50, Longitude: 126.53}, want: true},
		{name: "east sea", point: Coordinates{Latitude: 37.50, Longitude: 130.00}, want: false},
		{name: "yellow sea", point: Coordinates{Latitude: 36.00, Longitude: 125.50}, want: false},
		{name: "korea strait", point: Coordinates{Latitude: 34.00, Longitude: 128.00}, want: false},
		{name: "kaesong", point: Coordinates{Latitude: 37.97, Longitude: 126.55}, want: false},
		{name: "north of dmz west", point: Coordinates{Latitude: 38.04, Longitude: 126.81}, want: false},
		{name: "north of dmz east", point: Coordinates{Latitude: 38.34, Longitude: 128.12}, want: false},
		{name: "pyongyang", point: Coordinates{Latitude: 39.02, Longitude: 125.75}, want: false},
		{name: "tsushima", point: Coordinates{Latitude: 34.40, Longitude: 129.30}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, southKorea.contains(tt.point))
		})
	}
}
