package location

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRoam_StartsInsideSouthKoreaPerVehicle(t *testing.T) {
	startedAt := time.Unix(0, 0)
	first, ok := NewRoam(90, "car-0001", startedAt).Locate(startedAt)
	require.True(t, ok)
	assert.True(t, southKorea.contains(first))

	same, _ := NewRoam(90, "car-0001", startedAt.Add(time.Hour)).Locate(startedAt.Add(time.Hour))
	other, _ := NewRoam(90, "car-0002", startedAt).Locate(startedAt)
	assert.Equal(t, first, same)
	assert.NotEqual(t, first, other)
}

func TestRoam_StartsSpreadAcrossSouthKorea(t *testing.T) {
	startedAt := time.Unix(0, 0)
	minLatitude, maxLatitude := math.Inf(1), math.Inf(-1)
	minLongitude, maxLongitude := math.Inf(1), math.Inf(-1)
	for i := range 200 {
		start, _ := NewRoam(90, fmt.Sprintf("car-%04d", i), startedAt).Locate(startedAt)
		minLatitude, maxLatitude = min(minLatitude, start.Latitude), max(maxLatitude, start.Latitude)
		minLongitude, maxLongitude = min(minLongitude, start.Longitude), max(maxLongitude, start.Longitude)
	}
	assert.Greater(t, maxLatitude-minLatitude, 3.0)
	assert.Greater(t, maxLongitude-minLongitude, 2.5)
}

func TestRoam_LocateMovesAtSpeed(t *testing.T) {
	startedAt := time.Unix(0, 0)
	roam := NewRoam(90, "car-0001", startedAt)
	start, _ := roam.Locate(startedAt)

	// 30초에 90km/h면 0.75km이고, roamStepKM보다 짧아 직선으로 간다.
	moved, ok := roam.Locate(startedAt.Add(30 * time.Second))
	require.True(t, ok)
	assert.InDelta(t, 0.75, distanceKM(start, moved), 0.001)

	// 이동한 경로 길이는 10분에 15km이고, 방향을 틀므로 직선거리는 그보다 길 수 없다.
	later, _ := roam.Locate(startedAt.Add(10*time.Minute + 30*time.Second))
	assert.LessOrEqual(t, distanceKM(moved, later), 15.0+1e-9)
	assert.Greater(t, distanceKM(moved, later), 0.0)
}

func TestRoam_LocateDoesNotMoveBackInTime(t *testing.T) {
	startedAt := time.Unix(0, 0)
	roam := NewRoam(90, "car-0001", startedAt)
	moved, _ := roam.Locate(startedAt.Add(time.Minute))

	before, _ := roam.Locate(startedAt)
	again, _ := roam.Locate(startedAt.Add(time.Minute))
	assert.Equal(t, moved, before)
	assert.Equal(t, moved, again)
}

func TestRoam_LocateCapsTravelPerCall(t *testing.T) {
	startedAt := time.Unix(0, 0)
	// 1e18km/h로 1시간이면 1km씩 빼도 남은 거리가 줄지 않아, 상한이 없으면 끝나지 않는다.
	roam := NewRoam(1e18, "car-0001", startedAt)

	got, ok := roam.Locate(startedAt.Add(time.Hour))
	require.True(t, ok)
	assert.True(t, southKorea.contains(got))
}

func TestRoam_LocateStaysInsideSouthKorea(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
	}{
		{name: "frequent check-ins", interval: 30 * time.Second},
		{name: "sparse check-ins", interval: 2 * time.Hour},
	}
	startedAt := time.Unix(0, 0)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := range 20 {
				roam := NewRoam(90, fmt.Sprintf("car-%04d", i), startedAt)
				for at := startedAt; at.Before(startedAt.Add(24 * time.Hour)); at = at.Add(tt.interval) {
					got, ok := roam.Locate(at)
					require.True(t, ok)
					require.True(t, southKorea.contains(got), "vehicle %d left south korea at %v: %+v", i, at, got)
				}
			}
		})
	}
}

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
