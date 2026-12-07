package location

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"time"
)

const (
	// roamStepKM는 한 번에 직선으로 가는 최대 거리다. 체크인 간격이 길어도 이 거리마다 방향을 틀고 육지 안인지 확인한다.
	roamStepKM = 1.0
	// roamMaxTurnRadians는 roamStepKM를 갈 때 진행 방향을 좌우로 트는 최대 각도다.
	roamMaxTurnRadians = math.Pi / 6
	// roamMaxDetours는 다음 지점이 육지 밖일 때 새 방향을 다시 고르는 최대 횟수다. 모두 실패하면 그 걸음은 제자리에 머문다.
	roamMaxDetours = 16
	// roamMaxTravelKM는 Locate 한 번에 가는 최대 거리다. 남한을 여러 번 오갈 만큼 길어 무작위 위치로는 차이가 없고,
	// 속도가 매우 크거나 호출 간격이 매우 길어도 걸음 수가 이 값/roamStepKM를 넘지 않는다.
	roamMaxTravelKM = 10_000.0
)

// Roam은 남한 육지 안의 무작위 지점에서 출발해 진행 방향을 조금씩 무작위로 틀며 계속 돌아다니는 위치 공급자다.
//
// 현재 위치와 마지막 호출 시각을 기억하므로 여러 goroutine에서 동시에 Locate를 부르면 안 된다.
type Roam struct {
	rng      *rand.Rand
	speedKMH float64
	position Coordinates
	// heading은 북쪽에서 시계 방향으로 잰 진행 방향(라디안)이다.
	heading float64
	movedAt time.Time
}

// NewRoam은 차량 ID로 출발 지점과 방향을 정한다. 같은 ID는 항상 같은 지점에서 같은 방향으로 출발한다.
func NewRoam(speedKMH float64, vehicleID string, startedAt time.Time) *Roam {
	hash := sha256.Sum256([]byte(vehicleID))
	rng := rand.New(rand.NewPCG(binary.BigEndian.Uint64(hash[:8]), binary.BigEndian.Uint64(hash[8:16])))
	return &Roam{
		rng:      rng,
		speedKMH: speedKMH,
		position: randomPointIn(rng, southKorea),
		heading:  2 * math.Pi * rng.Float64(),
		movedAt:  startedAt,
	}
}

// Locate는 마지막 호출 이후 속도만큼 이동한 위치를 반환한다. 마지막 호출보다 이른 시각이면 움직이지 않는다.
func (r *Roam) Locate(at time.Time) (Coordinates, bool) {
	if !at.After(r.movedAt) {
		return r.position, true
	}
	remainingKM := min(at.Sub(r.movedAt).Hours()*r.speedKMH, roamMaxTravelKM)
	r.movedAt = at
	for remainingKM > 0 {
		stepKM := min(remainingKM, roamStepKM)
		r.step(stepKM)
		remainingKM -= stepKM
	}
	return r.position, true
}

// step은 방향을 조금 튼 뒤 stepKM만큼 간다. 그 지점이 육지 밖이면 아무 방향이나 다시 골라 본다.
func (r *Roam) step(stepKM float64) {
	r.heading += (2*r.rng.Float64() - 1) * roamMaxTurnRadians * stepKM / roamStepKM
	for range roamMaxDetours {
		next := destination(r.position, r.heading, stepKM)
		if southKorea.contains(next) {
			r.position = next
			return
		}
		r.heading = 2 * math.Pi * r.rng.Float64()
	}
}

// randomPointIn은 영역을 감싸는 사각형에서 점을 뽑아 영역 안에 들 때까지 다시 뽑는다.
func randomPointIn(rng *rand.Rand, area region) Coordinates {
	southWest, northEast := area.bounds()
	for {
		point := Coordinates{
			Latitude:  southWest.Latitude + rng.Float64()*(northEast.Latitude-southWest.Latitude),
			Longitude: southWest.Longitude + rng.Float64()*(northEast.Longitude-southWest.Longitude),
		}
		if area.contains(point) {
			return point
		}
	}
}

// destination은 from에서 heading 방향으로 대원을 따라 distanceKM만큼 간 지점이다.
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
