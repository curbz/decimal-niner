package traffic

import (
	"testing"

	"github.com/curbz/decimal-niner/internal/atc"
	"github.com/curbz/decimal-niner/internal/flightphase"
)

func testCruiseSectors() (*atc.Service, *atc.Controller, *atc.Controller) {
	airspace := atc.Airspace{
		MinLat: 50, MaxLat: 52, MinLon: -2, MaxLon: 0,
		Points: [][2]float64{{50, -2}, {52, -2}, {52, 0}, {50, 0}},
		Area:   4,
	}
	lower := &atc.Controller{Name: "Lower", RoleID: 6}
	upper := &atc.Controller{Name: "Upper", RoleID: 6}
	lowerSpace, upperSpace := airspace, airspace
	lowerSpace.Floor, lowerSpace.Ceiling = 0, 20000
	upperSpace.Floor, upperSpace.Ceiling = 20001, 60000
	lower.Airspaces = []atc.Airspace{lowerSpace}
	upper.Airspaces = []atc.Airspace{upperSpace}
	return &atc.Service{Controllers: []*atc.Controller{lower, upper}}, lower, upper
}

func TestCheckForCruiseSectorChange(t *testing.T) {
	tests := []struct {
		name      string
		previous  atc.Position
		current   atc.Position
		handoff   int
		wantCheck bool
	}{
		{
			name:     "altitude-only change does not trigger a check",
			previous: atc.Position{Lat: 51, Long: -1, Altitude: 19500},
			current:  atc.Position{Lat: 51, Long: -1, Altitude: 20501},
		},
		{
			name:     "small lateral movement and large altitude change do not trigger",
			previous: atc.Position{Lat: 51, Long: -1, Altitude: 19500},
			current:  atc.Position{Lat: 51.01, Long: -1, Altitude: 35000},
		},
		{
			name:      "lateral movement still triggers a check",
			previous:  atc.Position{Lat: 51, Long: -1, Altitude: 19500},
			current:   atc.Position{Lat: 51.1, Long: -1, Altitude: 19500},
			wantCheck: true,
		},
		{
			name:     "enter handoff blocks both movement types",
			previous: atc.Position{Lat: 51, Long: -1, Altitude: 19500},
			current:  atc.Position{Lat: 51.1, Long: -1, Altitude: 20501},
			handoff:  atc.HandoffEnterSector,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, lower, _ := testCruiseSectors()
			engine := CommonTrafficEngine{AtcService: svc}
			ac := &atc.Aircraft{Registration: "TEST"}
			ac.Flight.Phase.Current = flightphase.Cruise.Index()
			ac.Flight.LastCheckedPosition = tt.previous
			ac.Flight.Position = tt.current
			// Use the controller at the destination position to test sampling without
			// starting an asynchronous handoff.
			ac.Flight.Comms.Controller = lower
			ac.Flight.Comms.CruiseHandoff = tt.handoff

			engine.CheckForCruiseSectorChange(ac)

			wantPosition := tt.previous
			if tt.wantCheck {
				wantPosition = tt.current
			}
			if ac.Flight.LastCheckedPosition != wantPosition {
				t.Errorf("checkpoint = %+v, want %+v", ac.Flight.LastCheckedPosition, wantPosition)
			}
			if ac.Flight.Comms.NextController != nil {
				t.Errorf("unexpected next controller = %v", ac.Flight.Comms.NextController)
			}
			if ac.Flight.Comms.CruiseHandoff != tt.handoff {
				t.Errorf("handoff = %d, want %d", ac.Flight.Comms.CruiseHandoff, tt.handoff)
			}
		})
	}
}

func TestCruiseAssignsMissingControllerAndCheckpoint(t *testing.T) {
	svc, _, upper := testCruiseSectors()
	engine := CommonTrafficEngine{AtcService: svc}
	ac := &atc.Aircraft{Registration: "TEST"}
	ac.Flight.Phase.Current = flightphase.Cruise.Index()
	ac.Flight.LastCheckedPosition = atc.Position{Lat: 51, Long: -1, Altitude: 19500}
	ac.Flight.Position = atc.Position{Lat: 51, Long: -1, Altitude: 20501}

	engine.CheckForCruiseSectorChange(ac)
	if ac.Flight.Comms.Controller != upper || ac.Flight.LastCheckedPosition != ac.Flight.Position {
		t.Errorf("controller = %v, checkpoint = %+v; want %v and %+v",
			ac.Flight.Comms.Controller, ac.Flight.LastCheckedPosition, upper, ac.Flight.Position)
	}
	if ac.Flight.Comms.NextController != nil {
		t.Errorf("unexpected handoff lookup after assignment: %v", ac.Flight.Comms.NextController)
	}
}
