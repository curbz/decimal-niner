package atc

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"time"

	"github.com/curbz/decimal-niner/internal/constants"
	"github.com/curbz/decimal-niner/internal/flightclass"
	"github.com/curbz/decimal-niner/internal/flightphase"
	"github.com/curbz/decimal-niner/internal/flightplan"
	"github.com/curbz/decimal-niner/pkg/geometry"
	"github.com/curbz/decimal-niner/pkg/util"
	"github.com/mohae/deepcopy"
	"github.com/sirupsen/logrus"
)

// +----------------------------------------------------------------------------------------+
// | Aircraft and nested types. Do not use unexported fields as deep copy will exclude them |
// +----------------------------------------------------------------------------------------+
type Aircraft struct {
	Flight       Flight
	Type         string
	SizeClass    string
	Code         string
	Registration string
}

type Flight struct {
	Position                Position
	LastCheckedPosition     Position
	Number                  int
	Origin                  string
	Destination             string
	Phase                   flightphase.Phase
	Comms                   Comms
	CruiseAlt               int
	AssignedParkingName     string
	AssignedParkingSpot     *ParkingSpot
	AssignedRunwayName      string
	AssignedRunway          *Runway
	AssignedSID             *Procedure
	AssignedSTAR            *Procedure
	Vectoring               bool
	FinalInterceptTickCount int
	Squawk                  string
	PlanAssigned            bool
	Airline                 *AirlineInfo
	Schedule                *flightplan.ScheduledFlight
	DepartureDelay          int
	ArrivalAccess           *AccessPoint
	DepartureAccess         *AccessPoint
	ClearedTOD              bool
	Holding                 *Holding
	GroundSpeed             float64
	ActiveManeuver          *ManeuverState
	TargetAltitude          float64
	TargetHeading           float64
	TargetDistance          float64
}

type Holding struct {
	SubState          HoldingSubState
	ArrivedAtHoldFix  bool
	PatternEntryTime  time.Time
	ExitingHold       bool
	TargetApproachFix *Fix
	TargetApproachAlt float64
	TargetHoldAlt     float64
	AssignedHoldIdent string // hold identifier in format "ident_region"; DO NOT convert to *Hold pointer (see warning below)
	AssignedHoldTime  time.Time
	// WARNING: DO NOT convert AssignedHoldIdent to a *Hold pointer. This creates a shared reference
	// issue with deepcopy and makes aircraft snapshots ambiguous about hold ownership. Use the
	// string identifier and look up the hold via Service.GetHoldByIdent() when needed.
	// The identifier format is "ident_region" to match the Service.Holds map key format.
}

// ManeuverDirection describes the direction of an avoidance turn.
type ManeuverDirection int

const (
	ManeuverDirectionLeft ManeuverDirection = iota
	ManeuverDirectionRight
)

// ManeuverState tracks an in-progress collision avoidance turn.
// WARNING: DO NOT add a pointer field (like Threat *Aircraft) that references the threat aircraft.
// This creates a cyclic reference (Aircraft -> Flight.ActiveManeuver -> ManeuverState.Threat -> Aircraft)
// that causes stack overflow during deepcopy operations. Use ThreatRegistration string instead and
// look up the aircraft via Service.GetAircraftByRegistration() when needed.
type ManeuverState struct {
	ThreatRegistration      string // aircraft registration; DO NOT convert to *Aircraft pointer (see warning above)
	ThreatRelativeBearing   float64
	Direction               ManeuverDirection
	RemainingDegrees        float64
	TurnRateDegPerSec       float64
	Resolved                bool
	StraightLegSecRemaining float64
}

type Position struct {
	Lat      float64
	Long     float64
	Altitude float64
	Heading  float64
}

type AirlineInfo struct {
	ICAO        string
	AirlineName string `json:"airline_name"`
	// other names used for this airline in flight plan data
	Aliases     []string `json:"aliases"`
	Callsign    string   `json:"callsign"`
	CountryCode string   `json:"icao_country_code"`
	Tier        string   `json:"tier"`
}

type HoldingSubState int

const (
	HoldTransitToFix HoldingSubState = iota
	HoldInPattern
	HoldTransitToApproach
)

func (s *Service) NotifyFlightPhaseChange(ac *Aircraft) {

	userActive := s.UserState.ActiveFacilities

	if len(userActive) == 0 {
		util.LogWithLabel(ac.Registration, "User has no active tuned ATC facilities")
		return
	}

	// set flight phase classification
	s.SetFlightPhaseClass(ac)
	util.LogWithLabel(ac.Registration, "flight %d phase %s classified as %s",
		ac.Flight.Number,
		flightphase.FlightPhase(ac.Flight.Phase.Current),
		ac.Flight.Phase.Class.String())

	// for a new aircraft in a post-flight class context that is not in shutdown phase, there is nothing to do
	if ac.Flight.Phase.Class == flightclass.PostflightParked && ac.Flight.Phase.Current != flightphase.Shutdown.Index() {
		return
	}

	if !ac.Flight.PlanAssigned {
		// attempt to assign a flight plan
		planAssigned := s.AddFlightPlan(ac, s.GetCurrentZuluTime())
		if !planAssigned {
			// still no flight plan, infer origin/dest from aircraft position and phase, no gaurantees we will set anything
			// it is also ok to call this on multiple phase changes as this helps to complete the data
			s.inferFlightPlan(ac)
		}
		// in the unlikely, but possible case that we have not set a comms country code by now, use flight data as a fallback
		if ac.Flight.Comms.CountryCode == "" {
			inferCommsCountryCode(ac, s.Config.ATC.AirlineCountryCodeFallback)
		}
	}

	targetICAO := getAirportICAObyPhaseClass(ac)

	// ---- RESOLVE NAMES TO OBJECTS ----
	// Not all traffic engines may need this, but it's a good fallback should we have missing data for any reason, and
	// it also enables enrichment of non-d9 traffic engines with various data variables and macros

	// assign runway from name if not already assgined - this enables enrichment of non-d9 traffic engines with various data variables and macros
	if ac.Flight.AssignedRunwayName != "" && ac.Flight.AssignedRunway == nil {
		rwy := s.GetAirportRunwayByICAO(targetICAO, ac.Flight.AssignedRunwayName)
		if rwy != nil {
			ac.Flight.AssignedRunway = rwy
		} else {
			util.LogWarnWithLabel(ac.Registration, "no runway information found for name %s at ", ac.Flight.AssignedRunwayName, targetICAO)
		}
	}

	// assign parking spot from name if not already assgined - this enables enrichment of non-d9 traffic engines with various data variables and macros
	if ac.Flight.AssignedParkingName != "" && ac.Flight.AssignedParkingSpot == nil {
		parkingSpot := s.GetParkingSpotByName(targetICAO, ac.Flight.AssignedParkingName)
		if parkingSpot != nil {
			ac.Flight.AssignedParkingSpot = parkingSpot
		} else {
			util.LogWarnWithLabel(ac.Registration, "no parking spot information found for name %s at ", ac.Flight.AssignedParkingName, targetICAO)
		}
	}

	// ---- ENRICHMENT ----
	// Traffic engines can be enriched here with additional data variables and macros
	s.TrafficEngine.Enrich(ac, s.GetAirportByICAO(targetICAO))

	// make a snaphot copy of aircraft current state and pass this snapshot into the phrase generation process.
	// it is safer to do it here rather than in the go routine as there would be a small chance that
	// the aircraft could get updated concurrently during the deep copy process if this statement was
	// placed within the go routine.
	v := deepcopy.Copy(ac)
	acSnap, ok := v.(*Aircraft)
	if !ok {
		util.LogWarnWithLabel(ac.Registration, "failed to deepcopy aircraft snapshot; skipping async phrase generation")
		return
	}
	// second copy for phase end transmission
	v = deepcopy.Copy(ac)
	acSnapEnd, ok := v.(*Aircraft)
	if !ok {
		util.LogWarnWithLabel(ac.Registration, "failed to deepcopy aircraft snapshot; skipping async phrase generation")
		return
	}

	util.GoSafe(func() {
		// +----------------------------------------------------------------------+
		// | Only use deep copies to reference the aircraft within the go routine |
		// +----------------------------------------------------------------------+
		// a new aircraft has no previous phase, so there is no end of phase to transmit
		if acSnapEnd.Flight.Phase.Previous != flightphase.Unknown.Index() {
			if acSnapEnd.Flight.Comms.Controller == nil {
				acSnapEnd.Flight.Comms.Controller = s.AssignController(acSnapEnd, acSnapEnd.Flight.Phase.Previous)
			}
			if acSnapEnd.Flight.Comms.Controller != nil {
				acSnapEnd.Flight.Phase.End = true
				util.LogWithLabelAndLevel("TRACE", logrus.InfoLevel, "%s Transmit end of phase", acSnapEnd.Registration)
				s.Transmit(s.UserState, acSnapEnd)
			}
		}
		acSnap.Flight.Comms.Controller = s.AssignController(acSnap, acSnap.Flight.Phase.Current)
		if acSnap.Flight.Comms.Controller != nil {
			util.LogWithLabelAndLevel("TRACE", logrus.InfoLevel, "%s Transmit start of phase", acSnap.Registration)
			s.Transmit(s.UserState, acSnap)
			// update current controller
			ac.Flight.Comms.Controller = acSnap.Flight.Comms.Controller
		}
	})
}

func (s *Service) NotifyCruisePositionChange(ac *Aircraft) {
	s.notifyCruisePositionChange(ac, 7*time.Second, 8*time.Second)
}

func (s *Service) notifyCruisePositionChange(ac *Aircraft, exitDelay, entryDelay time.Duration) {
	util.LogWithLabel(ac.Registration, "position change, checking for sector transition")
	// 1. Determine current sector based on Lat/Long/Alt
	nextController := s.locateController(ac.Registration+"_CRUISE_UPDATE", 0, 6,
		ac.Flight.Position.Lat,
		ac.Flight.Position.Long,
		ac.Flight.Position.Altitude, "")

	// NextController is only meaningful while constructing an exit transmission.
	ac.Flight.Comms.NextController = nil
	currentController := ac.Flight.Comms.Controller
	if currentController == nil || nextController == nil {
		util.LogWithLabel(ac.Registration, "cruise sector lookup incomplete (current controller present: %t, next controller present: %t) - skipping handoff", currentController != nil, nextController != nil)
		return
	}

	// 2. Check for Handoff
	if !sameCruiseController(currentController, nextController) {
		util.LogWithLabel(ac.Registration, "Handoff from %s (%s, role %d) to %s (%s, role %d)", currentController.Name, currentController.ICAO, currentController.RoleID, nextController.Name, nextController.ICAO, nextController.RoleID)
		ac.Flight.Comms.NextController = nextController
		ac.Flight.Comms.CruiseHandoff = HandoffExitSector
		// Create a snapshot of the old controller and the next controller for the exit.
		v := deepcopy.Copy(ac)
		acSnapExitSector, ok := v.(*Aircraft)
		if !ok {
			util.LogWarnWithLabel(ac.Registration, "failed to deepcopy aircraft snapshot for cruise sector handoff; skipping phrase generation")
			ac.Flight.Comms.NextController = nil
			ac.Flight.Comms.CruiseHandoff = NoHandoff
			return
		}
		// update current controller for entry to new sector
		ac.Flight.Comms.Controller = nextController
		ac.Flight.Comms.NextController = nil

		v = deepcopy.Copy(ac)
		acSnapEnterSector, ok := v.(*Aircraft)
		if !ok {
			util.LogWarnWithLabel(ac.Registration, "failed to deepcopy aircraft snapshot for cruise sector handoff; skipping phrase generation")
			ac.Flight.Comms.CruiseHandoff = NoHandoff
			return
		}
		acSnapEnterSector.Flight.Comms.CruiseHandoff = HandoffEnterSector

		util.GoSafe(func() {
			// trigger cruise sector handoff phrase generation
			s.Transmit(s.UserState, acSnapExitSector)
			// we don't actually detect entry to sector, this is forced after sector exit is detected (see HandoffExitSector case)
			util.LogWithLabel(ac.Registration, "Processing handoff exit sector scenario for controller %s", acSnapExitSector.Flight.Comms.Controller.Name)

			// pause, then simulate the aircraft entering the new sector.
			// This is broken down into two sleeps to allow for the non-snapshot copy of the aircraft
			// HandoffExitSector and HandoffEnterSector states to persist for a short period of time be resetting.
			time.Sleep(exitDelay)
			ac.Flight.Comms.CruiseHandoff = HandoffEnterSector
			time.Sleep(entryDelay)
			ac.Flight.Comms.CruiseHandoff = NoHandoff

			util.LogWithLabel(acSnapEnterSector.Registration, "Processing handoff enter sector scenario for controller %s", acSnapEnterSector.Flight.Comms.Controller.Name)
			// transmit but note that the user may not hear the entry exchange if they are not tuned to the same frequency
			s.Transmit(s.UserState, acSnapEnterSector)
		})
	} else {
		util.LogWithLabel(ac.Registration, "cruise sector unchanged: %s (%s, role %d)", currentController.Name, currentController.ICAO, currentController.RoleID)
	}
}

func sameCruiseController(a, b *Controller) bool {
	return a.Name == b.Name && a.ICAO == b.ICAO && a.RoleID == b.RoleID && slices.Equal(a.Freqs, b.Freqs)
}

func (s *Service) GetAirlineByCode(code string) *AirlineInfo {
	airlineInfo, exists := s.AirlineByICAO[code]
	if !exists {
		return nil
	}
	return airlineInfo
}

func (s *Service) GetAirlineByName(name string) *AirlineInfo {
	// 1. Find the ICAO code from the name index
	a, exists := s.AirlineByName[name]
	if !exists {
		return nil
	}
	// 2. Use the code to get the full info
	return a
}

func (s *Service) GetHoldByIdent(ident string) *Hold {
	if ident == "" {
		return nil
	}
	hold, exists := s.Holds[ident]
	if !exists {
		return nil
	}
	return hold
}

func (s *Service) GetAircraftByRegistration(registration string) *Aircraft {
	if registration == "" {
		return nil
	}
	// Search through all airports' aircraft or the active traffic engine's aircraft
	// This is a simple implementation that may need optimization for large numbers of aircraft
	// For now, we'll rely on the traffic engine maintaining active aircraft
	// The traffic engine should be able to provide this lookup
	return nil
}

func (s *Service) GetRandomAirlineByCountry(countryCode string) string {
	// 1. Get the list of ICAO codes for this country
	airlines, exists := s.AirlineCodesByCountry[countryCode]
	if !exists || len(airlines) == 0 {
		return ""
	}

	// 3. Return a random ICAO code from the list
	return airlines[rand.Intn(len(airlines))]
}

// AddFlightPan locates the flight plan for this aircraft situation, returns true if flight plan assigned successfully
func (s *Service) AddFlightPlan(ac *Aircraft, simTime time.Time) bool {

	simTodayDayOfWeek := util.GetISOWeekday(simTime)
	simYesterdayDayOfWeek := (simTodayDayOfWeek + 6) % 7
	simMinsSinceMidnight := simTime.Hour()*60 + simTime.Minute()

	candidateScheds := make([]flightplan.ScheduledFlight, 0)

	// find active flights using schedule times
	// when no flight found, expand search by 20 minutes up to 4 hours
	adjDep := 0
	for adjArr := 0; adjArr <= 240; adjArr = adjArr + 20 {

		adjDep = -adjArr

		// get all scheds for yesterday and filter. For yesterday's departures, active
		// flights are those where the arrival day of week is today and arrival time is greater
		// or eqaul to the current time
		key := fmt.Sprintf("%s_%d_%d", ac.Registration, ac.Flight.Number, simYesterdayDayOfWeek)
		scheds, found := s.FlightSchedules[key]
		if found {
			for _, f := range scheds {
				schedArrMinsSinceMidnight := f.ArrivalHour*60 + f.ArrivalMin + adjArr
				if f.ArrivalDayOfWeek == simTodayDayOfWeek && schedArrMinsSinceMidnight >= simMinsSinceMidnight {
					candidateScheds = append(candidateScheds, f)
				}
			}
		}

		// get all scheds for today and filter. For today's departures, active
		// flights are those where the current time is between the departure time
		// and arrival time
		key = fmt.Sprintf("%s_%d_%d", ac.Registration, ac.Flight.Number, simTodayDayOfWeek)
		scheds, found = s.FlightSchedules[key]
		if found {
			for _, f := range scheds {
				schedDepMinsSinceMidnight := f.DepartureHour*60 + f.DepartureMin + adjDep
				schedArrMinsSinceMidnight := f.ArrivalHour*60 + f.ArrivalMin + adjArr
				if simMinsSinceMidnight >= schedDepMinsSinceMidnight && simMinsSinceMidnight <= schedArrMinsSinceMidnight {
					candidateScheds = append(candidateScheds, f)
				}
			}
		}

		if len(candidateScheds) > 0 {
			// no need to expand search further, we have candidate flights so jump out here
			break
		}

	}

	if len(candidateScheds) == 0 {
		util.LogWithLabel(ac.Registration, "no active flight plan found for flight no. %d days %d and %d",
			ac.Flight.Number, simTodayDayOfWeek, simYesterdayDayOfWeek)
		if s.Config.ATC.StrictFlightPlanMatch {
			return false
		}
		// fallback to find by tail number and flight only, on any day and time
		util.LogWithLabel(ac.Registration, "find inactive flight plan for flight no. %d", ac.Flight.Number)
		for i := simTodayDayOfWeek; i <= (simTodayDayOfWeek + 6); i++ {
			day := i % 7
			key := fmt.Sprintf("%s_%d_%d", ac.Registration, ac.Flight.Number, day)
			scheds, found := s.FlightSchedules[key]
			if found {
				for _, f := range scheds {
					candidateScheds = append(candidateScheds, f)
				}
			}
		}

		if len(candidateScheds) == 0 {
			util.LogWithLabel(ac.Registration, "no inactive flight plan found for flight no. %d", ac.Flight.Number)
			return false
		}
	}

	// there should only be one flight in the candidates, but capturing instances where
	// there is multiple for diagnostics
	if len(candidateScheds) > 1 {
		util.LogWithLabel(ac.Registration, "multiple (%d) flight plans found for flight number %d days %d and %d", len(candidateScheds), ac.Flight.Number, simTodayDayOfWeek, simYesterdayDayOfWeek)
		for i, c := range candidateScheds {
			util.LogWithLabel(ac.Registration, "duplicate flight %d of %d: %v", i+1, len(candidateScheds), c)
		}
	}

	// use remaining candidate as flight schedule.
	// important: we copy the data through assignment to a new variable (sched) to ensure that if  we later modified the candidates array and it were to reallocate,
	// then the memory address of the flight plan assigned to the aircraft would not be affected (as would be the case if we directly assigned the pointer to the candidateScheds[0] element)
	sched := candidateScheds[0]
	ac.Flight.Schedule = &sched
	ac.Flight.Origin = sched.IcaoOrigin
	ac.Flight.Destination = sched.IcaoDest
	ac.Flight.CruiseAlt = sched.CruiseAlt * 100

	util.LogWithLabel(ac.Registration, "flight %d origin %s", ac.Flight.Number, ac.Flight.Origin)
	util.LogWithLabel(ac.Registration, "flight %d destination %s (cruise alt: %d)", ac.Flight.Number, ac.Flight.Destination, ac.Flight.CruiseAlt)

	ac.Flight.PlanAssigned = true

	return ac.Flight.PlanAssigned
}

// inferFlightPlan is last resort strategy to fill in missing origin/destination based on phase and location.
func (s *Service) inferFlightPlan(ac *Aircraft) {
	// Safety guard: If we have a full plan, don't touch it.
	if ac.Flight.Origin != "" && ac.Flight.Destination != "" {
		return
	}

	// if flight position is empty return
	if ac.Flight.Position == (Position{}) {
		return
	}

	closestAirport := s.AirportService.GetClosestAirport(ac.Flight.Position.Lat, ac.Flight.Position.Long, 4.0)

	// infer what we can from current location
	switch ac.Flight.Phase.Class {
	case flightclass.Departing:
		if ac.Flight.Origin == "" {
			util.LogWithLabel(ac.Registration, "no flight plan - inference used to assign departing flight with origin of %s", closestAirport)
			ac.Flight.Origin = closestAirport
		}
	case flightclass.Arriving:
		if ac.Flight.Destination == "" {
			util.LogWithLabel(ac.Registration, "no flight plan - inference used to assign arriving flight with destination of %s", closestAirport)
			ac.Flight.Destination = closestAirport
		}
		// Origin can safely remain empty is this scenario as it is unlikely to be referenced by ATC at this stage of flight
	}

	// we don't check Cruise phase as there is nothing we can infer - we can call again after transition to approach (Arriving phase)
	// we also do not set Flight.PlanAssigned to true
}

func (s *Service) SetFlightPhaseClass(ac *Aircraft) {

	ph := &ac.Flight.Phase

	// If we've already assigned a specific class
	// and the Sim phase hasn't actually changed, we are done here and can return
	if ph.Class != flightclass.Unknown && ph.Current == ph.Previous {
		return
	}

	switch ph.Current {
	case flightphase.Parked.Index(), flightphase.Shutdown.Index():
		// in this case we include Shutdown as there has been scenarios observed in the traffic global plugin
		// whereby the aircraft has been assigned a new flight plan whilst still in the shutdown state
		if ph.Previous == flightphase.Unknown.Index() {
			// new aircraft flight - determine if preflight or postflight
			if ac.Flight.Origin == "" || ac.Flight.Destination == "" {
				util.LogWarnWithLabel(ac.Registration, "no origin/destination for parked aircraft flight %d - unable to determine flight phase classification", ac.Flight.Number)
				ph.Class = flightclass.Unknown
				return
			}
			currAirport := s.AirportService.GetClosestAirport(ac.Flight.Position.Lat, ac.Flight.Position.Long, 4.0)
			if ac.Flight.Destination == currAirport {
				util.LogWithLabel(ac.Registration, "flight %d is parked at destination airport %s", ac.Flight.Number, ac.Flight.Destination)
				ph.Class = flightclass.PostflightParked
				return
			} else {
				util.LogWithLabel(ac.Registration, "flight %d is parked at origin airport %s", ac.Flight.Number, ac.Flight.Origin)
				ph.Class = flightclass.PreflightParked
				return
			}
		} else {
			ph.Class = flightclass.PostflightParked
			return
		}
	case flightphase.Startup.Index(),
		flightphase.TaxiOut.Index(),
		flightphase.Takeoff.Index(),
		flightphase.Climbout.Index(),
		flightphase.Departure.Index():
		ph.Class = flightclass.Departing
		return
	case flightphase.Arrival.Index(),
		flightphase.Approach.Index(),
		flightphase.Holding.Index(),
		flightphase.Final.Index(),
		flightphase.GoAround.Index(),
		flightphase.Braking.Index(),
		flightphase.TaxiIn.Index():
		ph.Class = flightclass.Arriving
		return
	case flightphase.Cruise.Index():
		ph.Class = flightclass.Cruising
		return
	default:
		ph.Class = flightclass.Unknown
	}
}

func (s *Service) getTransistionAltitude(ac *Aircraft) (transitionAlt int) {

	// 1. Try the Controller's ICAO first (works for Tower/Approach)

	if ac.Flight.Comms.Controller != nil {
		cIcao := ac.Flight.Comms.Controller.ICAO
		if ap, ok := s.Airports[cIcao]; ok && ap.TransAlt > 0 {
			return ap.TransAlt
		}
	}

	// 2. FALLBACK: Look at the nearest airport under the plane
	// This is crucial for Center controllers who don't have a TransAlt
	nearICAO := s.AirportService.GetClosestAirport(ac.Flight.Position.Lat, ac.Flight.Position.Long, 30.0)
	if nearAp, ok := s.Airports[nearICAO]; ok && nearAp.TransAlt > 0 {
		transitionAlt = nearAp.TransAlt
	} else {
		// 3. FINAL FALLBACK: Continental Standards
		// If ICAO starts with E or L (Europe), use 6000, otherwise 18000
		if strings.HasPrefix(nearICAO, "E") || strings.HasPrefix(nearICAO, "L") {
			transitionAlt = constants.TransitionAltRegionEUFt
		} else {
			transitionAlt = constants.TransitionAltRegionOtherFt
		}
	}

	return transitionAlt
}

func (s *Service) GetCountryFromRegistration(reg string) string {
	// Standard registration format is Prefix-Suffix or Prefix1234
	// We check the first 1 or 2 characters
	if len(reg) < 1 {
		return ""
	}

	// Check 2-char prefixes first (e.g., XB, EI)
	if len(reg) >= 2 {
		if code, ok := RegistrationMap[reg[:2]]; ok {
			return code
		}
	}

	// Check 1-char prefixes (e.g., G, N)
	if code, ok := RegistrationMap[reg[:1]]; ok {
		return code
	}
	return ""
}

func CalculateDistance(pos1, pos2 Position) float64 {
	return geometry.DistNM(pos1.Lat, pos1.Long, pos2.Lat, pos2.Long)
}
