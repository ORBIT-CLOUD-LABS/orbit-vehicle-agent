package location

// region은 하나 이상의 다각형으로 이뤄진 육지 영역이다. 다각형은 꼭짓점을 순서대로 담고, 마지막 꼭짓점은 첫 꼭짓점과
// 이어진다.
type region struct {
	polygons [][]Coordinates
}

// southKorea는 남한 본토와 제주도를 약 3km 오차로 단순화한 영역이다. 작은 섬은 뺐다.
// 출처: Natural Earth 1:50m Admin 0 Countries (퍼블릭 도메인).
var southKorea = region{polygons: [][]Coordinates{
	{
		{37.78, 126.63}, {37.92, 126.67}, {38.28, 127.09}, {38.31, 128.04}, {38.36, 128.17},
		{38.62, 128.37}, {38.18, 128.62}, {37.27, 129.34}, {36.74, 129.47}, {36.32, 129.39},
		{36.05, 129.40}, {36.01, 129.46}, {36.05, 129.57}, {35.50, 129.42}, {35.18, 129.21},
		{35.10, 128.98}, {35.10, 128.51}, {35.02, 128.42}, {34.87, 128.44}, {34.93, 128.09},
		{35.02, 128.04}, {34.95, 127.71}, {34.89, 127.64}, {34.78, 127.74}, {34.72, 127.72},
		{34.69, 127.63}, {34.84, 127.52}, {34.82, 127.40}, {34.74, 127.39}, {34.63, 127.48},
		{34.46, 127.32}, {34.55, 127.17}, {34.66, 127.26}, {34.76, 127.25}, {34.61, 127.03},
		{34.44, 126.90}, {34.51, 126.75}, {34.40, 126.61}, {34.32, 126.58}, {34.31, 126.53},
		{34.49, 126.48}, {34.67, 126.26}, {34.72, 126.30}, {34.70, 126.52}, {34.76, 126.47},
		{34.82, 126.59}, {34.82, 126.42}, {35.15, 126.29}, {35.50, 126.49}, {35.57, 126.61},
		{35.61, 126.49}, {35.65, 126.49}, {35.77, 126.72}, {35.87, 126.75}, {35.92, 126.65},
		{36.01, 126.69}, {36.17, 126.54}, {36.48, 126.55}, {36.69, 126.49}, {36.65, 126.39},
		{36.69, 126.18}, {36.77, 126.16}, {36.87, 126.22}, {37.01, 126.49}, {36.95, 126.78},
		{36.82, 126.87}, {36.94, 126.98}, {36.98, 126.87}, {37.19, 126.75}, {37.29, 126.79},
		{37.45, 126.65}, {37.55, 126.66}, {37.72, 126.56},
	},
	{
		{33.22, 126.33}, {33.23, 126.23}, {33.31, 126.17}, {33.37, 126.20}, {33.46, 126.34},
		{33.55, 126.70}, {33.52, 126.90}, {33.44, 126.93}, {33.34, 126.87}, {33.24, 126.58},
	},
}}

// contains는 점이 영역의 다각형 중 하나 안에 있는지 판정한다.
func (r region) contains(point Coordinates) bool {
	for _, polygon := range r.polygons {
		if polygonContains(polygon, point) {
			return true
		}
	}
	return false
}

// bounds는 영역 전체를 감싸는 가장 작은 위경도 사각형의 남서쪽과 북동쪽 꼭짓점을 반환한다.
func (r region) bounds() (southWest, northEast Coordinates) {
	southWest = r.polygons[0][0]
	northEast = southWest
	for _, polygon := range r.polygons {
		for _, vertex := range polygon {
			southWest.Latitude = min(southWest.Latitude, vertex.Latitude)
			southWest.Longitude = min(southWest.Longitude, vertex.Longitude)
			northEast.Latitude = max(northEast.Latitude, vertex.Latitude)
			northEast.Longitude = max(northEast.Longitude, vertex.Longitude)
		}
	}
	return southWest, northEast
}

// polygonContains는 점에서 동쪽으로 그은 반직선이 다각형의 변과 몇 번 만나는지 세어(ray casting) 홀수면 안으로
// 판정한다. 위경도를 평면 좌표로 보므로 날짜변경선이나 극을 지나는 다각형에는 쓰지 않는다.
func polygonContains(polygon []Coordinates, point Coordinates) bool {
	inside := false
	for i, j := 0, len(polygon)-1; i < len(polygon); j, i = i, i+1 {
		a, b := polygon[i], polygon[j]
		if (a.Latitude > point.Latitude) == (b.Latitude > point.Latitude) {
			continue
		}
		crossing := a.Longitude + (point.Latitude-a.Latitude)/(b.Latitude-a.Latitude)*(b.Longitude-a.Longitude)
		if point.Longitude < crossing {
			inside = !inside
		}
	}
	return inside
}
