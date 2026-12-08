package d9traffic

import (
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/curbz/decimal-niner/internal/atc"
	"github.com/curbz/decimal-niner/internal/constants"
	"github.com/curbz/decimal-niner/internal/flightclass"
	"github.com/curbz/decimal-niner/internal/flightphase"
	"github.com/curbz/decimal-niner/internal/flightplan"
	"github.com/curbz/decimal-niner/internal/logger"
	"github.com/curbz/decimal-niner/internal/server"
	"github.com/curbz/decimal-niner/internal/traffic"
	xpapimodel "github.com/curbz/decimal-niner/internal/xplaneapi/xpapimodel"
	"github.com/curbz/decimal-niner/pkg/geometry"
	"github.com/curbz/decimal-niner/pkg/util"
)

type D9TrafficEngine struct {
	traffic.CommonTrafficEngine
	AirportSchedules   map[string]*AirportTimeline
	FlightPlanPath     string
	MonitoringRadiusNM float64
	ActiveAircraft     map[string]*atc.Aircraft
	initialised        bool
	OccupiedParking    map[string]string
	AirportConfig      map[string]ActiveRunwaySet
	RunwayLocks        map[string]*RunwayLock
	RunwayQueues       map[string]map[string]time.Time
}

type D9TrafficConfig struct {
	D9Traffic struct {
		FlightPlanPath     string  `yaml:"flight_plan_directory"`
		MonitoringRadiusNM float64 `yaml:"monitoring_radius_nm"`
	} `yaml:"d9traffic"`
}

type AirportTimeline struct {
	Departures []flightplan.ScheduledFlight
	Arrivals   []flightplan.ScheduledFlight
}

type OccupiedSpot struct {
	Lat, Lon float64
	Radius   float64 // To ensure we don't spawn a ghost touching another plane
}

type ActiveRunwaySet struct {
	Arrival       *atc.Runway
	Departure     *atc.Runway
	LastWindDir   float64
	LastWindSpeed float64
}

type RunwayLock struct {
	OccupiedBy    *atc.Aircraft
	OccupiedSince time.Time // For timeout protection
}

const (
	// time difference (minutes) in relation to scheduled departure time - this is NOT a duration but relative time to departure
	DMINUS_PARKED_MINS    = 25
	DMINUS_STARTUP_MINS   = 15
	DMINUS_TAXIOUT_MINS   = 10
	DMINUS_TAKEOFF_MINS   = 0
	DMINUS_CLIMBOUT_MINS  = -1
	DMINUS_DEPARTURE_MINS = -5
	DMINUS_CRUISE_MINS    = -15

	// time difference (minutes) in relation to scheduled arrival time - this is NOT a duration but relative time to arrival
	AMINUS_ARRIVAL_MINS  = 15
	AMINUS_APPROACH_MINS = 6
	AMINUS_FINAL_MINS    = 2
	AMINUS_LAND_MINS     = 0
	AMINUS_BRAKING       = -1
	AMINUS_TAXIIN_MINS   = -2
	AMINUS_SHUTDOWN_MINS = -12
	AMINUS_PARKED_MINS   = -15

	// allowable time variance (minutes) in phase duration. example: Parked jitter of 240 means that the parked phase duration
	// can be reduced or increased by up to half of this time i.e. 120 seconds
	PARKED_JITTER_SECONDS    = 120
	STARTUP_JITTER_SECONDS   = 120
	CLIMBOUT_JITTER_SECONDS  = 40
	DEPARTURE_JITTER_SECONDS = 60
	CRUISE_JITTER_SECONDS    = 120
	ARRIVAL_JITTER_SECONDS   = 60
	APPROACH_JITTER_SECONDS  = 30

	SHUTDOWN_JITTER_SECONDS = 60

	RUNWAY_LOCK_TIMEOUT_SECONDS = 300 // Safety mechanism in case aircraft does not voluntarily release the lock

	TRAFFIC_MANAGEMENT_RUNWAY_QUEUE_THRESHOLD     = 2   // both arrivals and departure
	TRAFFIC_MANAGEMENT_PER_AIRCRAFT_DELAY_SECONDS = 180 // delay time multiplied by current queue length
	// maximum number of aircraft allowed on approach for a single airport before
	// new arrivals are sent to hold
	MAX_APPROACH_ON_APPROACH = 3

	DEFAULT_MONITORING_RADIUS_NM = 50.0
)

func New(cfgPath string) (atc.TrafficEngine, error) {
	cfg, err := util.LoadConfig[D9TrafficConfig](cfgPath)
	if err != nil {
		logger.Log.Errorf("Error reading configuration file: %v", err)
		return nil, err
	}

	monitoringRadiusNM := cfg.D9Traffic.MonitoringRadiusNM
	if monitoringRadiusNM <= 0 {
		monitoringRadiusNM = DEFAULT_MONITORING_RADIUS_NM
	}

	return &D9TrafficEngine{
		FlightPlanPath:     cfg.D9Traffic.FlightPlanPath,
		MonitoringRadiusNM: monitoringRadiusNM,
		ActiveAircraft:     make(map[string]*atc.Aircraft),
		OccupiedParking:    make(map[string]string),
		AirportConfig:      make(map[string]ActiveRunwaySet),
		RunwayLocks:        make(map[string]*RunwayLock), // Key is a unique Runway ID (e.g., "EGLL-09L-27R")
		RunwayQueues:       make(map[string]map[string]time.Time),
	}, nil
}

func (e *D9TrafficEngine) SetATCService(atcService *atc.Service) {
	e.AtcService = atcService
	if atcService != nil {
		atcService.RegisterTrafficEngine(e)
	}
}

func (e *D9TrafficEngine) Start() {
	ticker := time.NewTicker(10 * time.Second)
	var lastSpawnMin int = -1 // Track the last minute we checked for spawns

	radarServer := server.NewRadarServer()
	http.Handle("/radar/stream", radarServer)
	http.Handle("/", http.FileServer(http.Dir("./web")))
	go func() {
		util.LogWithLabel("D9TRAFFIC", "Starting decimal-niner server on :8096...")
		if err := http.ListenAndServe(":8096", nil); err != nil && err != http.ErrServerClosed {
			util.LogErrWithLabel("D9TRAFFIC", "Listen and serve failed: %v", err)
		}
	}()

	go func() {
		for range ticker.C {
			start := time.Now()
			currSimZTime := e.AtcService.GetCurrentZuluTime()

			// Time components
			day := int(currSimZTime.Weekday())
			hour := currSimZTime.Hour()
			currentMin := currSimZTime.Minute()

			relevantICAOs := e.getRelevantICAOs()

			// --- 1. SLOW CYCLE (Once per Minute) ---
			// Only check for new spawns and runway refreshes if the minute has rolled over
			if currentMin != lastSpawnMin {
				for _, icao := range relevantICAOs {
					ap := e.AtcService.GetAirportByICAO(icao)
					if ap == nil {
						continue
					}

					if e.needsRunwayRefresh(ap) {
						e.refreshRunwayConfig(ap)
					}
					e.checkForDepartureSpawns(icao, day, hour, currentMin)
					e.checkForArrivalSpawns(icao, day, hour, currentMin)
				}
				lastSpawnMin = currentMin
			}

			// --- 2. FAST CYCLE (Every 10 Seconds) ---
			// Existing aircraft MUST move frequently to avoid "stepping" or "teleporting"
			e.updateActiveAircraft(relevantICAOs)
			e.manageHoldingReleases(relevantICAOs)
			e.ServeRadarFrame(radarServer)

			util.LogWithLabel("D9TRAFFIC", "update cycle duration: %v, total active aircraft: %d",
				time.Since(start), len(e.ActiveAircraft))
		}
	}()
}

func (e *D9TrafficEngine) Enrich(ac *atc.Aircraft, ap *atc.Airport) {
	//NOOP for D9TrafficEngine
}

func (e *D9TrafficEngine) needsRunwayRefresh(ap *atc.Airport) bool {
	config, exists := e.AirportConfig[ap.ICAO]
	if !exists {
		return true
	} // Initial load

	currentWeather := e.AtcService.GetWeatherState()

	// Check if wind shifted by more than configured degrees
	// OR wind speed changed by more than configured knots
	dirDelta := math.Abs(currentWeather.Wind.Direction - config.LastWindDir)
	speedDelta := math.Abs(currentWeather.Wind.Speed - config.LastWindSpeed)

	return dirDelta > constants.WindDirShiftDeg || speedDelta > constants.WindSpeedDeltaKts
}

func (e *D9TrafficEngine) RequiresAircraftData() bool {
	return false
}

func (e *D9TrafficEngine) HandleAircraftData(datarefs map[int]*xpapimodel.Dataref) {
	// D9 traffic does not consume per-aircraft X-Plane datarefs.
	_ = datarefs
}

func (e *D9TrafficEngine) DatarefsToWrite() []xpapimodel.Dataref {
	return nil
}

func (e *D9TrafficEngine) GetFlightPlanFilePath() string {
	return e.FlightPlanPath
}

func (e *D9TrafficEngine) LoadFlightPlans(path string) (map[string][]flightplan.ScheduledFlight, map[string]bool) {
	// For simplicity, we return an empty map here. In a real implementation,
	// this would read from the specified path and populate the flight plans.
	fscheds, airports := flightplan.LoadFlightPlans(path)
	e.ingestSchedules(fscheds)
	return fscheds, airports
}

func (e *D9TrafficEngine) ingestSchedules(rawMap map[string][]flightplan.ScheduledFlight) {
	e.AirportSchedules = make(map[string]*AirportTimeline)

	for _, legs := range rawMap {
		for _, leg := range legs {
			// 1. Assign to Origin (Departure Board)
			if _, ok := e.AirportSchedules[leg.IcaoOrigin]; !ok {
				e.AirportSchedules[leg.IcaoOrigin] = &AirportTimeline{}
			}
			e.AirportSchedules[leg.IcaoOrigin].Departures = append(
				e.AirportSchedules[leg.IcaoOrigin].Departures,
				leg,
			)

			// 2. Assign to Destination (Arrival Board)
			if _, ok := e.AirportSchedules[leg.IcaoDest]; !ok {
				e.AirportSchedules[leg.IcaoDest] = &AirportTimeline{}
			}
			e.AirportSchedules[leg.IcaoDest].Arrivals = append(
				e.AirportSchedules[leg.IcaoDest].Arrivals,
				leg,
			)
		}
	}

	// 3. Sort the boards for O(log n) or efficient linear lookup
	e.sortSchedules()

	util.LogWithLabel("D9TRAFFIC", "ingested %d airports from flight schedules", len(e.AirportSchedules))
}

func (e *D9TrafficEngine) sortSchedules() {
	for icao := range e.AirportSchedules {
		timeline := e.AirportSchedules[icao]

		// Sort Departures
		sort.Slice(timeline.Departures, func(i, j int) bool {
			timeI := (timeline.Departures[i].DepartureHour * 60) + timeline.Departures[i].DepartureMin
			timeJ := (timeline.Departures[j].DepartureHour * 60) + timeline.Departures[j].DepartureMin
			return timeI < timeJ
		})

		// Sort Arrivals
		sort.Slice(timeline.Arrivals, func(i, j int) bool {
			timeI := (timeline.Arrivals[i].ArrivalHour * 60) + timeline.Arrivals[i].ArrivalMin
			timeJ := (timeline.Arrivals[j].ArrivalHour * 60) + timeline.Arrivals[j].ArrivalMin
			return timeI < timeJ
		})
	}
}

func (e *D9TrafficEngine) getRelevantICAOs() []string {
	icaoMap := make(map[string]bool)

	for _, ctrl := range e.AtcService.UserState.ActiveFacilities {
		if ctrl != nil && ctrl.ICAO != "" {
			icaoMap[ctrl.ICAO] = true
		}
	}

	if e.AtcService.UserState.NearestAirport != nil {
		icaoMap[e.AtcService.UserState.NearestAirport.ICAO] = true
	}

	userPos := e.AtcService.UserState.Position
	if userPos.Lat != 0 || userPos.Long != 0 {
		radiusNM := e.monitoringRadiusNM()
		for icao, airport := range e.AtcService.Airports {
			if airport != nil && geometry.DistNM(userPos.Lat, userPos.Long, airport.Lat, airport.Lon) <= radiusNM {
				icaoMap[icao] = true
			}
		}
	}

	var result []string
	for icao := range icaoMap {
		result = append(result, icao)
	}
	return result
}

// getActiveRunway returns the active runway for the given flight context, if not set/available, fallsback to any runway.
// Returns nil if the fallback fails.
func (e *D9TrafficEngine) getActiveRunway(icao string, arrOrDep int) *atc.Runway {
	// 1. Try your specific airport config first
	if config, found := e.AirportConfig[icao]; found {
		if arrOrDep == atc.ARRIVAL_CONTEXT {
			return config.Arrival
		} else {
			return config.Departure
		}
	}

	// 2. Fallback: Get the first available runway from the global airport data
	if apt, found := e.AtcService.Airports[icao]; found && len(apt.Runways) > 0 {
		// Just pick the first one available as a coordinate anchor
		for _, r := range apt.Runways {
			return r
		}
	}
	return nil
}

// assignPhaseInitialAltitude sets the Phase.InitialAltitude value which is the value that defines the altitude for
// the aircraft at the beginning of the provided phase.
func (e *D9TrafficEngine) assignPhaseInitialAltitude(ac *atc.Aircraft, phase int) {

	phaseInitAlt := 0.0

	ap, flightContext := e.getActiveAirport(ac)
	icao := ap.ICAO
	rwy := ac.Flight.AssignedRunway
	if rwy == nil {
		rwy = e.getActiveRunway(icao, flightContext)
	}
	ac.Flight.AssignedRunway = rwy
	ac.Flight.AssignedRunwayName = rwy.Name

	p := flightphase.FlightPhase(phase)

	switch p {
	case flightphase.Takeoff, flightphase.Braking:
		if rwy != nil {
			phaseInitAlt = atc.GetElevation(ap, rwy)
		}

	case flightphase.Climbout:
		phaseInitAlt = atc.GetElevationAdjustedAltitude(constants.DefaultTakeOffExitClimboutEntryAltFt, ap, rwy, 100.0)

	case flightphase.Departure:
		if sid := ac.Flight.AssignedSID; sid != nil && sid.Entry.ConstraintAlt > 0 {
			phaseInitAlt = float64(sid.Entry.ConstraintAlt)
		} else {
			phaseInitAlt = atc.GetElevationAdjustedAltitude(constants.DefaultClimbExitDepartureEntryAltFt, ap, rwy, 500.0)
		}

	case flightphase.Cruise:
		// 1. En-route spawn check: if we're injecting a plane mid-air,
		// anchor to current altitude instead of forcing a textbook reset.
		if ac.Flight.Position.Altitude > 0 && ac.Flight.Phase.InitialAltitude == 0.0 {
			phaseInitAlt = ac.Flight.Position.Altitude
			util.LogDebugWithLabel(ac.Registration, "En-route spawn detected: anchoring initial cruise altitude to current: %f", phaseInitAlt)
		} else {
			phaseInitAlt = float64(ac.Flight.CruiseAlt)
			if sid := ac.Flight.AssignedSID; sid != nil && sid.Exit.ConstraintAlt > 0 {
				phaseInitAlt = float64(sid.Exit.ConstraintAlt)
				if float64(ac.Flight.CruiseAlt) < phaseInitAlt {
					util.LogDebugWithLabel(ac.Registration, "bumping scheduled cruise altitude from %d to %d as assigned SID is higher",
						ac.Flight.CruiseAlt, int(phaseInitAlt))
					ac.Flight.CruiseAlt = int(phaseInitAlt)
				}
			} else {
				phaseInitAlt = atc.GetMinSafeAltitude(
					math.Max(
						float64(constants.DefaultDepartureExitCruiseEntryAltFt),
						float64(ac.Flight.CruiseAlt)), ap)
			}
		}

	case flightphase.Arrival:
		// Catch en-route spawns that skip cruise entirely and pop up right inside the Arrival sector
		if ac.Flight.Position.Altitude > 0 && ac.Flight.Phase.InitialAltitude == 0.0 {
			// if we spawned mid-air inside the Arrival phase, the theoretical starting
			// altitude of this phase is the cruise altitude ceiling
			if ac.Flight.CruiseAlt > 0 {
				phaseInitAlt = float64(ac.Flight.CruiseAlt)
			} else if star := ac.Flight.AssignedSTAR; star != nil && star.Entry.ConstraintAlt > 0 {
				phaseInitAlt = float64(star.Entry.ConstraintAlt)
			} else {
				phaseInitAlt = atc.GetMinSafeAltitude(float64(constants.DefaultCruiseExitArrivalEntryAltFt), ap)
			}
			util.LogDebugWithLabel(ac.Registration, "En-route spawn detected in Arrival: setting theoretical baseline entry altitude to %f", phaseInitAlt)
		} else {
			if star := ac.Flight.AssignedSTAR; star != nil && star.Entry.ConstraintAlt > 0 {
				phaseInitAlt = float64(star.Entry.ConstraintAlt)
			} else {
				phaseInitAlt = atc.GetMinSafeAltitude(float64(constants.DefaultCruiseExitArrivalEntryAltFt), ap)
			}
		}

	case flightphase.Approach:
		// Check if this is an en-route spawn injected directly into the Approach sector
		if ac.Flight.Position.Altitude > 0 && ac.Flight.Phase.InitialAltitude == 0.0 {
			// Anchor to the true theoretical baseline computed by the spawner block
			if star := ac.Flight.AssignedSTAR; star != nil && star.Exit.ConstraintAlt > 0 {
				phaseInitAlt = float64(star.Exit.ConstraintAlt)
			} else {
				phaseInitAlt = atc.GetElevationAdjustedAltitude(constants.DefaultArrivalExitApproachEntryAltFt, ap, rwy, 500.0)
			}
			util.LogDebugWithLabel(ac.Registration, "En-route spawn detected in Approach: setting theoretical baseline altitude to %f", phaseInitAlt)
		} else {
			// Standard progressive runtime transition from Arrival -> Approach
			if star := ac.Flight.AssignedSTAR; star != nil && star.Exit.ConstraintAlt > 0 {
				phaseInitAlt = float64(star.Exit.ConstraintAlt)
			} else {
				phaseInitAlt = atc.GetElevationAdjustedAltitude(constants.DefaultArrivalExitApproachEntryAltFt, ap, rwy, 500.0)
			}
		}

	case flightphase.Final:
		if rwy != nil && rwy.FAFalt > 0 {
			phaseInitAlt = float64(rwy.FAFalt)
			util.LogDebugWithLabel(ac.Registration, "FAF detected - phase init altitude is %f", phaseInitAlt)
		} else {
			phaseInitAlt = atc.GetElevationAdjustedAltitude(constants.DefaultApproachExitFinalEntryAltFt, ap, rwy, 500.0)
			util.LogDebugWithLabel(ac.Registration, "no FAF detected - phase init altitude defaulted to %f", phaseInitAlt)
		}
	}

	if phaseInitAlt == 0.0 {
		phaseInitAlt = ap.Elevation
	}

	ac.Flight.Phase.InitialAltitude = phaseInitAlt
	util.LogDebugWithLabel(ac.Registration, "initial altitude for beginning of phase %s is %f", flightphase.FlightPhase(phase).String(),
		ac.Flight.Phase.InitialAltitude)
}

func (e *D9TrafficEngine) CheckForSubPhaseChange(ac *atc.Aircraft) {

	// if last check position has not yet been set, set it now so that we have something to compare against and return
	if ac.Flight.LastCheckedPosition.Lat == 0 && ac.Flight.LastCheckedPosition.Long == 0 {
		ac.Flight.LastCheckedPosition = ac.Flight.Position
		return
	}

	switch flightphase.FlightPhase(ac.Flight.Phase.Current) {
	case flightphase.Cruise:
		// check for possible sector change
		e.CheckForCruiseSectorChange(ac)
		// check for TOD
		e.CheckForTOD(ac)
	}
}

func (e *D9TrafficEngine) CheckForTOD(ac *atc.Aircraft) {
	//NOOP
}

func getActiveAircraftKey(ac *atc.Aircraft) string {
	return fmt.Sprintf("%s_%d", ac.Registration, ac.Flight.Number)
}

func (e *D9TrafficEngine) updateActiveAircraft(relevantICAOs []string) {

	currSimZTime := e.AtcService.GetCurrentZuluTime()

	// Prioritise updating aircraft not in Approach or Holding phases first.
	// This is to ensure aircraft in Approach or Holding phases only take
	// collision avoidance action after all other aircraft have run their collision detection.
	// We'd rather aircraft in other phases take avoidance action first if possible.
	var firstPass []*atc.Aircraft
	var secondPass []*atc.Aircraft

	for _, ac := range e.ActiveAircraft {
		if ac == nil || ac.Flight.Schedule == nil {
			continue
		}
		userPos := e.AtcService.UserState.Position
		if userPos.Lat != 0 || userPos.Long != 0 {
			distanceNM := geometry.DistNM(userPos.Lat, userPos.Long, ac.Flight.Position.Lat, ac.Flight.Position.Long)
			if distanceNM > e.monitoringRadiusNM() {
				util.LogWithLabel(ac.Registration,
					"removing aircraft from monitoring - position is %0.1f NM from user (radius %0.1f NM)",
					distanceNM, e.monitoringRadiusNM())
				e.removeActiveAircraft(ac)
				continue
			}
		}
		ph := flightphase.FlightPhase(ac.Flight.Phase.Current)
		if ph == flightphase.Approach || ph == flightphase.Holding {
			secondPass = append(secondPass, ac)
		} else {
			firstPass = append(firstPass, ac)
		}
	}

	ordered := append(firstPass, secondPass...)

	for _, ac := range ordered {
		f := ac.Flight.Schedule
		if f == nil {
			continue
		}

		// We determine the current/next relevant airport based on flight phase class
		var airport *atc.Airport
		var targetICAO string
		if ac.Flight.Phase.Class >= flightclass.Cruising {
			targetICAO = f.IcaoDest
		} else {
			targetICAO = f.IcaoOrigin
		}
		airport = e.AtcService.Airports[targetICAO]

		// --- D9 Collision Avoidance: pre-movement detection & maneuver advancement ---
		// If aircraft already executing a maneuver, advance it and skip other updates for this tick.
		if ac.Flight.ActiveManeuver != nil {
			// advance maneuver using current sim time; heading will be used in normal position update below
			e.advanceCollisionManeuver(ac, currSimZTime)
			continue
		} else {
			threat := e.detectCollisionThreat(ac)
			if threat != nil {
				util.LogDebugWithLabel(ac.Registration, "collision threat detected %s - taking avoidance action", threat.Registration)
				if ac.Flight.Phase.Current == flightphase.Final.Index() {
					// transition to missed approach if in final and a threat is detected
					e.transitionToPhase(ac, flightphase.GoAround, 0, 0)
					e.updateGoAroundPosition(ac, airport)
					continue
				}
				e.startCollisionManeuver(ac, threat)
				// update TargetHeading for phrase correctness only - collision maneuver logic does not use this value
				if ac.Flight.ActiveManeuver.Direction == atc.ManeuverDirectionLeft {
					ac.Flight.TargetHeading = geometry.NormalizeHeading(ac.Flight.TargetHeading - collisionManeuverHeadingOffset)
				} else {
					ac.Flight.TargetHeading = geometry.NormalizeHeading(ac.Flight.TargetHeading + collisionManeuverHeadingOffset)
				}
				e.triggerPhrase(ac)
				e.advanceCollisionManeuver(ac, currSimZTime)
				continue
			}
		}

		switch flightphase.FlightPhase(ac.Flight.Phase.Current) {
		case flightphase.Unknown:
			// should never happen
			util.LogWarnWithLabel(ac.Registration, "unexpected flight phase of unknown - cannot update status")
			continue

		// --- DEPARTURE FLOW ---
		case flightphase.Parked:
			// Check for Startup transition
			if ac.Flight.Phase.Class == flightclass.PostflightParked {
				e.endFlight(ac) // Cleanup logic
				continue
			}
			if currSimZTime.After(ac.Flight.Phase.EstimatedNextTransition) {
				dur := (DMINUS_STARTUP_MINS - DMINUS_TAXIOUT_MINS) * 60
				e.transitionToPhase(ac, flightphase.Startup, dur, STARTUP_JITTER_SECONDS)
			}

		case flightphase.Startup:
			// Check for TaxiOut transition
			if currSimZTime.After(ac.Flight.Phase.EstimatedNextTransition) {
				ac.Flight.AssignedRunway = e.AirportConfig[airport.ICAO].Departure
				ac.Flight.AssignedRunwayName = ac.Flight.AssignedRunway.Name
				e.AtcService.AssignSID(ac, airport, ac.Flight.AssignedRunway)
				e.AtcService.AssignRunwayAccessPoint(ac, airport, atc.DEPARTURE_CONTEXT)
				if ac.Flight.AssignedParkingSpot != nil {
					e.releaseParking(f.IcaoOrigin, ac.Flight.AssignedParkingSpot)
				}
				e.transitionToPhase(ac, flightphase.TaxiOut, 0, 0)
			}

		case flightphase.TaxiOut:
			// Position-driven Takeoff transition: only transition when position indicates arrival at runway
			if ac.Flight.Phase.PositionComplete {
				if !e.getRunwayLock(airport, ac.Flight.AssignedRunway, ac) {
					util.LogWithLabel(ac.Registration, "active departure runway %s is occupied at %s - remaining in TaxiOut phase",
						ac.Flight.AssignedRunwayName, airport.ICAO)
					continue
				}
				// runway config protection: if there are any aircraft in approach, final or braking phases for the reciprocal runway, hold this aircraft in taxiout until the approach/final aircraft have cleared the runway
				if e.isRunwayPendingArrivals(airport, getReciprocalName(ac.Flight.AssignedRunway.Name)) {
					util.LogWithLabel(ac.Registration, "active departure runway %s has pending traffic at %s - remaining in TaxiOut phase",
						ac.Flight.AssignedRunwayName, airport.ICAO)
					continue
				}
				e.transitionToPhase(ac, flightphase.Takeoff, 0, 0)
				rwy := ac.Flight.AssignedRunway
				if rwy != nil {
					ac.Flight.Position.Lat = rwy.Lat
					ac.Flight.Position.Long = rwy.Lon
					ac.Flight.Position.Heading = geometry.NormalizeHeading(rwy.Heading)
					ac.Flight.Position.Altitude = atc.GetElevation(airport, rwy)
				} else {
					util.LogWarnWithLabel(ac.Registration,
						"unable to position aircraft at runway threshold - runway %s not found at airport %s",
						ac.Flight.AssignedRunwayName, airport.ICAO)
				}
				e.updateLinearPosition(ac, airport)
			} else {
				e.updateTaxiPosition(ac, airport, true)
			}

		case flightphase.Takeoff:
			// Position-driven Climbout transition
			if ac.Flight.Phase.PositionComplete {
				e.releaseRunwayLock(airport, ac.Flight.AssignedRunway, ac)
				e.transitionToPhase(ac, flightphase.Climbout, 0, 0)
			}
			e.updateLinearPosition(ac, airport)

		case flightphase.Climbout:
			// Position-driven Departure transition
			if ac.Flight.Phase.PositionComplete {
				e.transitionToPhase(ac, flightphase.Departure, 0, 0)
			}
			e.updateLinearPosition(ac, airport)

		case flightphase.Departure:
			// Position-driven Cruise transition
			if ac.Flight.Phase.PositionComplete {
				e.transitionToPhase(ac, flightphase.Cruise, 0, 0)
				e.updateCruisePosition(ac)
			} else {
				e.updateLinearPosition(ac, airport)
			}

		case flightphase.Cruise:
			// 1. Run the cruise kinematics step.
			// If the aircraft breaches the TOD window or the target boundary,
			// updateCruisePosition will set ac.Flight.Phase.Current = flightphase.Arrival.Index()
			// or set ac.Flight.Phase.PositionComplete = true.
			e.updateCruisePosition(ac)

			// 2. Check both conditions for an Arrival transition
			isArrivalTransition := ac.Flight.Phase.PositionComplete ||
				ac.Flight.Phase.Current == flightphase.Arrival.Index()

			if isArrivalTransition {
				// Transition
				e.transitionToPhase(ac, flightphase.Arrival, 0, 0)

				util.LogWithLabel(ac.Registration, "[CHAIN-TICK] Commencing arrival into %s (position-driven advance). Forwarding frames.", f.IcaoDest)

				// 3. CHAIN-TICK: Instantly pass control over to the linear tracker
				// within the same frame loop so it computes its next target position immediately.
				e.updateLinearPosition(ac, airport)
			}

		case flightphase.Arrival:
			// Position-driven Approach transition
			if ac.Flight.Phase.PositionComplete {
				// assign active runway
				ac.Flight.AssignedRunway = e.AirportConfig[airport.ICAO].Arrival
				//if nil - we are not concerned with this airport, so we can cull this flight from the active list
				if ac.Flight.AssignedRunway == nil {
					util.LogWithLabel(ac.Registration, "no active airport flow configuration found for %s - terminating flight", airport.ICAO)
					e.endFlight(ac)
					continue
				}
				ac.Flight.AssignedRunwayName = ac.Flight.AssignedRunway.Name

				// Check for arrival saturation conditions
				approachCount, holdingCount, _ := e.getArrivalSaturationStats(ac, airport)
				if approachCount > MAX_APPROACH_ON_APPROACH || holdingCount > 0 {
					// Send to hold due to traffic management constraints
					e.sendToHold(ac, airport)
				} else {
					// Sector clean and empty: proceed straight to approach flow
					e.transitionToPhase(ac, flightphase.Approach, 0, 0)
					e.updateLinearPosition(ac, airport)
				}
			} else {
				e.updateLinearPosition(ac, airport)
			}

		case flightphase.Holding:
			// Safety Check: Guard against unassigned or broken holding structures
			if ac.Flight.Holding == nil || ac.Flight.Holding.AssignedHoldIdent == "" {
				// route straight to approach
				ac.Flight.Phase.PositionComplete = true
				e.transitionToPhase(ac, flightphase.Approach, 0, 0)
				e.updateLinearPosition(ac, airport)
			} else {
				// Normal operational path
				// assign active runway
				ac.Flight.AssignedRunway = e.AirportConfig[airport.ICAO].Arrival
				ac.Flight.AssignedRunwayName = ac.Flight.AssignedRunway.Name
				e.updateHoldingPosition(ac, e.AirportConfig[airport.ICAO].Arrival)
			}

		case flightphase.Approach:
			// Position-driven Final transition
			if ac.Flight.Phase.PositionComplete {
				e.transitionToPhase(ac, flightphase.Final, 0, 0)
			}
			e.updateLinearPosition(ac, airport)

		case flightphase.Final:
			// Position-driven Braking transition
			if ac.Flight.Phase.PositionComplete {
				if !e.getRunwayLock(airport, ac.Flight.AssignedRunway, ac) {
					// go-around
					util.LogWithLabel(ac.Registration, "on final: active arrival runway %s is occupied at %s - initiating go-around",
						ac.Flight.AssignedRunwayName, airport.ICAO)
					e.transitionToPhase(ac, flightphase.GoAround, 0, 0)
					e.updateGoAroundPosition(ac, airport)
				} else {
					// transition to braking phase
					e.assignParking(ac, airport)
					e.AtcService.AssignRunwayAccessPoint(ac, airport, atc.ARRIVAL_CONTEXT)
					e.transitionToPhase(ac, flightphase.Braking, 0, 0)
					ac.Flight.Position.Altitude = atc.GetElevation(airport, e.AirportConfig[airport.ICAO].Arrival)
					e.updateLinearPosition(ac, airport)
				}
			} else {
				e.updateLinearPosition(ac, airport)
			}

		case flightphase.GoAround:
			if ac.Flight.Phase.PositionComplete {
				e.transitionToPhase(ac, flightphase.Approach, 0, 0)
				e.updateLinearPosition(ac, airport)
			} else {
				e.updateGoAroundPosition(ac, airport)
			}

		case flightphase.Braking:
			if ac.Flight.Phase.PositionComplete {
				e.releaseRunwayLock(airport, e.AirportConfig[airport.ICAO].Arrival, ac)
				e.transitionToPhase(ac, flightphase.TaxiIn, 0, 0)
				e.updateTaxiPosition(ac, airport, false)
			} else {
				e.updateLinearPosition(ac, airport)
			}

		case flightphase.TaxiIn:
			// Position-driven TaxiIn->Shutdown
			if ac.Flight.Phase.PositionComplete {
				e.positionAtDestParking(ac)
				dur := (AMINUS_TAXIIN_MINS - AMINUS_SHUTDOWN_MINS) * 60
				e.transitionToPhase(ac, flightphase.Shutdown, dur, SHUTDOWN_JITTER_SECONDS)
			} else {
				e.updateTaxiPosition(ac, airport, false)
			}

		case flightphase.Shutdown:
			if currSimZTime.After(ac.Flight.Phase.EstimatedNextTransition) {
				e.positionAtDestParking(ac)
				dur := (AMINUS_SHUTDOWN_MINS - AMINUS_PARKED_MINS) * 60
				e.transitionToPhase(ac, flightphase.Parked, dur, PARKED_JITTER_SECONDS)
			}
		}

		// Precautionary measure
		if !e.initialised {
			ac.Flight.Phase.PositionComplete = false
		}

		// --- LOGGING & STATE SYNC ---
		if ac.Flight.Phase.Current != ac.Flight.Phase.Previous {
			// phase has changed
			logMsg := ""
			if e.initialised {
				e.AtcService.NotifyFlightPhaseChange(ac)
				logMsg = "flight %d changed phase from %s to %s. Position is lat: %0.6f, lng: %0.6f, alt: %0.6f, hdg: %d estimated next transition at %v"
			} else {
				logMsg = "flight %d silently initialised with previous phase %s and current phase %s. Position is lat: %0.6f, lng: %0.6f, alt: %0.6f, hdg: %d next transition at %v"
			}

			util.LogWithLabel(ac.Registration,
				logMsg,
				ac.Flight.Number,
				flightphase.FlightPhase(ac.Flight.Phase.Previous).String(),
				flightphase.FlightPhase(ac.Flight.Phase.Current).String(),
				ac.Flight.Position.Lat,
				ac.Flight.Position.Long,
				ac.Flight.Position.Altitude,
				int(ac.Flight.Position.Heading),
				ac.Flight.Phase.EstimatedNextTransition.Format(time.RFC3339),
			)

			// IMPORTANT: lock in phase change for subsequent frames
			ac.Flight.Phase.Previous = ac.Flight.Phase.Current

		} else {
			util.LogDebugWithLabel(ac.Registration, "flight %d remains in phase %s. Position is lat: %0.6f, lng: %0.6f, alt: %0.6f, hdg: %d estimated next transition at %v",
				ac.Flight.Number,
				flightphase.FlightPhase(ac.Flight.Phase.Current).String(),
				ac.Flight.Position.Lat,
				ac.Flight.Position.Long,
				ac.Flight.Position.Altitude,
				int(ac.Flight.Position.Heading),
				ac.Flight.Phase.EstimatedNextTransition.Format(time.RFC3339),
			)
			// check for subphases
			e.CheckForSubPhaseChange(ac)
		}

		ac.Flight.Phase.LastUpdateTime = e.AtcService.GetCurrentZuluTime()
	}

	e.initialised = true
}

func (e *D9TrafficEngine) sendToHold(ac *atc.Aircraft, airport *atc.Airport) {
	e.AtcService.AssignHold(ac, airport.ICAO, true)
	e.transitionToPhase(ac, flightphase.Holding, 0, 0)
	e.updateHoldingPosition(ac, e.AirportConfig[airport.ICAO].Arrival)
}

func (e *D9TrafficEngine) transitionToPhase(ac *atc.Aircraft, next flightphase.FlightPhase, baseSecs int, jitterSecs int) {

	currSimZTime := e.AtcService.GetCurrentZuluTime()
	ac.Flight.Phase.Current = next.Index()
	ac.Flight.Phase.Transition = currSimZTime

	// Capture the 'Exit' altitude of the current phase to be the 'Start' of the next
	ac.Flight.Phase.InitialAltitude = ac.Flight.Position.Altitude
	if ac.Flight.Phase.InitialAltitude <= 0 {
		e.assignPhaseInitialAltitude(ac, next.Index())
	}

	ac.Flight.Phase.TotalDuration = 0
	// only set estimated durations for specific phases here, others are set in the linear/cruise upate functions
	if (ac.Flight.Phase.Current <= flightphase.Startup.Index() ||
		ac.Flight.Phase.Current >= flightphase.Shutdown.Index()) || ac.Flight.Phase.Current == flightphase.Holding.Index() {

		// Ensure we have at least a larger duration than the jitter
		if baseSecs <= 0 {
			baseSecs = jitterSecs + 1
		}
		// Apply jitter
		actualSecs := baseSecs
		if jitterSecs > 0 {
			actualSecs += (rand.IntN((jitterSecs*2)+1) - jitterSecs)
		}
		dur := time.Duration(actualSecs) * time.Second
		ac.Flight.Phase.TotalDuration = dur
		ac.Flight.Phase.EstimatedNextTransition = currSimZTime.Add(dur)
	}

	// reset any position-driven completion marker when entering a new phase
	ac.Flight.Phase.PositionComplete = false
	e.AtcService.SetFlightPhaseClass(ac)
}

func (e *D9TrafficEngine) assignParking(ac *atc.Aircraft, airport *atc.Airport) {
	spot := e.findAvailableParking(airport, ac.SizeClass, ac.Flight.Airline.ICAO)
	if spot != nil {
		ac.Flight.AssignedParkingSpot = spot
		ac.Flight.AssignedParkingName = spot.Name
		e.OccupiedParking[fmt.Sprintf("%s_%s", airport.ICAO, spot.Name)] = ac.Registration
		spot.IsOccupied = true
	}
}

// updateLinearPosition handles the position updates for Takeoff, Climbout, Departure, Arrival, Approach, Final, and Braking phases.
// The provided airport should be the relevant airport for the current phase (origin for departure phases, destination for arrival phases) as the logic relies on runway and procedure data from that airport.
func (e *D9TrafficEngine) updateLinearPosition(ac *atc.Aircraft, ctxAp *atc.Airport) {
	currSimZTime := e.AtcService.GetCurrentZuluTime()

	// Establish default frame slice
	deltaTimeSec := getLastUpdateDeltaTimeSec(ac, currSimZTime)

	ac.Flight.Phase.LastUpdateTime = currSimZTime

	phase := flightphase.FlightPhase(ac.Flight.Phase.Current)
	phaseInitAlt := ac.Flight.Phase.InitialAltitude

	rwy := ac.Flight.AssignedRunway
	if rwy == nil {
		util.LogErrWithLabel(ac.Registration, "updateLinearPosition failed - no runway assigned")
		return
	}

	rwyLengthNM := constants.RunwayLengthNM
	if rwy.Length > 0 {
		rwyLengthNM = rwy.Length * constants.MetersToNM
	}

	var startPos, targetPos atc.Position
	var targetAlt float64
	var targetHeading float64
	var FAFDistNM float64

	// STEP 1A. Establish Static Phase Boundaries (Anchors remains unchanged)
	switch phase {
	case flightphase.Takeoff:
		// Start roll at the taxi-to-runway access point if available, otherwise use runway threshold
		if ac.Flight.DepartureAccess != nil {
			startPos = atc.Position{Lat: ac.Flight.DepartureAccess.Coord.Lat, Long: ac.Flight.DepartureAccess.Coord.Lon}
		} else {
			startPos = atc.Position{Lat: rwy.Lat, Long: rwy.Lon}
		}

		// Target is ALWAYS projected down the runway length along the runway heading line
		targetPos.Lat, targetPos.Long = geometry.Project(rwy.Lat, rwy.Lon, rwy.Heading, rwyLengthNM)

		targetAlt = atc.GetElevationAdjustedAltitude(constants.DefaultTakeOffExitClimboutEntryAltFt, ctxAp, rwy, 100.0)
		targetHeading = rwy.Heading

	case flightphase.Climbout:
		startPos.Lat, startPos.Long = geometry.Project(rwy.Lat, rwy.Lon, rwy.Heading, rwyLengthNM)

		if sid := ac.Flight.AssignedSID; sid != nil && sid.Entry != nil && sid.Entry.Fix != nil && sid.Entry.Fix.Lat != 0 {
			targetPos = atc.Position{Lat: sid.Entry.Fix.Lat, Long: sid.Entry.Fix.Lon}

			if sid.Entry.ConstraintAlt > 0 {
				targetAlt = float64(sid.Entry.ConstraintAlt)
			} else {
				targetAlt = 0.0
			}

			// If the valid SID fix is too close to the runway end, project the target forward
			// so the kinematics engine has space to fly, but KEEP the procedure's targetAlt
			distToEntry := geometry.DistNM(rwy.Lat, rwy.Lon, targetPos.Lat, targetPos.Long)
			if distToEntry < 3.0 {
				targetPos.Lat, targetPos.Long = geometry.Project(rwy.Lat, rwy.Lon, rwy.Heading, constants.DefaultClimbExitDepartureEntryNM)
				util.LogDebugWithLabel(ac.Registration,
					"[CLIMBOUT-GUARD] SID fix %s too close (%0.2f NM). Projecting %f corridor tracking targetAlt %0.0f ft.",
					sid.Entry.Fix.Ident, distToEntry, constants.DefaultClimbExitDepartureEntryNM, targetAlt)
			}

		} else {
			// Fallback when no SID is present
			targetPos.Lat, targetPos.Long = geometry.Project(rwy.Lat, rwy.Lon, rwy.Heading, constants.DefaultClimbExitDepartureEntryNM)
		}

		targetHeading = rwy.Heading

		// default altitude protection
		if targetAlt == 0.0 {
			targetAlt = atc.GetElevationAdjustedAltitude(constants.DefaultClimbExitDepartureEntryAltFt, ctxAp, rwy, 500.0)
		}

	case flightphase.Departure:
		// Default fallbacks
		startPos.Lat, startPos.Long = geometry.Project(rwy.Lat, rwy.Lon, rwy.Heading, constants.DefaultClimbExitDepartureEntryNM)
		targetPos.Lat, targetPos.Long = geometry.Project(rwy.Lat, rwy.Lon, rwy.Heading, constants.DefaultDepartureExitCruiseEntryNM)

		if sid := ac.Flight.AssignedSID; sid != nil {
			if sid.Entry.Fix.Lat != 0 {
				startPos = atc.Position{Lat: sid.Entry.Fix.Lat, Long: sid.Entry.Fix.Lon}
			}
			if sid.Exit.Fix.Lat != 0 {
				targetPos = atc.Position{Lat: sid.Exit.Fix.Lat, Long: sid.Exit.Fix.Lon}
				targetAlt = float64(sid.Exit.ConstraintAlt)
			}
		}

		// --- Dynamic Track Miles Reset for Departure Transitions ---
		// If the plane has overshot or is sitting far from the original startPos,
		// clamp the progress ratio to 0.0000. Force startPos to the plane's
		// *actual* position on frame zero of the phase to reset the tracking scale.
		if ac.Flight.Phase.Previous != ac.Flight.Phase.Current {
			startPos = ac.Flight.Position
			util.LogDebugWithLabel(ac.Registration,
				"[DEPARTURE-INIT] Resetting segment startPos to current aircraft position to preserve tracking ratios.")
		}

		targetHeading = geometry.CalculateBearing(ac.Flight.Position.Lat, ac.Flight.Position.Long, targetPos.Lat, targetPos.Long)
		if targetAlt == 0 {
			targetAlt = atc.GetMinSafeAltitude(float64(constants.DefaultDepartureExitCruiseEntryAltFt), ctxAp)
		}

	case flightphase.Arrival:
		targetAlt = atc.GetElevationAdjustedAltitude(constants.DefaultArrivalExitApproachEntryAltFt, ctxAp, rwy, 500.0)
		if star := ac.Flight.AssignedSTAR; star != nil && star.Entry.Fix.Lat != 0 {
			startPos = atc.Position{Lat: star.Entry.Fix.Lat, Long: star.Entry.Fix.Lon}
			if star.Exit.Fix.Lat != 0 {
				targetPos = atc.Position{Lat: star.Exit.Fix.Lat, Long: star.Exit.Fix.Lon}
				if star.Exit.ConstraintAlt > 0.0 {
					targetAlt = float64(star.Exit.ConstraintAlt)
				}
			} else {
				// DEFENSIVE FALLBACK: STAR entry is valid, but exit fix is corrupted/zero.
				util.LogWarnWithLabel(ac.Registration, "STAR %s has no valid exit fix. Falling back targetPos to standard approach entry gate.", star.Name)

				routeBearing := geometry.CalculateBearing(startPos.Lat, startPos.Long, ctxAp.Lat, ctxAp.Lon)
				targetLat, targetLon := geometry.Project(ctxAp.Lat, ctxAp.Lon, routeBearing, constants.DefaultArrivalExitApproachEntryNM)

				targetPos = atc.Position{Lat: targetLat, Long: targetLon}
			}
		} else {
			originAp := e.AtcService.Airports[ac.Flight.Origin]
			routeBearing := geometry.CalculateBearing(originAp.Lat, originAp.Lon, ctxAp.Lat, ctxAp.Lon)
			reverseRouteBearing := geometry.NormalizeHeading(routeBearing + 180.0)

			startLat, startLon := geometry.Project(ctxAp.Lat, ctxAp.Lon, reverseRouteBearing, 150.0)
			startPos = atc.Position{Lat: startLat, Long: startLon}

			targetLat, targetLon := geometry.Project(ctxAp.Lat, ctxAp.Lon, reverseRouteBearing, constants.DefaultArrivalExitApproachEntryNM)
			targetPos = atc.Position{Lat: targetLat, Long: targetLon}
		}
		targetHeading = geometry.CalculateBearing(startPos.Lat, startPos.Long, targetPos.Lat, targetPos.Long)

	case flightphase.Approach:
		if star := ac.Flight.AssignedSTAR; star != nil && star.Exit.Fix.Lat != 0 {
			startPos = atc.Position{Lat: star.Exit.Fix.Lat, Long: star.Exit.Fix.Lon}
		} else {
			centerline15NMLat, centerline15NMLon := geometry.Project(rwy.Lat, rwy.Lon, geometry.NormalizeHeading(rwy.Heading+180.0), constants.DefaultArrivalExitApproachEntryNM)
			offsetHeading := geometry.NormalizeHeading(rwy.Heading + 90.0)
			if len(ac.Registration) > 0 && ac.Registration[len(ac.Registration)-1]%2 == 0 {
				offsetHeading = geometry.NormalizeHeading(rwy.Heading - 90.0)
			}
			startPos.Lat, startPos.Long = geometry.Project(centerline15NMLat, centerline15NMLon, offsetHeading, constants.InterceptLOCSegmentANM)
		}

		FAFDistNM := constants.DefaultApproachExitFinalEntryNM
		if rwy.FAFdistNM > 0 {
			FAFDistNM = rwy.FAFdistNM
		}
		targetPos.Lat, targetPos.Long = geometry.Project(rwy.Lat, rwy.Lon, geometry.NormalizeHeading(rwy.Heading+180.0), FAFDistNM)

		targetAlt = float64(rwy.FAFalt)
		if targetAlt == 0 {
			if rwy.ThresholdElevation > 0 {
				targetAlt = atc.CalculateFAFAlt(rwy.ThresholdElevation, FAFDistNM)
			} else {
				targetAlt = atc.GetElevationAdjustedAltitude(constants.DefaultApproachExitFinalEntryAltFt, ctxAp, rwy, 100.0)
			}
		}
		util.LogDebugWithLabel(ac.Registration, "FAFDistNM: %f targetAlt: %f", FAFDistNM, targetAlt)

	case flightphase.Final:
		start := constants.DefaultApproachExitFinalEntryNM
		if rwy.FAFdistNM > 0 {
			start = rwy.FAFdistNM
		}
		startPos.Lat, startPos.Long = geometry.Project(rwy.Lat, rwy.Lon, geometry.NormalizeHeading(rwy.Heading+180.0), start)
		targetPos = atc.Position{Lat: rwy.Lat, Long: rwy.Lon}
		targetAlt = atc.GetElevation(ctxAp, rwy)
		targetHeading = rwy.Heading

	case flightphase.Braking:
		startPos = atc.Position{Lat: rwy.Lat, Long: rwy.Lon}
		targetAlt = atc.GetElevation(ctxAp, rwy)
		targetHeading = rwy.Heading
		if ac.Flight.ArrivalAccess != nil {
			targetPos.Lat = ac.Flight.ArrivalAccess.Coord.Lat
			targetPos.Long = ac.Flight.ArrivalAccess.Coord.Lon
			util.LogDebugWithLabel(ac.Registration, "BREAKING_DATA: runway start lat: %0.6f lon: %0.6f target lat: %0.6f lon: %0.6f heading %d runway exit: %s",
				startPos.Lat, startPos.Long, targetPos.Lat, targetPos.Long, int(targetHeading), ac.Flight.ArrivalAccess.Name)
		} else {
			targetPos.Lat, targetPos.Long = geometry.Project(rwy.Lat, rwy.Lon, rwy.Heading, rwyLengthNM*0.75)
			util.LogDebugWithLabel(ac.Registration, "BREAKING_DATA: runway start lat: %0.6f lon: %0.6f target lat: %0.6f lon: %0.6f heading %d",
				startPos.Lat, startPos.Long, targetPos.Lat, targetPos.Long, int(targetHeading))
		}
	}
	ac.Flight.TargetAltitude = targetAlt

	// --- STEP 1B: DEFENSIBLY VERIFY POSITION INITIALIZATION ---
	if ac.Flight.Position.Lat == 0 && ac.Flight.Position.Long == 0 {
		util.LogErrWithLabel(ac.Registration, "CRITICAL: Flight entered kinematic loop without valid coordinates. Dropping frame.")
		return
	}

	// --- IMPORTANT! SYSTEM INJECTION PROGRESSION SYNCHRONIZATION ---
	if ac.Flight.Phase.Previous == flightphase.Unknown.Index() {
		util.LogDebugWithLabel(ac.Registration, "spawn detected in updateLinearPosition - setting previous phase to current to prevent transition trigger on first pass")
		ac.Flight.Phase.Previous = flightphase.FlightPhase(ac.Flight.Phase.Current).Index()
	}

	// 2. Calculate Distance Progressions Strictly from Current Positions
	phaseTotalDist := geometry.DistNM(startPos.Lat, startPos.Long, targetPos.Lat, targetPos.Long)
	speedKts := e.getPhaseGroundSpeedKts(ac.SizeClass, phase)
	ac.Flight.GroundSpeed = speedKts

	distanceMovedThisTick := speedKts * (deltaTimeSec / 3600.0)
	currentDistToTarget := geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, targetPos.Lat, targetPos.Long)

	if phase == flightphase.Approach {
		ac.Flight.Position.Lat, ac.Flight.Position.Long = geometry.Project(ac.Flight.Position.Lat, ac.Flight.Position.Long, ac.Flight.Position.Heading, distanceMovedThisTick)
		// set heading
		e.SetLocalizerInterceptHeading(ac, rwy.Lat, rwy.Lon, rwy.Heading, deltaTimeSec, FAFDistNM)
		if ac.Flight.Phase.PositionComplete {
			ac.Flight.Position.Heading = rwy.Heading
			ac.Flight.TargetHeading = rwy.Heading
			ac.Flight.TargetDistance = 0.0
			util.LogWithLabel(ac.Registration, "Approach segment boundary breached (dist: %f NM). Transitioning to Final.", geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, targetPos.Lat, targetPos.Long))
			return
		}

		if currentDistToTarget > 0 {
			altitudeToLose := ac.Flight.Position.Altitude - targetAlt
			if altitudeToLose > 0 {
				descentStep := (altitudeToLose / currentDistToTarget) * distanceMovedThisTick
				maxVerticalStepFt := 1500.0 * (deltaTimeSec / 60.0)
				if descentStep > maxVerticalStepFt {
					descentStep = maxVerticalStepFt
				}
				ac.Flight.Position.Altitude -= descentStep
			}
		}

		airportElev := atc.GetElevation(ctxAp, rwy)
		segmentFloor := airportElev + 1000.0
		if segmentFloor < airportElev {
			segmentFloor = airportElev
		}
		if ac.Flight.Position.Altitude < segmentFloor {
			ac.Flight.Position.Altitude = segmentFloor
		}
	} else {
		// --- General Linear Phase Tracking Step ---
		targetHeading = geometry.CalculateBearing(ac.Flight.Position.Lat, ac.Flight.Position.Long, targetPos.Lat, targetPos.Long)
		// Smoothly track heading changes
		applySmoothTurnHeading(ac, targetHeading, 3.0, deltaTimeSec)
		// use the current heading to project the next position
		ac.Flight.Position.Lat, ac.Flight.Position.Long = geometry.Project(ac.Flight.Position.Lat, ac.Flight.Position.Long, ac.Flight.Position.Heading, distanceMovedThisTick)
		// calculate progress ratio for altitude tracking
		if phaseTotalDist > 0 {
			progRatio := 1.0 - (currentDistToTarget / phaseTotalDist)
			if progRatio < 0.0 {
				progRatio = 0.0
			} else if progRatio > 1.0 {
				progRatio = 1.0
			}

			util.LogDebugWithLabel(ac.Registration, "Phase: %s | DistToTarget: %0.4f NM | TotalPlanned: %0.4f NM | Raw Ratio: %0.4f",
				phase.String(), currentDistToTarget, phaseTotalDist, progRatio)

			switch phase {
			case flightphase.Takeoff:
				runwayElev := atc.GetElevation(ctxAp, rwy)
				ac.Flight.Position.Altitude = runwayElev + (progRatio * (targetAlt - runwayElev))
			case flightphase.Braking, flightphase.TaxiOut, flightphase.TaxiIn:
				ac.Flight.Position.Altitude = targetAlt
			default:
				intendedAlt := phaseInitAlt + (progRatio * (targetAlt - phaseInitAlt))

				// 1. Calculate time remaining to target fix in minutes
				var timeRemainingMin float64
				if speedKts > 0 {
					timeRemainingMin = (currentDistToTarget / speedKts) * 60.0
				}

				// 2. Compute the precise required vertical rate (FPM)
				var vrate float64
				if timeRemainingMin > 0 {
					altitudeDelta := targetAlt - ac.Flight.Position.Altitude
					vrate = altitudeDelta / timeRemainingMin
				}

				// --- ENFORCE baseline performance floor to prevent the shallow crawl ---
				const minClimbFloorFPM = 500.0
				const minDescentFloorFPM = -500.0

				if intendedAlt > ac.Flight.Position.Altitude && vrate < minClimbFloorFPM {
					vrate = minClimbFloorFPM
				} else if intendedAlt < ac.Flight.Position.Altitude && vrate > minDescentFloorFPM {
					vrate = minDescentFloorFPM
				}

				// 3. Global safety clamps enforced consistently in outer scope
				if vrate < -4000.0 {
					vrate = -4000.0
				}
				if vrate > 3000.0 {
					vrate = 3000.0
				}

				util.LogDebugWithLabel(ac.Registration, "TargetAlt: %0.2f | IntendedAlt: %0.2f | CalcVRate: %0.2f FPM | TimeRemaining: %0.2f Min",
					targetAlt, intendedAlt, vrate, timeRemainingMin)

				// 4. Apply frame-based kinematic step tracking intendedAlt
				if vrate == 0 || deltaTimeSec <= 0 {
					ac.Flight.Position.Altitude = intendedAlt
				} else {
					// Convert FPM to feet per second and step forward
					allowedDeltaAlt := vrate * (deltaTimeSec / 60.0)
					nextFrameAlt := ac.Flight.Position.Altitude + allowedDeltaAlt

					// Drive toward intendedAlt, clamping tightly to ensure no overshooting
					if vrate > 0 {
						ac.Flight.Position.Altitude = math.Min(intendedAlt, nextFrameAlt)
					} else {
						ac.Flight.Position.Altitude = math.Max(intendedAlt, nextFrameAlt)
					}
				}
			}
		}
		ac.Flight.TargetHeading = targetHeading
	}

	if currentDistToTarget <= distanceMovedThisTick {
		ac.Flight.Phase.PositionComplete = true
		util.LogDebugWithLabel(ac.Registration, "General linear phase %s complete. Snapped to destination fix and marking PositionComplete.", phase.String())
	} else {
		ac.Flight.Phase.EstimatedNextTransition = e.AtcService.GetCurrentZuluTime().Add(geometry.CalculateKinematicDuration(currentDistToTarget, speedKts))

		currentBearingToTarget := geometry.CalculateBearing(ac.Flight.Position.Lat, ac.Flight.Position.Long, targetPos.Lat, targetPos.Long)
		bearingDifferenceToTargetPos := math.Abs(geometry.NormalizeHeading(currentBearingToTarget) - ac.Flight.Position.Heading)
		headingBearingDifference := math.Abs(geometry.NormalizeHeading(ac.Flight.TargetHeading) - ac.Flight.Position.Heading)
		isTrackingAwayFromTarget := bearingDifferenceToTargetPos > 90.0 && bearingDifferenceToTargetPos < 270.0
		isOvershoot := isTrackingAwayFromTarget && currentDistToTarget < 1.0 && headingBearingDifference < 180.0
		posTransitionThresholdNM := 0.05
		// if phase == flightphase.Arrival  {
		// 	posTransitionThresholdNM = 1.0
		// 	if !isOvershoot && ac.Flight.TargetDistance > 0.0 && currentDistToTarget > ac.Flight.TargetDistance {
		// 		isOvershoot = true
		// 		util.LogDebugWithLabel(ac.Registration, "Arrival phase position overshoot detected")
		// 	}
		// }

		if currentDistToTarget < posTransitionThresholdNM || isOvershoot { //|| (targetPos.Lat == startPos.Lat && targetPos.Long == startPos.Long) {
			ac.Flight.Phase.PositionComplete = true
			util.LogDebugWithLabel(ac.Registration, "phase %s completed (distRemaining=%0.3fNM, overshoot=%t), transitioning state",
				phase.String(), currentDistToTarget, isOvershoot)
		}

		util.LogDebugWithLabel(ac.Registration, "targetHeading: %f isTrackingAwayFromTarget: %v bearingDifferenceToTargetPos: %f headingBearingDifference: %f currentDistToTarget: %f",
			ac.Flight.TargetHeading, isTrackingAwayFromTarget, bearingDifferenceToTargetPos, headingBearingDifference, currentDistToTarget)
	}

	if ac.Flight.Position.Lat > 90 || ac.Flight.Position.Lat < -90 {
		util.LogWarnWithLabel(ac.Registration, "Latitude out of bounds: %f during phase %s context.", ac.Flight.Position.Lat, phase)
	}

	ac.Flight.TargetDistance = currentDistToTarget

	if ac.Flight.Phase.PositionComplete {
		ac.Flight.Position.Altitude = targetAlt
		ac.Flight.Position.Lat = targetPos.Lat
		ac.Flight.Position.Long = targetPos.Long
		ac.Flight.TargetDistance = 0.0
	}
}

func (e *D9TrafficEngine) getActiveAirport(ac *atc.Aircraft) (*atc.Airport, int) {
	if ac.Flight.Phase.Class >= flightclass.Cruising {
		return e.AtcService.Airports[ac.Flight.Schedule.IcaoDest], atc.ARRIVAL_CONTEXT
	}
	return e.AtcService.Airports[ac.Flight.Schedule.IcaoOrigin], atc.DEPARTURE_CONTEXT
}

func (e *D9TrafficEngine) updateTaxiPosition(ac *atc.Aircraft, airport *atc.Airport, isOutbound bool) {
	currSimZTime := e.AtcService.GetCurrentZuluTime()

	// 1. Calculate time elapsed strictly for this discrete simulation tick frame.
	var deltaTimeSec float64 = 10.0
	if !ac.Flight.Phase.LastUpdateTime.IsZero() {
		deltaTimeSec = currSimZTime.Sub(ac.Flight.Phase.LastUpdateTime).Seconds()
		if deltaTimeSec <= 0 {
			deltaTimeSec = 10.0
		}
	}

	// 2. Resolve geographic endpoints based on direction
	var startLat, startLon, endLat, endLon, cornerLat, cornerLon float64

	if isOutbound {
		startLat = ac.Flight.AssignedParkingSpot.Lat
		startLon = ac.Flight.AssignedParkingSpot.Lon
		endLat = ac.Flight.DepartureAccess.Coord.Lat
		endLon = ac.Flight.DepartureAccess.Coord.Lon
		cornerLat, cornerLon = startLat, endLon
	} else {
		startLat = ac.Flight.ArrivalAccess.Coord.Lat
		startLon = ac.Flight.ArrivalAccess.Coord.Lon
		endLat = ac.Flight.AssignedParkingSpot.Lat
		endLon = ac.Flight.AssignedParkingSpot.Lon
		cornerLat, cornerLon = endLat, startLon
	}

	// 3. Compute Segment and Total Physical Distances
	leg1Dist := geometry.DistNM(startLat, startLon, cornerLat, cornerLon)
	leg2Dist := geometry.DistNM(cornerLat, cornerLon, endLat, endLon)
	totalPlannedDist := leg1Dist + leg2Dist

	if totalPlannedDist <= 0 {
		ac.Flight.Phase.PositionComplete = true
		ac.Flight.Phase.LastUpdateTime = currSimZTime
		ac.Flight.Phase.EstimatedNextTransition = currSimZTime
		return
	}

	// 4. Calculate step progression from size-class performance metrics
	speedKts := e.getPhaseGroundSpeedKts(ac.SizeClass, flightphase.TaxiOut)
	ac.Flight.GroundSpeed = speedKts
	distanceMovedThisTick := speedKts * (deltaTimeSec / 3600.0)

	// 5. Determine current progress by looking at how far the aircraft has physically progressed
	// along whichever leg it is currently occupying.
	distToCorner := geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, cornerLat, cornerLon)
	distToEnd := geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, endLat, endLon)

	var currentPathDistRemaining float64
	leg1Ratio := leg1Dist / totalPlannedDist

	// If the aircraft's current latitude has broken away from the start/corner latitude line,
	// or if it's closer to the end target than the corner is, it is physically on Leg 2.
	isPhysicallyOnLeg2 := geometry.DistNM(cornerLat, cornerLon, endLat, endLon) > distToEnd || math.Abs(ac.Flight.Position.Lat-startLat) > 0.0001

	if !isPhysicallyOnLeg2 {
		// Leg 1: Progress is determined by remaining distance to corner + the un-started second leg
		currentPathDistRemaining = distToCorner + leg2Dist
	} else {
		// Leg 2: Progress is strictly the remaining distance straight to the runway/gate threshold
		currentPathDistRemaining = distToEnd
	}

	progRatio := 1.0 - (currentPathDistRemaining / totalPlannedDist)
	progRatio = math.Max(0.0, math.Min(1.0, progRatio))

	// Project out the next position vector along the two-leg track
	nextProgRatio := math.Min(1.0, progRatio+(distanceMovedThisTick/totalPlannedDist))

	if nextProgRatio <= leg1Ratio {
		// Moving on Leg 1 (Gate/Access to Corner)
		var subP float64
		if leg1Ratio > 0 {
			subP = nextProgRatio / leg1Ratio
		} else {
			subP = 1.0
		}

		ac.Flight.Position.Lat = startLat + (subP * (cornerLat - startLat))
		ac.Flight.Position.Long = startLon + (subP * (cornerLon - startLon))
		ac.Flight.Position.Heading = geometry.CalculateBearing(startLat, startLon, cornerLat, cornerLon)
	} else {
		// Moving on Leg 2 (Corner to Runway/Gate Target)
		var subP float64
		leg2Ratio := 1.0 - leg1Ratio
		if leg2Ratio > 0 {
			subP = (nextProgRatio - leg1Ratio) / leg2Ratio
		} else {
			subP = 1.0
		}

		ac.Flight.Position.Lat = cornerLat + (subP * (endLat - cornerLat))
		ac.Flight.Position.Long = cornerLon + (subP * (endLon - cornerLon))
		ac.Flight.Position.Heading = geometry.CalculateBearing(cornerLat, cornerLon, endLat, endLon)
	}

	ac.Flight.Position.Altitude = airport.Elevation

	// 6. Update the Estimated Next Transition Time
	timeRemainingHours := currentPathDistRemaining / speedKts
	timeRemainingDuration := time.Duration(timeRemainingHours * float64(time.Hour))
	ac.Flight.Phase.EstimatedNextTransition = currSimZTime.Add(timeRemainingDuration)

	// 7. Position-driven transition guard
	if nextProgRatio >= 1.0 || geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, endLat, endLon) < 0.005 {
		ac.Flight.Phase.PositionComplete = true
		ac.Flight.Phase.EstimatedNextTransition = currSimZTime
		util.LogDebugWithLabel(ac.Registration, "position-driven: taxi progression boundary crossed")
	}

	// Housekeeping tick track update
	ac.Flight.Phase.LastUpdateTime = currSimZTime
}

func (e *D9TrafficEngine) updateHoldingPosition(ac *atc.Aircraft, rwy *atc.Runway) {
	if ac == nil || ac.Flight.Holding == nil {
		return
	}
	holding := ac.Flight.Holding
	if holding.AssignedHoldIdent == "" {
		return
	}
	hold := e.AtcService.GetHoldByIdent(holding.AssignedHoldIdent)
	if hold == nil {
		return
	}

	now := e.AtcService.GetCurrentZuluTime()
	deltaSeconds := getLastUpdateDeltaTimeSec(ac, now)
	ac.Flight.Phase.LastUpdateTime = now

	if !holding.ArrivedAtHoldFix {
		distance := geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, hold.Lat, hold.Lon)
		if distance > 0.5 {
			targetHeading := geometry.CalculateBearing(ac.Flight.Position.Lat, ac.Flight.Position.Long, hold.Lat, hold.Lon)
			applySmoothTurnHeading(ac, targetHeading, 3.0, deltaSeconds)
			speed := e.getPhaseGroundSpeedKts(ac.SizeClass, flightphase.Approach)
			lat, lon := geometry.Project(ac.Flight.Position.Lat, ac.Flight.Position.Long, ac.Flight.Position.Heading, speed*(deltaSeconds/3600.0))
			ac.Flight.Position.Lat, ac.Flight.Position.Long = lat, lon
			ac.Flight.TargetHeading = targetHeading
			return
		}
		holding.ArrivedAtHoldFix = true
		holding.PatternEntryTime = now
	}

	if holding.ExitingHold {
		if holding.TargetApproachFix == nil {
			ac.Flight.Phase.PositionComplete = true
			ac.Flight.Holding = nil
			return
		}
		targetHeading := geometry.CalculateBearing(ac.Flight.Position.Lat, ac.Flight.Position.Long, holding.TargetApproachFix.Lat, holding.TargetApproachFix.Lon)
		applySmoothTurnHeading(ac, targetHeading, 3.0, deltaSeconds)
		speed := math.Max(180.0, e.getPhaseGroundSpeedKts(ac.SizeClass, flightphase.Approach))
		lat, lon := geometry.Project(ac.Flight.Position.Lat, ac.Flight.Position.Long, ac.Flight.Position.Heading, speed*(deltaSeconds/3600.0))
		ac.Flight.Position.Lat, ac.Flight.Position.Long = lat, lon
		ac.Flight.TargetHeading = targetHeading
		if holding.TargetApproachFix != nil && geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, holding.TargetApproachFix.Lat, holding.TargetApproachFix.Lon) <= 0.5 {
			ac.Flight.Phase.PositionComplete = true
			ac.Flight.Holding = nil
		}
		return
	}

	inboundCourse := 0.0
	if rwy != nil {
		inboundCourse = geometry.CalculateBearing(hold.Lat, hold.Lon, rwy.Lat, rwy.Lon)
	}
	outboundCourse := geometry.NormalizeHeading(inboundCourse + 180.0)
	targetHeading := outboundCourse
	elapsed := now.Sub(holding.PatternEntryTime).Seconds()
	cycleTime := 240.0
	t := math.Mod(elapsed, cycleTime)
	if t >= 60.0 && t < 120.0 {
		targetHeading = geometry.NormalizeHeading(outboundCourse + 180.0)
	} else if t >= 120.0 && t < 180.0 {
		targetHeading = inboundCourse
	} else if t >= 180.0 {
		targetHeading = geometry.NormalizeHeading(inboundCourse + 180.0)
	}
	applySmoothTurnHeading(ac, targetHeading, 3.0, deltaSeconds)
	ac.Flight.TargetHeading = targetHeading
	speed := e.getPhaseGroundSpeedKts(ac.SizeClass, flightphase.Approach)
	lat, lon := geometry.Project(ac.Flight.Position.Lat, ac.Flight.Position.Long, ac.Flight.Position.Heading, speed*(deltaSeconds/3600.0))
	ac.Flight.Position.Lat, ac.Flight.Position.Long = lat, lon
}

func (e *D9TrafficEngine) manageHoldingReleases(relevantICAOs []string) {
	for _, icao := range relevantICAOs {
		airport := e.AtcService.GetAirportByICAO(icao)
		if airport == nil {
			continue
		}
		for _, rwy := range airport.Runways {
			if rwy == nil {
				continue
			}
			var candidates []*atc.Aircraft
			for _, ac := range e.ActiveAircraft {
				if ac == nil || ac.Flight.Holding == nil || flightphase.FlightPhase(ac.Flight.Phase.Current) != flightphase.Holding {
					continue
				}
				if ac.Flight.Destination == icao && ac.Flight.AssignedRunway != nil && ac.Flight.AssignedRunway.Name == rwy.Name && ac.Flight.Holding.ArrivedAtHoldFix && !ac.Flight.Holding.ExitingHold {
					elapsed := e.AtcService.GetCurrentZuluTime().Sub(ac.Flight.Holding.PatternEntryTime).Seconds()
					if elapsed >= 60.0 {
						candidates = append(candidates, ac)
					}
				}
			}
			if len(candidates) == 0 {
				continue
			}
			sort.Slice(candidates, func(i, j int) bool {
				return candidates[i].Flight.Holding.AssignedHoldTime.Before(candidates[j].Flight.Holding.AssignedHoldTime)
			})
			released := candidates[0]
			releasedHold := e.AtcService.GetHoldByIdent(released.Flight.Holding.AssignedHoldIdent)

			released.Flight.Holding.AssignedHoldIdent = ""
			released.Flight.Holding.ExitingHold = true
			if releasedHold != nil {
				e.reassignHoldStack(releasedHold)
			}
		}
	}
}

func (e *D9TrafficEngine) updateGoAroundPosition(ac *atc.Aircraft, airport *atc.Airport) {
	if ac == nil || airport == nil {
		return
	}
	e.AtcService.AssignHold(ac, airport.ICAO, false)
	if ac.Flight.Holding != nil && ac.Flight.Holding.AssignedHoldIdent != "" {
		e.transitionToPhase(ac, flightphase.Holding, 0, 0)
		return
	}

	now := e.AtcService.GetCurrentZuluTime()
	deltaSeconds := getLastUpdateDeltaTimeSec(ac, now)
	ac.Flight.Phase.LastUpdateTime = now
	if ac.Flight.AssignedRunway == nil {
		return
	}
	targetHeading := geometry.NormalizeHeading(ac.Flight.AssignedRunway.Heading)
	applySmoothTurnHeading(ac, targetHeading, 1.5, deltaSeconds)
	distance := 150.0 * (deltaSeconds / 3600.0)
	lat, lon := geometry.Project(ac.Flight.Position.Lat, ac.Flight.Position.Long, ac.Flight.Position.Heading, distance)
	ac.Flight.Position.Lat, ac.Flight.Position.Long = lat, lon
	targetAlt := atc.GetElevationAdjustedAltitude(constants.DefaultClimbExitDepartureEntryAltFt, airport, ac.Flight.AssignedRunway, 500.0)
	e.smoothAltitudeAdjustment(ac, targetAlt, 1500.0, deltaSeconds)
	ac.Flight.TargetHeading = targetHeading
	ac.Flight.TargetAltitude = targetAlt
}

func (e *D9TrafficEngine) reassignHoldStack(h *atc.Hold) {
	if h == nil {
		return
	}
	var stack []*atc.Aircraft
	for _, ac := range e.ActiveAircraft {
		if ac.Flight.Holding != nil && ac.Flight.Holding.AssignedHoldIdent == h.Ident+"_"+h.Region {
			stack = append(stack, ac)
		}
	}
	sort.Slice(stack, func(i, j int) bool {
		return stack[i].Flight.Holding.AssignedHoldTime.Before(stack[j].Flight.Holding.AssignedHoldTime)
	})
	for i, ac := range stack {
		ac.Flight.Holding.TargetHoldAlt = float64(h.MinAlt + i*1000)
	}
}

func (e *D9TrafficEngine) findAvailableParking(airport *atc.Airport, reqClass string, airlineICAO string) *atc.ParkingSpot {
	for pass := 0; pass < 2; pass++ {
		var candidates []*atc.ParkingSpot
		for _, spot := range airport.Parking {
			key := fmt.Sprintf("%s_%s", airport.ICAO, spot.Name)
			if spot.WidthClass < reqClass {
				continue
			}
			if _, occupied := e.OccupiedParking[key]; occupied {
				continue
			}
			if pass == 0 && airlineICAO != "" && !strings.Contains(spot.AirlineCodes, airlineICAO) {
				continue
			}
			candidates = append(candidates, spot)
		}
		if len(candidates) > 0 {
			return candidates[rand.N(len(candidates))]
		}
	}
	return nil
}

func (e *D9TrafficEngine) releaseParking(icao string, spot *atc.ParkingSpot) {
	if spot == nil {
		return
	}
	spot.IsOccupied = false
	delete(e.OccupiedParking, fmt.Sprintf("%s_%s", icao, spot.Name))
}

func (e *D9TrafficEngine) refreshRunwayConfig(ap *atc.Airport) {
	weather := e.AtcService.GetWeatherState()

	// Identify the primary active runway orientation from wind.
	var primaryRwy *atc.Runway
	highestScore := -1000.0
	for _, rwy := range ap.Runways {
		score := e.getRunwayUtilityScore(rwy, weather.Wind.Direction, weather.Wind.Speed)
		if score > highestScore {
			highestScore = score
			primaryRwy = rwy
		}
	}
	if primaryRwy == nil {
		util.LogErrWithLabel("D9TRAFFIC", "unable to determine active runway for airport %s", ap.ICAO)
		return
	}

	// Only runways in the primary wind orientation may be allocated.
	activeOrientation := int(math.Round(primaryRwy.Heading / 10.0))
	viable := e.getViableRunways(ap)
	orientations := e.groupRunwaysByOrientation(viable)
	candidates, exists := orientations[activeOrientation]
	if !exists || len(candidates) == 0 {
		candidates = []*atc.Runway{primaryRwy}
	}

	if len(candidates) == 1 {
		e.AirportConfig[ap.ICAO] = ActiveRunwaySet{
			Arrival:       candidates[0],
			Departure:     candidates[0],
			LastWindSpeed: weather.Wind.Speed,
			LastWindDir:   weather.Wind.Direction,
		}
		return
	}

	bestDeparture := e.selectBestDepartureRunway(ap, candidates, weather)
	bestArrival := e.selectBestArrivalRunway(ap, candidates, weather)
	if bestDeparture == nil {
		bestDeparture = primaryRwy
	}
	if bestArrival == nil {
		bestArrival = primaryRwy
	}

	// If both roles select the same runway, allocate a distinct parallel runway.
	if bestDeparture.Name == bestArrival.Name && len(candidates) >= 2 {
		if len(bestDeparture.SIDs) >= len(bestArrival.STARs) {
			bestArrival = e.selectSecondaryRunway(ap, candidates, bestDeparture, false)
		} else {
			bestDeparture = e.selectSecondaryRunway(ap, candidates, bestArrival, true)
		}
	}

	e.AirportConfig[ap.ICAO] = ActiveRunwaySet{
		Arrival:       bestArrival,
		Departure:     bestDeparture,
		LastWindSpeed: weather.Wind.Speed,
		LastWindDir:   weather.Wind.Direction,
	}

	util.LogWithLabel("D9TRAFFIC", "%s runway config update: arriving %s (%d STARs), departing %s (%d SIDs)",
		ap.ICAO, bestArrival.Name, len(bestArrival.STARs), bestDeparture.Name, len(bestDeparture.SIDs))
}

func (e *D9TrafficEngine) getRunwayLock(ap *atc.Airport, rwy *atc.Runway, ac *atc.Aircraft) bool {
	if ap == nil || rwy == nil || ac == nil {
		return false
	}
	key := normalizeRunwayKey(ap.ICAO, rwy)
	if e.AtcService.UserHasRunwayClearance(rwy) {
		if ac.Flight.Phase.Class == flightclass.Departing {
			e.addToQueue(key, ac.Registration)
		}
		return false
	}
	lock, exists := e.RunwayLocks[key]
	if exists && lock.OccupiedBy != nil {
		if lock.OccupiedBy.Registration == ac.Registration {
			return true
		}
		if lock.OccupiedSince.Add(RUNWAY_LOCK_TIMEOUT_SECONDS * time.Second).Before(e.AtcService.GetCurrentZuluTime()) {
			exists = false
		}
	}
	if !exists {
		e.RunwayLocks[key] = &RunwayLock{OccupiedBy: ac, OccupiedSince: e.AtcService.GetCurrentZuluTime()}
		if ac.Flight.Phase.Class == flightclass.Departing {
			e.removeFromQueue(key, ac.Registration)
		}
		return true
	}
	if ac.Flight.Phase.Class == flightclass.Departing {
		e.addToQueue(key, ac.Registration)
	}
	return false
}

func (e *D9TrafficEngine) releaseRunwayLock(ap *atc.Airport, rwy *atc.Runway, ac *atc.Aircraft) {
	if ap == nil || rwy == nil || ac == nil {
		return
	}
	key := normalizeRunwayKey(ap.ICAO, rwy)
	if lock, ok := e.RunwayLocks[key]; ok && lock.OccupiedBy != nil && lock.OccupiedBy.Registration == ac.Registration {
		delete(e.RunwayLocks, key)
	}
}

func (e *D9TrafficEngine) addToQueue(key, reg string) {
	if e.RunwayQueues[key] == nil {
		e.RunwayQueues[key] = make(map[string]time.Time)
	}
	if _, exists := e.RunwayQueues[key][reg]; !exists {
		e.RunwayQueues[key][reg] = time.Now()
	}
}

func (e *D9TrafficEngine) removeFromQueue(key, reg string) {
	if e.RunwayQueues[key] != nil {
		delete(e.RunwayQueues[key], reg)
	}
}

func applySmoothTurnHeading(ac *atc.Aircraft, target, rate, dt float64) {
	change := rate * dt
	diff := geometry.NormalizeDiffDegrees(target, ac.Flight.Position.Heading)
	if math.Abs(diff) <= change {
		ac.Flight.Position.Heading = target
	} else if diff > 0 {
		ac.Flight.Position.Heading += change
	} else {
		ac.Flight.Position.Heading -= change
	}
	ac.Flight.Position.Heading = geometry.NormalizeHeading(ac.Flight.Position.Heading)
}

func (e *D9TrafficEngine) smoothAltitudeAdjustment(ac *atc.Aircraft, target, rate, dt float64) {
	if ac.Flight.Position.Altitude < target {
		ac.Flight.Position.Altitude = math.Min(target, ac.Flight.Position.Altitude+rate*(dt/60.0))
	} else if ac.Flight.Position.Altitude > target {
		ac.Flight.Position.Altitude = math.Max(target, ac.Flight.Position.Altitude-rate*(dt/60.0))
	}
}

func (e *D9TrafficEngine) SetLocalizerInterceptHeading(ac *atc.Aircraft, rwyLat, rwyLon, rwyHdg, dt, distToFAF float64) {
	reciprocal := geometry.NormalizeHeading(rwyHdg + 180.0)
	pALat, pALon := geometry.Project(rwyLat, rwyLon, reciprocal, distToFAF)
	pBLat, pBLon := geometry.Project(pALat, pALon, geometry.NormalizeHeading(reciprocal+40.0), 3.0)
	pCLat, pCLon := geometry.Project(pALat, pALon, geometry.NormalizeHeading(reciprocal-40.0), 3.0)

	var targetLat, targetLon float64
	if ac.Flight.FinalInterceptTickCount > 0 {
		targetLat, targetLon = pALat, pALon
	} else {
		distB := geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, pBLat, pBLon)
		distC := geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, pCLat, pCLon)
		if distB < distC {
			targetLat, targetLon = pBLat, pBLon
		} else {
			targetLat, targetLon = pCLat, pCLon
		}
	}

	targetHeading := geometry.CalculateBearing(ac.Flight.Position.Lat, ac.Flight.Position.Long, targetLat, targetLon)
	applySmoothTurnHeading(ac, targetHeading, 3.0, dt)
	ac.Flight.TargetHeading = targetHeading

	if geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, targetLat, targetLon) <= 0.3 {
		if ac.Flight.FinalInterceptTickCount == 0 {
			ac.Flight.FinalInterceptTickCount = 1
		} else {
			ac.Flight.Phase.PositionComplete = true
		}
	}
}
