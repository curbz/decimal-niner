package d9traffic

import (
	"github.com/curbz/decimal-niner/internal/atc"
	"github.com/curbz/decimal-niner/internal/server"
)

func (e *D9TrafficEngine) ServeRadarFrame(radarSrv *server.RadarServer) {
	aircraft := make([]*atc.Aircraft, 0, len(e.ActiveAircraft))
	for _, ac := range e.ActiveAircraft {
		aircraft = append(aircraft, ac)
	}
	e.CommonTrafficEngine.BroadcastRadarFrame(radarSrv, aircraft)
}
