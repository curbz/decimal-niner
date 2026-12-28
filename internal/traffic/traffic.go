package traffic

import (
	"math"

	"github.com/curbz/decimal-niner/internal/atc"
	"github.com/curbz/decimal-niner/internal/flightphase"
)

const (
	LastCheckedPositionLateralThreshold = 5.0 // distance in nautical miles that the aircraft must have moved since the last check to trigger cruise sector change detection logic
)

type CommonTrafficEngine struct {
	AtcService *atc.Service
}

// CheckForCruiseSectorChange will trigger cruise sector change detection logic if the aircraft
// is in cruise and has moved more than 5 NM since the last position check.
func (cte *CommonTrafficEngine) CheckForCruiseSectorChange(ac *atc.Aircraft) {

	// if we don't have a controller assigned, assign one now, update last checked position and return
	if ac.Flight.Comms.Controller == nil {
		ac.Flight.Comms.Controller = cte.AtcService.AssignController(ac, ac.Flight.Phase.Current)
		ac.Flight.LastCheckedPosition = ac.Flight.Position
		// no need to continue as another attempt to assign a controller now would result in the same controller
		return
	}

	// A handoff in progress or negligible lateral movement prevents another sector check.
	if ac.Flight.Comms.CruiseHandoff != atc.NoHandoff ||
		(math.Abs(ac.Flight.Position.Lat-ac.Flight.LastCheckedPosition.Lat) < 0.0001 &&
			math.Abs(ac.Flight.Position.Long-ac.Flight.LastCheckedPosition.Long) < 0.0001) {
		return
	}

	dist := atc.CalculateDistance(ac.Flight.Position, ac.Flight.LastCheckedPosition)
	// Notify only when lateral movement exceeds the threshold; altitude changes alone
	// do not indicate a cruise sector boundary crossing.
	if dist > LastCheckedPositionLateralThreshold {
		// Trigger the cruise sector handoff detection logic
		cte.AtcService.NotifyCruisePositionChange(ac)
		// Update the checkpoint
		ac.Flight.LastCheckedPosition = ac.Flight.Position
	}
}

// CheckForSubPhaseChange runs common subphase checks that apply to all traffic engines.
// Engines provide their TOD-specific logic via the checkTOD callback.
func (cte *CommonTrafficEngine) CheckForSubPhaseChange(ac *atc.Aircraft, checkTOD func(*atc.Aircraft)) {

	// if last check position has not yet been set, set it now so that we have something to compare against and return
	if ac.Flight.LastCheckedPosition.Lat == 0 && ac.Flight.LastCheckedPosition.Long == 0 {
		ac.Flight.LastCheckedPosition = ac.Flight.Position
		return
	}

	switch flightphase.FlightPhase(ac.Flight.Phase.Current) {
	case flightphase.Cruise:
		// check for possible sector change
		cte.CheckForCruiseSectorChange(ac)
		// check for TOD
		if checkTOD != nil {
			checkTOD(ac)
		}
	}
}
