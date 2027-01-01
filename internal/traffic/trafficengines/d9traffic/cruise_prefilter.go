package d9traffic

import (
	"fmt"
	"math"

	"github.com/curbz/decimal-niner/internal/atc"
	"github.com/curbz/decimal-niner/internal/flightplan"
	"github.com/curbz/decimal-niner/pkg/geometry"
)

const (
	minutesPerDay  = 1440
	minutesPerWeek = 7 * minutesPerDay
)

type CruiseRouteIndexEntry struct {
	Schedule       flightplan.ScheduledFlight
	OriginLat      float64
	OriginLon      float64
	DestLat        float64
	DestLon        float64
	DepartureWeekM int
	DurationMins   int
}

func normalizeWeekMinute(mins int) int {
	v := mins % minutesPerWeek
	if v < 0 {
		v += minutesPerWeek
	}
	return v
}

func (e *D9TrafficEngine) buildCruisePrefilterIndex() {
	e.CruiseRouteIndex = nil
	e.CruiseSpatialIndex = make(map[string][]int)
	e.CruiseTemporalIndex = make(map[int][]int)

	if e.AtcService == nil || len(e.AllSchedules) == 0 {
		return
	}

	binsPerWeek := minutesPerWeek / CRUISE_PREFILTER_BIN_MINS

	for _, f := range e.AllSchedules {
		origin := e.AtcService.GetAirportByICAO(f.IcaoOrigin)
		dest := e.AtcService.GetAirportByICAO(f.IcaoDest)
		if origin == nil || dest == nil {
			continue
		}

		depM, durationMins, cruiseStartOffsetMins, cruiseEndOffsetMins, ok := getCruiseTimingWindow(f)
		if !ok {
			continue
		}

		entry := CruiseRouteIndexEntry{
			Schedule:       f,
			OriginLat:      origin.Lat,
			OriginLon:      origin.Lon,
			DestLat:        dest.Lat,
			DestLon:        dest.Lon,
			DepartureWeekM: depM,
			DurationMins:   durationMins,
		}

		entryIdx := len(e.CruiseRouteIndex)
		e.CruiseRouteIndex = append(e.CruiseRouteIndex, entry)

		// Spatial prefilter index
		tileSet := make(map[string]struct{})
		dist := geometry.DistNM(entry.OriginLat, entry.OriginLon, entry.DestLat, entry.DestLon)
		bearing := geometry.CalculateBearing(entry.OriginLat, entry.OriginLon, entry.DestLat, entry.DestLon)
		if dist <= 0 {
			tileSet[e.spatialTileKey(entry.OriginLat, entry.OriginLon)] = struct{}{}
		} else {
			for sample := 0.0; sample <= dist; sample += CRUISE_PREFILTER_SAMPLE_STEP_NM {
				lat, lon := geometry.Project(entry.OriginLat, entry.OriginLon, bearing, sample)
				tileSet[e.spatialTileKey(lat, lon)] = struct{}{}
			}
			tileSet[e.spatialTileKey(entry.DestLat, entry.DestLon)] = struct{}{}
		}
		for tile := range tileSet {
			e.CruiseSpatialIndex[tile] = append(e.CruiseSpatialIndex[tile], entryIdx)
		}

		// Temporal prefilter index (weekly repeating cruise buckets)
		bucketSet := make(map[int]struct{})
		for offset := cruiseStartOffsetMins; offset <= cruiseEndOffsetMins; offset += CRUISE_PREFILTER_BIN_MINS {
			absoluteMins := depM + offset
			bin := normalizeWeekMinute(absoluteMins) / CRUISE_PREFILTER_BIN_MINS
			bucketSet[bin] = struct{}{}
		}
		bucketSet[normalizeWeekMinute(depM+cruiseEndOffsetMins)/CRUISE_PREFILTER_BIN_MINS] = struct{}{}

		for bin := range bucketSet {
			if bin >= 0 && bin < binsPerWeek {
				e.CruiseTemporalIndex[bin] = append(e.CruiseTemporalIndex[bin], entryIdx)
			}
		}
	}
}

func getCruiseTimingWindow(f flightplan.ScheduledFlight) (depWeekM, durationMins, cruiseStartOffsetMins, cruiseEndOffsetMins int, ok bool) {
	depWeekM = normalizeWeekMinute((f.DepartureDayOfWeek * minutesPerDay) + (f.DepartureHour * 60) + f.DepartureMin)
	arrWeekM := normalizeWeekMinute((f.ArrivalDayOfWeek * minutesPerDay) + (f.ArrivalHour * 60) + f.ArrivalMin)

	durationMins = arrWeekM - depWeekM
	if durationMins <= 0 {
		durationMins += minutesPerWeek
	}
	if durationMins <= 0 {
		return 0, 0, 0, 0, false
	}

	cruiseStartOffsetMins = AbsInt(DMINUS_CRUISE_MINS)
	cruiseEndOffsetMins = durationMins - AMINUS_ARRIVAL_MINS
	if cruiseEndOffsetMins <= cruiseStartOffsetMins {
		return depWeekM, durationMins, cruiseStartOffsetMins, cruiseEndOffsetMins, false
	}

	return depWeekM, durationMins, cruiseStartOffsetMins, cruiseEndOffsetMins, true
}

func (e *D9TrafficEngine) spatialTileKey(lat, lon float64) string {
	latIdx := int(math.Floor((lat + 90.0) / CRUISE_PREFILTER_TILE_DEG))
	lonIdx := int(math.Floor((lon + 180.0) / CRUISE_PREFILTER_TILE_DEG))

	maxLat := int(math.Ceil(180.0 / CRUISE_PREFILTER_TILE_DEG))
	maxLon := int(math.Ceil(360.0 / CRUISE_PREFILTER_TILE_DEG))

	if latIdx < 0 {
		latIdx = 0
	}
	if latIdx >= maxLat {
		latIdx = maxLat - 1
	}

	lonIdx = lonIdx % maxLon
	if lonIdx < 0 {
		lonIdx += maxLon
	}

	return fmt.Sprintf("%d:%d", latIdx, lonIdx)
}

func (e *D9TrafficEngine) checkForInProgressCruiseSpawns(day, h, m int) {
	if !e.hasAircraftCapacity() || e.AtcService == nil || len(e.CruiseRouteIndex) == 0 {
		return
	}

	userPos := e.AtcService.UserState.Position
	if userPos.Lat == 0 && userPos.Long == 0 {
		return
	}

	currentWeekMins := normalizeWeekMinute((day * minutesPerDay) + (h * 60) + m)
	candidates := e.findInProgressCruiseSchedules(currentWeekMins, userPos, e.monitoringRadiusNM())

	for _, f := range candidates {
		if !e.hasAircraftCapacity() {
			return
		}
		if e.isCurrentlyActive(f.AircraftRegistration, f.Number) {
			continue
		}

		destAp := e.AtcService.GetAirportByICAO(f.IcaoDest)
		if destAp == nil {
			continue
		}
		if e.needsRunwayRefresh(destAp) {
			e.refreshRunwayConfig(destAp)
		}

		fCopy := f
		e.spawnArrivalTraffic(&fCopy)
	}
}

func (e *D9TrafficEngine) findInProgressCruiseSchedules(currentWeekMins int, userPos atc.Position, radiusNM float64) []flightplan.ScheduledFlight {
	if len(e.CruiseRouteIndex) == 0 {
		return nil
	}

	temporalCandidates := make(map[int]struct{})
	spatialCandidates := make(map[int]struct{})

	binsPerWeek := minutesPerWeek / CRUISE_PREFILTER_BIN_MINS
	currBin := normalizeWeekMinute(currentWeekMins) / CRUISE_PREFILTER_BIN_MINS
	for offset := -CRUISE_PREFILTER_BIN_RANGE; offset <= CRUISE_PREFILTER_BIN_RANGE; offset++ {
		bin := (currBin + offset) % binsPerWeek
		if bin < 0 {
			bin += binsPerWeek
		}
		for _, idx := range e.CruiseTemporalIndex[bin] {
			temporalCandidates[idx] = struct{}{}
		}
	}

	nearTiles := e.getNearbyTileKeys(userPos.Lat, userPos.Long, radiusNM)
	for _, tile := range nearTiles {
		for _, idx := range e.CruiseSpatialIndex[tile] {
			spatialCandidates[idx] = struct{}{}
		}
	}

	var results []flightplan.ScheduledFlight
	for idx := range temporalCandidates {
		if _, ok := spatialCandidates[idx]; !ok {
			continue
		}

		entry := e.CruiseRouteIndex[idx]
		if !isFlightInCruiseAtWeekMinute(entry, currentWeekMins) {
			continue
		}

		distToRoute := pointToGreatCircleSegmentDistanceNM(
			entry.OriginLat, entry.OriginLon,
			entry.DestLat, entry.DestLon,
			userPos.Lat, userPos.Long,
		)
		if distToRoute > radiusNM {
			continue
		}
		results = append(results, entry.Schedule)
	}

	return results
}

func isFlightInCruiseAtWeekMinute(entry CruiseRouteIndexEntry, currentWeekMins int) bool {
	if entry.DurationMins <= 0 {
		return false
	}
	elapsed := normalizeWeekMinute(currentWeekMins - entry.DepartureWeekM)
	if elapsed > entry.DurationMins {
		return false
	}

	cruiseStartOffset := AbsInt(DMINUS_CRUISE_MINS)
	cruiseEndOffset := entry.DurationMins - AMINUS_ARRIVAL_MINS
	return elapsed >= cruiseStartOffset && elapsed <= cruiseEndOffset
}

func (e *D9TrafficEngine) getNearbyTileKeys(lat, lon, radiusNM float64) []string {
	latDelta := (radiusNM / 60.0) + CRUISE_PREFILTER_TILE_DEG
	cosLat := math.Cos(geometry.DegToRad(lat))
	if cosLat < 0.2 {
		cosLat = 0.2
	}
	lonDelta := ((radiusNM / 60.0) / cosLat) + CRUISE_PREFILTER_TILE_DEG

	minLat := math.Max(-90.0, lat-latDelta)
	maxLat := math.Min(90.0, lat+latDelta)
	minLon := lon - lonDelta
	maxLon := lon + lonDelta

	minLatIdx := int(math.Floor((minLat + 90.0) / CRUISE_PREFILTER_TILE_DEG))
	maxLatIdx := int(math.Floor((maxLat + 90.0) / CRUISE_PREFILTER_TILE_DEG))

	maxLatTiles := int(math.Ceil(180.0 / CRUISE_PREFILTER_TILE_DEG))
	maxLonTiles := int(math.Ceil(360.0 / CRUISE_PREFILTER_TILE_DEG))

	if minLatIdx < 0 {
		minLatIdx = 0
	}
	if maxLatIdx >= maxLatTiles {
		maxLatIdx = maxLatTiles - 1
	}

	minLonIdx := int(math.Floor((minLon + 180.0) / CRUISE_PREFILTER_TILE_DEG))
	maxLonIdx := int(math.Floor((maxLon + 180.0) / CRUISE_PREFILTER_TILE_DEG))

	set := make(map[string]struct{})
	for latIdx := minLatIdx; latIdx <= maxLatIdx; latIdx++ {
		for lonIdx := minLonIdx; lonIdx <= maxLonIdx; lonIdx++ {
			normalizedLonIdx := lonIdx % maxLonTiles
			if normalizedLonIdx < 0 {
				normalizedLonIdx += maxLonTiles
			}
			set[fmt.Sprintf("%d:%d", latIdx, normalizedLonIdx)] = struct{}{}
		}
	}

	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	return keys
}

func pointToGreatCircleSegmentDistanceNM(aLat, aLon, bLat, bLon, pLat, pLon float64) float64 {
	abDist := geometry.DistNM(aLat, aLon, bLat, bLon)
	if abDist <= 0 {
		return geometry.DistNM(aLat, aLon, pLat, pLon)
	}

	d13 := geometry.DistNM(aLat, aLon, pLat, pLon) / geometry.EarthRadiusNM
	d12 := abDist / geometry.EarthRadiusNM

	theta12 := geometry.DegToRad(geometry.CalculateBearing(aLat, aLon, bLat, bLon))
	theta13 := geometry.DegToRad(geometry.CalculateBearing(aLat, aLon, pLat, pLon))

	x := math.Sin(d13) * math.Sin(theta13-theta12)
	if x > 1 {
		x = 1
	} else if x < -1 {
		x = -1
	}
	dXt := math.Asin(x)

	cosDx := math.Cos(dXt)
	if cosDx == 0 {
		return geometry.EarthRadiusNM * math.Abs(dXt)
	}

	atArg := math.Cos(d13) / cosDx
	if atArg > 1 {
		atArg = 1
	} else if atArg < -1 {
		atArg = -1
	}
	dAt := math.Acos(atArg)

	if math.Cos(theta13-theta12) < 0 {
		dAt = -dAt
	}

	switch {
	case dAt < 0:
		return geometry.DistNM(aLat, aLon, pLat, pLon)
	case dAt > d12:
		return geometry.DistNM(bLat, bLon, pLat, pLon)
	default:
		return math.Abs(dXt) * geometry.EarthRadiusNM
	}
}
