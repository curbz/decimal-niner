package trafficglobal

import (
	"testing"
	"time"

	"github.com/curbz/decimal-niner/internal/atc"
	"github.com/curbz/decimal-niner/internal/flightphase"
	"github.com/curbz/decimal-niner/internal/simdata"
	"github.com/curbz/decimal-niner/internal/traffic"
	"github.com/curbz/decimal-niner/internal/xplaneapi/xpapimodel"
)

func newTestEngine(simTime time.Time) *TrafficGlobal {
	svc := &atc.Service{}
	svc.SyncSimTime(simTime, simTime)

	return &TrafficGlobal{
		CommonTrafficEngine: traffic.CommonTrafficEngine{
			AtcService: svc,
		},
	}
}

func TestCheckForCruiseSectorChange(t *testing.T) {
	tests := []struct {
		name                 string
		setup                func() (*atc.Service, *atc.Aircraft)
		wantLastCheckedDelta bool // whether LastCheckedPosition should be updated to Position
	}{
		{
			name: "cruise initial checkpoint sets last checked",
			setup: func() (*atc.Service, *atc.Aircraft) {
				s := &atc.Service{}
				ac := &atc.Aircraft{}
				ac.Flight.Phase.Current = flightphase.Cruise.Index()
				ac.Flight.LastCheckedPosition = atc.Position{Lat: 0, Long: 0}
				ac.Flight.Position = atc.Position{Lat: 51.5, Long: -0.2}
				return s, ac
			},
			wantLastCheckedDelta: true,
		},
		{
			name: "cruise small movement - no update",
			setup: func() (*atc.Service, *atc.Aircraft) {
				s := &atc.Service{}
				ac := &atc.Aircraft{}
				ac.Flight.Phase.Current = flightphase.Cruise.Index()
				ac.Flight.LastCheckedPosition = atc.Position{Lat: 51.0000, Long: -0.1000}
				ac.Flight.Position = atc.Position{Lat: 51.00005, Long: -0.10005} // ~ few meters
				ac.Flight.Comms.Controller = &atc.Controller{}
				ac.Flight.Comms.CruiseHandoff = atc.NoHandoff
				return s, ac
			},
			wantLastCheckedDelta: false,
		},
		{
			name: "cruise large movement - update last checked",
			setup: func() (*atc.Service, *atc.Aircraft) {
				s := &atc.Service{}
				ac := &atc.Aircraft{}
				ac.Flight.Phase.Current = flightphase.Cruise.Index()
				ac.Flight.LastCheckedPosition = atc.Position{Lat: 51.0, Long: -0.1}
				ac.Flight.Position = atc.Position{Lat: 51.2, Long: -0.1} // ~0.2 deg lat ~= 12 NM
				ac.Flight.Comms.Controller = &atc.Controller{}
				ac.Flight.Comms.CruiseHandoff = atc.NoHandoff
				return s, ac
			},
			wantLastCheckedDelta: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngine(time.Now())
			_, ac := tc.setup()
			before := ac.Flight.LastCheckedPosition
			e.CheckForCruiseSectorChange(ac)
			after := ac.Flight.LastCheckedPosition
			if tc.wantLastCheckedDelta {
				if before.Lat == after.Lat && before.Long == after.Long {
					t.Fatalf("expected LastCheckedPosition to change but it did not: before=%v after=%v", before, after)
				}
			} else {
				if before.Lat != after.Lat || before.Long != after.Long {
					t.Fatalf("expected LastCheckedPosition to remain same but it changed: before=%v after=%v", before, after)
				}
			}

		})
	}
}

func TestHandleAircraftDataTracksAndCommitsPhaseTransitions(t *testing.T) {
	now := time.Now().UTC()
	svc := &atc.Service{}
	svc.SyncSimTime(now, now)

	tg := &TrafficGlobal{AircraftMap: make(map[string]*atc.Aircraft)}
	tg.SetATCService(svc)

	// Ensure name lookups align with test dataref names.
	simdata.DRTrafficEngineAITailNumber = "trafficglobal/ai/tail_number"
	simdata.DRTrafficEngineAIAirlineCode = "trafficglobal/ai/airline_code"
	simdata.DRTrafficEngineAIFlightNum = "trafficglobal/ai/flight_num"
	simdata.DRTrafficEngineAIFlightPhase = "trafficglobal/ai/flight_phase"
	simdata.DRTrafficEngineAIPositionLat = "trafficglobal/ai/position_lat"
	simdata.DRTrafficEngineAIPositionLong = "trafficglobal/ai/position_long"
	simdata.DRTrafficEngineAIPositionElev = "trafficglobal/ai/position_elev"
	simdata.DRTrafficEngineAIPositionHeading = "trafficglobal/ai/position_heading"
	simdata.DRTrafficEngineAIClass = "trafficglobal/ai/ai_class"

	datarefs := map[int]*xpapimodel.Dataref{
		1: {Name: simdata.DRTrafficEngineAITailNumber, DecodedDataType: "base64_string_array", Value: []string{"G-AOWK"}},
		2: {Name: simdata.DRTrafficEngineAIAirlineCode, DecodedDataType: "base64_string_array", Value: []string{"BAW"}},
		3: {Name: simdata.DRTrafficEngineAIFlightNum, DecodedDataType: "int_array", Value: []int{138}},
		4: {Name: simdata.DRTrafficEngineAIFlightPhase, DecodedDataType: "int_array", Value: []int{flightphase.Parked.Index()}},
		5: {Name: simdata.DRTrafficEngineAIPositionLat, DecodedDataType: "float_array", Value: []float64{51.470}},
		6: {Name: simdata.DRTrafficEngineAIPositionLong, DecodedDataType: "float_array", Value: []float64{-0.490}},
		7: {Name: simdata.DRTrafficEngineAIPositionElev, DecodedDataType: "float_array", Value: []float64{25.0}},
		8: {Name: simdata.DRTrafficEngineAIPositionHeading, DecodedDataType: "float_array", Value: []float64{90.0}},
		9: {Name: simdata.DRTrafficEngineAIClass, DecodedDataType: "int_array", Value: []int{2}},
	}

	// First pass establishes baseline without triggering phase-change processing.
	tg.HandleAircraftData(datarefs)
	if !tg.initialized {
		t.Fatal("expected trafficglobal engine to be initialized after first update")
	}
	if len(tg.AircraftMap) != 1 {
		t.Fatalf("expected 1 tracked aircraft, got %d", len(tg.AircraftMap))
	}

	ac := tg.AircraftMap["G-AOWK_138"]
	if ac == nil {
		t.Fatal("expected tracked aircraft G-AOWK_138 to exist")
	}
	if ac.Flight.Phase.Previous != ac.Flight.Phase.Current {
		t.Fatalf("expected previous phase to sync with current on init, got prev=%d current=%d", ac.Flight.Phase.Previous, ac.Flight.Phase.Current)
	}

	// Second pass advances phase and should commit new previous phase.
	datarefs[4].Value = []int{flightphase.TaxiOut.Index()}
	tg.HandleAircraftData(datarefs)

	ac = tg.AircraftMap["G-AOWK_138"]
	if ac == nil {
		t.Fatal("expected tracked aircraft G-AOWK_138 to exist after second update")
	}
	if ac.Flight.Phase.Current != flightphase.TaxiOut.Index() {
		t.Fatalf("expected current phase to be taxi out (%d), got %d", flightphase.TaxiOut.Index(), ac.Flight.Phase.Current)
	}
	if ac.Flight.Phase.Previous != ac.Flight.Phase.Current {
		t.Fatalf("expected previous phase to be committed to current after transition, got prev=%d current=%d", ac.Flight.Phase.Previous, ac.Flight.Phase.Current)
	}
}
