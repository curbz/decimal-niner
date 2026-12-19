package traffic

import (
	"net/http"
	"time"

	"github.com/curbz/decimal-niner/internal/atc"
	"github.com/curbz/decimal-niner/internal/flightphase"
	"github.com/curbz/decimal-niner/internal/server"
	"github.com/curbz/decimal-niner/pkg/util"
)

const (
	DefaultRadarScopeAddress = ":8096"
	DefaultRadarFramePeriod  = 2 * time.Second
)

// StartRadarScopeServer starts the radar HTTP/SSE server and serves web assets.
// Engines can share this to keep radar scope behavior consistent.
func StartRadarScopeServer(logLabel string) *server.RadarServer {
	radarServer := server.NewRadarServer()
	mux := http.NewServeMux()
	mux.Handle("/radar/stream", radarServer)
	mux.Handle("/", http.FileServer(http.Dir("./web")))

	go func() {
		util.LogWithLabel(logLabel, "Starting decimal-niner server on %s...", DefaultRadarScopeAddress)
		if err := http.ListenAndServe(DefaultRadarScopeAddress, mux); err != nil && err != http.ErrServerClosed {
			util.LogErrWithLabel(logLabel, "Listen and serve failed: %v", err)
		}
	}()

	return radarServer
}

// BuildRadarSnapshot creates one radar frame from a list of aircraft.
// It is intentionally tolerant to missing fields so that partially-populated
// traffic engines can still publish useful scope data.
func (cte *CommonTrafficEngine) BuildRadarSnapshot(aircraft []*atc.Aircraft) server.RadarSnapshot {
	var blips []server.RadarBlip
	var runways []atc.Runway
	var holds []atc.Hold

	runwaysMap := make(map[string]atc.Runway)
	holdsMap := make(map[string]atc.Hold)

	for _, ac := range aircraft {
		if ac == nil {
			continue
		}

		typeOrClass := ac.Type
		if typeOrClass == "" {
			typeOrClass = ac.SizeClass
		}

		blips = append(blips, server.RadarBlip{
			Callsign:                 ac.Flight.Comms.Callsign,
			Registration:             ac.Registration,
			AircraftType:             typeOrClass,
			Lat:                      ac.Flight.Position.Lat,
			Lng:                      ac.Flight.Position.Long,
			Altitude:                 ac.Flight.Position.Altitude,
			Heading:                  int(ac.Flight.Position.Heading),
			Phase:                    flightphase.FlightPhase(ac.Flight.Phase.Current).String(),
			Origin:                   ac.Flight.Origin,
			Destination:              ac.Flight.Destination,
			GroundSpeed:              ac.Flight.GroundSpeed,
			ActiveCollisionAvoidance: ac.Flight.ActiveManeuver != nil,
		})

		if ac.Flight.AssignedRunway != nil {
			runwaysMap[ac.Flight.AssignedRunway.Name] = *ac.Flight.AssignedRunway
		}
		if cte.AtcService != nil && ac.Flight.Holding != nil && ac.Flight.Holding.AssignedHoldIdent != "" {
			hold := cte.AtcService.GetHoldByIdent(ac.Flight.Holding.AssignedHoldIdent)
			if hold != nil {
				holdsMap[hold.Ident] = *hold
			}
		}
	}

	for _, rwy := range runwaysMap {
		runways = append(runways, rwy)
	}
	for _, hold := range holdsMap {
		holds = append(holds, hold)
	}

	var userPos atc.Position
	timestamp := time.Now().UTC()
	if cte.AtcService != nil {
		userPos = cte.AtcService.GetUserState().Position
		timestamp = cte.AtcService.GetCurrentZuluTime()
	}

	return server.RadarSnapshot{
		CenterLat: userPos.Lat,
		CenterLng: userPos.Long,
		Timestamp: timestamp,
		Aircraft:  blips,
		Runways:   runways,
		Holds:     holds,
	}
}

// BroadcastRadarFrame publishes one frame to all connected radar clients.
func (cte *CommonTrafficEngine) BroadcastRadarFrame(radarSrv *server.RadarServer, aircraft []*atc.Aircraft) {
	if radarSrv == nil {
		return
	}
	radarSrv.BroadcastSnapshot(cte.BuildRadarSnapshot(aircraft))
}
