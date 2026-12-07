// Package location은 차량 위치와 위치 공급자를 제공한다.
package location

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"time"
)

const (
	earthRadiusKM    = 6371.0
	radiansPerDegree = math.Pi / 180
)

// vehicleHash는 차량마다 위치를 다르게 흩되 같은 차량은 항상 같게 만드는 기준값이다.
func vehicleHash(vehicleID string) [sha256.Size]byte {
	return sha256.Sum256([]byte(vehicleID))
}

// vehicleFraction은 차량 ID를 고정된 [0, 1) 구간 값으로 바꾼다.
func vehicleFraction(vehicleID string) float64 {
	hash := vehicleHash(vehicleID)
	return float64(binary.BigEndian.Uint64(hash[:8])>>11) / (1 << 53)
}

// Coordinates는 차량의 위도와 경도다.
type Coordinates struct {
	Latitude  float64
	Longitude float64
}

func distanceKM(a, b Coordinates) float64 {
	latDelta := (b.Latitude - a.Latitude) * radiansPerDegree
	lonDelta := wrapLongitude(b.Longitude-a.Longitude) * radiansPerDegree
	latSin := math.Sin(latDelta / 2)
	lonSin := math.Sin(lonDelta / 2)
	h := latSin*latSin + math.Cos(a.Latitude*radiansPerDegree)*math.Cos(b.Latitude*radiansPerDegree)*lonSin*lonSin
	return 2 * earthRadiusKM * math.Asin(math.Sqrt(min(h, 1)))
}

// destination은 from에서 heading(북쪽에서 시계 방향, 라디안) 방향으로 대원을 따라 distanceKM만큼 간 지점이다.
func destination(from Coordinates, heading, distanceKM float64) Coordinates {
	angularDistance := distanceKM / earthRadiusKM
	latSin, latCos := math.Sincos(from.Latitude * radiansPerDegree)
	distSin, distCos := math.Sincos(angularDistance)
	headingSin, headingCos := math.Sincos(heading)

	toLatSin := latSin*distCos + latCos*distSin*headingCos
	toLat := math.Asin(toLatSin)
	lonDelta := math.Atan2(headingSin*distSin*latCos, distCos-latSin*toLatSin)
	return Coordinates{
		Latitude:  toLat / radiansPerDegree,
		Longitude: wrapLongitude(from.Longitude + lonDelta/radiansPerDegree),
	}
}

func wrapLongitude(longitude float64) float64 {
	return math.Remainder(longitude, 360)
}

// Fixed는 항상 같은 좌표를 반환하는 위치 공급자다.
type Fixed struct {
	coordinates Coordinates
}

// NewFixed는 지정한 좌표를 보고하는 고정 위치 공급자를 만든다.
func NewFixed(coordinates Coordinates) Fixed {
	return Fixed{coordinates: coordinates}
}

// Locate는 체크인 시각과 관계없이 고정 좌표를 반환한다.
func (f Fixed) Locate(_ time.Time) (Coordinates, bool) {
	return f.coordinates, true
}
