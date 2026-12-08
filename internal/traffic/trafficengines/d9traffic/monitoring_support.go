package d9traffic

import (
	"math"

	"github.com/curbz/decimal-niner/internal/atc"
	"github.com/curbz/decimal-niner/internal/constants"
	"github.com/curbz/decimal-niner/internal/flightclass"
	"github.com/curbz/decimal-niner/internal/flightphase"
	"github.com/curbz/decimal-niner/pkg/geometry"
	"github.com/curbz/decimal-niner/pkg/util"
	"github.com/mohae/deepcopy"
)

func (e *D9TrafficEngine) monitoringRadiusNM() float64 {
	if e.MonitoringRadiusNM > 0 {
		return e.MonitoringRadiusNM
	}
	return DEFAULT_MONITORING_RADIUS_NM
}

func (e *D9TrafficEngine) removeActiveAircraft(ac *atc.Aircraft) {
	if ac == nil {
		return
	}
	delete(e.ActiveAircraft, getActiveAircraftKey(ac))

	if ac.Flight.AssignedParkingSpot != nil {
		icao := ac.Flight.Destination
		if ac.Flight.Phase.Class < flightclass.Cruising {
			icao = ac.Flight.Origin
		}
		e.releaseParking(icao, ac.Flight.AssignedParkingSpot)
		ac.Flight.AssignedParkingSpot = nil
	}

	for key, lock := range e.RunwayLocks {
		if lock != nil && lock.OccupiedBy != nil && lock.OccupiedBy.Registration == ac.Registration {
			delete(e.RunwayLocks, key)
		}
	}
	for key := range e.RunwayQueues {
		e.removeFromQueue(key, ac.Registration)
	}
	if ac.Flight.Holding != nil {
		hold := e.AtcService.GetHoldByIdent(ac.Flight.Holding.AssignedHoldIdent)
		ac.Flight.Holding = nil
		if hold != nil {
			e.reassignHoldStack(hold)
		}
	}
}

func (e *D9TrafficEngine) triggerPhrase(ac *atc.Aircraft) {
	v := deepcopy.Copy(ac)
	if acSnap, ok := v.(*atc.Aircraft); ok {
		util.GoSafe(func() {
			acSnap.Flight.Comms.Controller = e.AtcService.AssignController(acSnap)
			if acSnap.Flight.Comms.Controller != nil {
				e.AtcService.Transmit(e.AtcService.UserState, acSnap)
			}
		})
	}
}

func (e *D9TrafficEngine) endFlight(ac *atc.Aircraft) {
	delete(e.ActiveAircraft, getActiveAircraftKey(ac))
	if ac.Flight.AssignedParkingSpot != nil {
		e.releaseParking(ac.Flight.Destination, ac.Flight.AssignedParkingSpot)
	}
}

func (e *D9TrafficEngine) updateCruisePosition(ac *atc.Aircraft) {
	if ac == nil || ac.Flight.Schedule == nil {
		return
	}
	curr := e.AtcService.GetCurrentZuluTime()
	dt := getLastUpdateDeltaTimeSec(ac, curr)
	ac.Flight.Phase.LastUpdateTime = curr
	origin := e.AtcService.Airports[ac.Flight.Schedule.IcaoOrigin]
	dest := e.AtcService.Airports[ac.Flight.Schedule.IcaoDest]
	if origin == nil || dest == nil {
		return
	}

	var target atc.Position
	if ac.Flight.AssignedSTAR != nil && ac.Flight.AssignedSTAR.Entry != nil && ac.Flight.AssignedSTAR.Entry.Fix != nil {
		target = atc.Position{Lat: ac.Flight.AssignedSTAR.Entry.Fix.Lat, Long: ac.Flight.AssignedSTAR.Entry.Fix.Lon}
	} else {
		bearing := geometry.CalculateBearing(origin.Lat, origin.Lon, dest.Lat, dest.Lon)
		lat, lon := geometry.Project(dest.Lat, dest.Lon, geometry.NormalizeHeading(bearing+180.0), constants.DefaultCruiseExitArrivalEntryNM)
		target = atc.Position{Lat: lat, Long: lon}
	}

	speed := e.getPhaseGroundSpeedKts(ac.SizeClass, flightphase.Cruise)
	ac.Flight.GroundSpeed = speed
	distance := geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, target.Lat, target.Long)
	targetHeading := geometry.CalculateBearing(ac.Flight.Position.Lat, ac.Flight.Position.Long, target.Lat, target.Long)
	applySmoothTurnHeading(ac, targetHeading, 1.5, dt)
	step := speed * (dt / 3600.0)
	if distance > step {
		ac.Flight.Position.Lat, ac.Flight.Position.Long = geometry.Project(ac.Flight.Position.Lat, ac.Flight.Position.Long, ac.Flight.Position.Heading, step)
	} else {
		ac.Flight.Position.Lat, ac.Flight.Position.Long = target.Lat, target.Long
	}

	cruiseAlt := float64(ac.Flight.CruiseAlt)
	if ac.Flight.Position.Altitude < cruiseAlt {
		climb := e.getPhaseVerticalRateFpm(ac.SizeClass, flightphase.Climbout)
		if climb <= 0 {
			climb = 1500
		}
		ac.Flight.Position.Altitude = math.Min(cruiseAlt, ac.Flight.Position.Altitude+climb*(dt/60.0))
	} else {
		ac.Flight.Position.Altitude = cruiseAlt
	}
	ac.Flight.TargetHeading = targetHeading
	ac.Flight.TargetAltitude = cruiseAlt
	ac.Flight.TargetDistance = geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, target.Lat, target.Long)
	ac.Flight.Phase.EstimatedNextTransition = curr.Add(geometry.CalculateKinematicDuration(ac.Flight.TargetDistance, speed))
	if geometry.DistNM(ac.Flight.Position.Lat, ac.Flight.Position.Long, dest.Lat, dest.Lon) <= constants.DefaultArrivalEntryFromDestNM {
		ac.Flight.Phase.PositionComplete = true
		ac.Flight.Phase.Current = flightphase.Arrival.Index()
		ac.Flight.Phase.Previous = flightphase.Cruise.Index()
	}
}
