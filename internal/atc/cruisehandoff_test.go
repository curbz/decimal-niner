package atc

import (
	"testing"
	"time"

	"github.com/curbz/decimal-niner/internal/flightphase"
)

func cruiseTestController(name, icao string, freqs []int) *Controller {
	return &Controller{
		Name: name, ICAO: icao, RoleID: 6, Freqs: freqs,
		Airspaces: []Airspace{{
			Floor: 0, Ceiling: 60000, MinLat: 50, MaxLat: 52, MinLon: -2, MaxLon: 0,
			Area: 4, Points: [][2]float64{{50, -2}, {52, -2}, {52, 0}, {50, 0}},
		}},
	}
}

func TestCruiseSectorHandoffSnapshots(t *testing.T) {
	tests := []struct {
		name string
		old  *Controller
		next *Controller
	}{
		{"different names", cruiseTestController("West", "WEST", []int{120000}), cruiseTestController("East", "EAST", []int{121000})},
		{"same name different ICAO", cruiseTestController("Center", "WEST", []int{120000}), cruiseTestController("Center", "EAST", []int{121000})},
		{"same name and ICAO different frequencies", cruiseTestController("Center", "CTR", []int{120000}), cruiseTestController("Center", "CTR", []int{121000})},
		{"next controller has no frequency", cruiseTestController("West", "WEST", []int{120000}), cruiseTestController("East", "EAST", nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Service{
				Config: &config{}, Controllers: []*Controller{tt.next}, Broadcast: make(chan *Aircraft, 2),
				UserState: UserState{ActiveFacilities: map[int]*Controller{1: tt.old, 2: tt.next}},
			}
			ac := &Aircraft{Registration: "TEST"}
			ac.Flight.Position = Position{Lat: 51, Long: -1, Altitude: 30000}
			ac.Flight.Comms.Controller = tt.old

			s.notifyCruisePositionChange(ac, 0, 0)

			var snapshots [2]*Aircraft
			for i := range snapshots {
				select {
				case snapshots[i] = <-s.Broadcast:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for handoff transmission")
				}
			}
			exit, entry := snapshots[0].Flight.Comms, snapshots[1].Flight.Comms
			if exit.CruiseHandoff != HandoffExitSector || !sameCruiseController(exit.Controller, tt.old) || exit.NextController == nil || !sameCruiseController(exit.NextController, tt.next) {
				t.Errorf("unexpected exit snapshot: %+v", exit)
			}
			if entry.CruiseHandoff != HandoffEnterSector || !sameCruiseController(entry.Controller, tt.next) || entry.NextController != nil {
				t.Errorf("unexpected entry snapshot: %+v", entry)
			}
			if ac.Flight.Comms.Controller != tt.next || ac.Flight.Comms.NextController != nil || ac.Flight.Comms.CruiseHandoff != NoHandoff {
				t.Errorf("handoff did not complete: %+v", ac.Flight.Comms)
			}
		})
	}
}

func TestCruiseSectorUnchangedOrMissing(t *testing.T) {
	current := cruiseTestController("Center", "CTR", []int{120000})
	for _, tt := range []struct {
		name        string
		controllers []*Controller
	}{
		{"same controller", []*Controller{cruiseTestController("Center", "CTR", []int{120000})}},
		{"no coverage", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &Service{Controllers: tt.controllers}
			ac := &Aircraft{Registration: "TEST"}
			ac.Flight.Position = Position{Lat: 51, Long: -1, Altitude: 30000}
			ac.Flight.Comms.Controller = current
			ac.Flight.Comms.NextController = &Controller{Name: "stale"}
			s.NotifyCruisePositionChange(ac)
			if ac.Flight.Comms.Controller != current || ac.Flight.Comms.NextController != nil || ac.Flight.Comms.CruiseHandoff != NoHandoff {
				t.Errorf("unexpected state: %+v", ac.Flight.Comms)
			}
		})
	}
}

func TestHandoffPhraseWithoutFrequency(t *testing.T) {
	s := &Service{}
	ac := &Aircraft{}
	ac.Flight.Comms.NextController = &Controller{Name: "Center"}
	if got := s.generateHandoffPhrase(ac); got != "" {
		t.Errorf("handoff phrase = %q, want empty", got)
	}
}

func TestCruisePhraseKeyWithTOD(t *testing.T) {
	for _, tt := range []struct {
		name    string
		handoff int
		want    string
	}{
		{"normal TOD", NoHandoff, "cruise_tod"},
		{"exit takes precedence", HandoffExitSector, "cruise_sector_exit"},
		{"entry takes precedence", HandoffEnterSector, "cruise_sector_entry"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ac := &Aircraft{}
			ac.Flight.ClearedTOD = true
			ac.Flight.Comms.CruiseHandoff = tt.handoff
			if got := cruisePhraseKey("cruise", flightphase.Cruise, ac); got != tt.want {
				t.Errorf("phrase key = %q, want %q", got, tt.want)
			}
		})
	}
}
