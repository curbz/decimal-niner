package mockserver

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/curbz/decimal-niner/internal/logger"
	"github.com/curbz/decimal-niner/internal/simdata"
	"github.com/curbz/decimal-niner/internal/traffic/trafficengines/trafficglobal"
	"github.com/curbz/decimal-niner/pkg/util"
	"github.com/gorilla/websocket"
)

type DatarefInfo struct {
	ID         int64  `json:"id"`
	IsWritable bool   `json:"is_writable"`
	Name       string `json:"name"`
	ValueType  string `json:"value_type"`
}

type mockVATSnapshot struct {
	SchemaVersion int            `json:"schemaVersion"`
	PlaneCount    int            `json:"planeCount"`
	Planes        []mockVATPlane `json:"planes"`
}

type mockVATPlane struct {
	PlaneID             int     `json:"planeID"`
	FlightNumber        string  `json:"flightNumber"`
	OperatorName        string  `json:"operatorName"`
	AircraftICAO        string  `json:"aircraftICAO"`
	SpawnedAircraftICAO string  `json:"spawnedAircraftICAO"`
	OriginICAO          string  `json:"originICAO"`
	DestinationICAO     string  `json:"destinationICAO"`
	State               string  `json:"state"`
	Latitude            float64 `json:"latitude"`
	Longitude           float64 `json:"longitude"`
	AltitudeFt          float64 `json:"altitudeFt"`
	SpeedKt             float64 `json:"speedKt"`
	HeadingDeg          float64 `json:"headingDeg"`
	CruiseAltitudeFt    float64 `json:"cruiseAltitudeFt"`
}

var (
	upgrader = websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	mu       sync.Mutex
	// maintain deterministic IDs per dataref name
	datarefIDs       = make(map[string]int64)
	nextID     int64 = 1000
	// mappings for id -> name and id -> value type (set when /datarefs is queried)
	idToName      = make(map[int64]string)
	idToValueType = make(map[int64]string)
	idToValue     = make(map[int64]any)
	// known datarefs and their canonical value types
	datarefDefs = map[string]string{

		simdata.DRSimFlightmodelPositionLatitude:  "double",
		simdata.DRSimFlightmodelPositionLongitude: "double",
		simdata.DRSimFlightmodelPositionElevation: "double",
		simdata.DRSimFlightmodelPositionPsi:       "float",
		simdata.DRSimFlightModelIsOnGround:        "int",

		simdata.DRSimCockpitRadiosCom1FreqHz: "int",
		simdata.DRSimCockpitRadiosCom2FreqHz: "int",

		simdata.DRSimATCCom1Active: "int",
		simdata.DRSimATCCom2Active: "int",

		simdata.DRSimATCCom1TunedFacility: "int",
		simdata.DRSimATCCom2TunedFacility: "int",

		simdata.DRSimTimeLocalDateDays: "int",
		simdata.DRSimTimeLocalTimeSec:  "float",
		simdata.DRSimTimeZuluTimeSec:   "float",

		// weather
		simdata.DRSimFlightmodelPositionMagVariation: "float",
		simdata.DRSimWeatherRegionTurbulence:         "float",
		simdata.DRSimWeatherRegionShearSpeed:         "float",
		simdata.DRSimWeatherRegionWindSpeed:          "float",
		simdata.DRSimWeatherRegionWindDirection:      "float",
		simdata.DRSimWeatherAircraftBarometer:        "float",
		simdata.DRSimWeatherRegionSeaLevelPressure:   "double",

		simdata.DRVATPlanesJSON:             "binary[]",
		simdata.DRVATPlanesFrequencySeconds: "float",

		simdata.DRTrafficEngineAIPositionLat:     "float[]",
		simdata.DRTrafficEngineAIPositionLong:    "float[]",
		simdata.DRTrafficEngineAIPositionHeading: "float[]",
		simdata.DRTrafficEngineAIPositionElev:    "float[]",

		simdata.DRTrafficEngineAIAircraftCode: "binary[]",
		simdata.DRTrafficEngineAIAirlineCode:  "binary[]",
		simdata.DRTrafficEngineAITailNumber:   "binary[]",

		simdata.DRTrafficEngineAIClass:     "int[]",
		simdata.DRTrafficEngineAIFlightNum: "int[]",

		simdata.DRTrafficEngineAIParking:     "binary[]",
		simdata.DRTrafficEngineAIFlightPhase: "int[]",
		simdata.DRTrafficEngineAIRunway:      "int[]",
	}
)

func idFor(name string) int64 {
	mu.Lock()
	defer mu.Unlock()
	if id, ok := datarefIDs[name]; ok {
		return id
	}
	id := nextID
	nextID++
	datarefIDs[name] = id
	return id
}

// Start starts the mock HTTP + WebSocket server on the given port (e.g. "8086").
// It returns the *http.Server so the caller can shut it down when desired.
func Start(port string) *http.Server {
	mux := http.NewServeMux()
	// register both exact and subtree patterns so requests to
	// /api/v2/datarefs and /api/v2/datarefs/{id}/value are routed
	// to the dispatcher which will further route to the value
	// handler when the path ends with "/value".
	mux.HandleFunc("/api/v2/datarefs", datarefsDispatcher)
	mux.HandleFunc("/api/v2/datarefs/", datarefsDispatcher)
	mux.HandleFunc("/api/v2", wsHandler)

	srv := &http.Server{Addr: ":" + port, Handler: mux}
	util.GoSafe(func() {
		logger.Log.Infof("mockserver: listening on %s", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Log.Infof("mockserver: ListenAndServe error: %v", err)
		}
	})
	return srv
}

func datarefsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Collect requested filters
	q := r.URL.Query()["filter[name]"]
	// If none provided, return the sim time datarefs
	if len(q) == 0 {
		q = []string{simdata.DRSimTimeLocalDateDays, simdata.DRSimTimeLocalTimeSec, simdata.DRSimTimeZuluTimeSec}
	}

	data := make([]DatarefInfo, 0, len(q))
	for _, name := range q {
		id := idFor(name)
		vt := "binary[]"
		if v, ok := datarefDefs[name]; ok {
			vt = v
		}
		// record mappings for later WS payload generation
		mu.Lock()
		idToName[id] = name
		idToValueType[id] = vt
		mu.Unlock()

		data = append(data, DatarefInfo{
			ID:         id,
			IsWritable: name == simdata.DRVATPlanesFrequencySeconds,
			Name:       name,
			ValueType:  vt,
		})
	}

	resp := map[string]interface{}{"data": data}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func datarefsDispatcher(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/value") {
		datarefValueHandler(w, r)
	} else {
		datarefsHandler(w, r)
	}
}

func datarefValueHandler(w http.ResponseWriter, r *http.Request) {
	// Path should be /api/v2/datarefs/{id}/value
	path := r.URL.Path
	if !strings.HasSuffix(path, "/value") {
		http.NotFound(w, r)
		return
	}
	// Extract id from /api/v2/datarefs/{id}/value
	parts := strings.Split(strings.TrimPrefix(path, "/api/v2/datarefs/"), "/")
	if len(parts) != 2 || parts[1] != "value" {
		http.NotFound(w, r)
		return
	}
	idStr := parts[0]
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	mu.Lock()
	name, nameOk := idToName[id]
	vt := idToValueType[id]
	mu.Unlock()

	if !nameOk || name == "" {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodPatch:
		if name != simdata.DRVATPlanesFrequencySeconds {
			http.Error(w, "dataref is not writable", http.StatusMethodNotAllowed)
			return
		}
		var request struct {
			Data *float64 `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, fmt.Sprintf("invalid dataref value: %v", err), http.StatusBadRequest)
			return
		}
		if request.Data == nil {
			http.Error(w, "missing dataref value", http.StatusBadRequest)
			return
		}
		mu.Lock()
		idToValue[id] = *request.Data
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	case http.MethodGet:
		mu.Lock()
		value, exists := idToValue[id]
		mu.Unlock()
		if !exists {
			value = samplePayloadForName(name, vt, 0)
		}

		resp := map[string]interface{}{"data": value}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func wsHandler(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.Log.Infof("mockserver: websocket upgrade error: %v", err)
		return
	}
	defer conn.Close()

	// read initial messages and react to subscription requests
	for {
		mt, msg, err := conn.ReadMessage()
		if err != nil {
			logger.Log.Errorf("mockserver: read error: %v", err)
			return
		}
		if mt != websocket.TextMessage {
			continue
		}

		var incoming map[string]json.RawMessage
		if err := json.Unmarshal(msg, &incoming); err != nil {
			logger.Log.Errorf("mockserver: invalid JSON: %v", err)
			continue
		}

		// Inspect "type" field
		var t string
		if v, ok := incoming["type"]; ok {
			json.Unmarshal(v, &t)
		}

		switch t {
		case "dataref_subscribe_values":
			// respond with a success result and then send an update
			var req struct {
				ReqID int64 `json:"req_id"`
			}
			json.Unmarshal(incoming["req_id"], &req.ReqID)

			// send result
			result := map[string]interface{}{"req_id": req.ReqID, "type": "result", "success": true}
			conn.WriteJSON(result)

			// Find subscribed ids (params.datarefs[].id)
			var params struct {
				Params struct {
					Datarefs []struct {
						Id int64 `json:"id"`
					} `json:"datarefs"`
				} `json:"params"`
			}
			json.Unmarshal(msg, &params)

			ids := make([]int64, 0, len(params.Params.Datarefs))
			for _, d := range params.Params.Datarefs {
				ids = append(ids, d.Id)
			}

			// Keep advancing the sample traffic while the client is subscribed.
			idsCopy := append([]int64(nil), ids...)
			util.GoSafe(func() {
				for i := 0; ; i++ {
					time.Sleep(750 * time.Millisecond)
					payload := make(map[string]interface{})
					for _, id := range idsCopy {
						mu.Lock()
						vt, vtOk := idToValueType[id]
						name, nameOk := idToName[id]
						mu.Unlock()

						if !vtOk {
							vt = ""
						}
						if !nameOk {
							name = ""
						}

						payload[strconv.FormatInt(id, 10)] = samplePayloadForName(name, vt, i)
					}
					msg := map[string]interface{}{"type": "dataref_update_values", "data": payload}
					if err := conn.WriteJSON(msg); err != nil {
						logger.Log.Infof("mockserver: stopping dataref updates: %v", err)
						return
					}
				}
			})

		default:
			// echo unknown messages
			logger.Log.Infof("mockserver: received unknown ws type=%q msg=%s", t, string(msg))
		}
	}
}

// samplePayloadForName returns an appropriate sample payload for the given
// dataref name and value type. The returned value is JSON-serializable and
// matches what the client expects for that type (e.g., numeric arrays or
// base64-encoded binary strings).
func samplePayloadForName(name, vt string, iter int) interface{} {
	now := time.Now() //.Add(-2 * time.Hour)
	hours, minutes, seconds := now.Clock()
	switch name {
	case simdata.DRVATPlanesJSON:
		return mockVATAircraftData(iter)

	// com active datarefs
	case simdata.DRSimATCCom1Active:
		return 0 // inactive
	case simdata.DRSimATCCom2Active:
		return 0 // inactive

	// //--- User Position (Heathrow Center) ---
	case simdata.DRSimFlightmodelPositionLatitude:
		return 51.471865 //+ (float64(iter) * 0.0005) // <-- uncommment to simulate user position changing
	case simdata.DRSimFlightmodelPositionLongitude:
		return -0.485958 //+ (float64(iter) * 0.0003) // <-- uncommment to simulate user position changing
	case simdata.DRSimFlightmodelPositionElevation:
		return 25.0 //+ float64(iter) // // <-- uncommment to simulate user position changing
	case simdata.DRSimFlightmodelPositionPsi:
		return 270.5 // Facing West towards Runway 27R
	case simdata.DRSimFlightModelIsOnGround:
		return int(1) // on ground

	// // --- User Radios (Heathrow Frequencies) ---
	case simdata.DRSimCockpitRadiosCom1FreqHz:
		return int(11850) // EGLL Tower
	case simdata.DRSimCockpitRadiosCom2FreqHz:
		return int(12190) // EGLL Ground
	case simdata.DRSimATCCom1TunedFacility:
		return -1 //3 // Tower
	case simdata.DRSimATCCom2TunedFacility:
		return -1 //2 // Ground

	// // --- User Position (Denver International - KDEN Center) ---
	// case simdata.DRSimFlightmodelPositionLatitude:
	// 	return 39.861667 //+ (float64(iter) * 0.0005) // <-- uncommment to simulate user position changing
	// case simdata.DRSimFlightmodelPositionLongitude:
	// 	return -104.673167 //+ (float64(iter) * 0.0003) // <-- uncommment to simulate user position changing
	// case simdata.DRSimFlightmodelPositionElevation:
	// 	return 1656.2 // KDEN Field Elevation is ~5,434 feet / 1,656.2 meters
	// case simdata.DRSimFlightmodelPositionPsi:
	// 	return 173.0 // Facing South towards Runway 17R/35L complex
	// case simdata.DRSimFlightModelIsOnGround:
	// 	return int(1) // on ground

	// //--- User Radios (Denver Frequencies) ---
	// case simdata.DRSimCockpitRadiosCom1FreqHz:
	// 	return int(13235) // KDEN Tower (Primary / East)
	// case simdata.DRSimCockpitRadiosCom2FreqHz:
	// 	return int(12185) // KDEN Ground (Primary / East)
	// case simdata.DRSimATCCom1TunedFacility:
	// 	return -1 //3 // Tower
	// case simdata.DRSimATCCom2TunedFacility:
	// 	return -1 //2 // Ground

	// --- Sim Time ---
	case simdata.DRSimTimeLocalDateDays:
		return now.YearDay() - 1 //15 // days since Jan 1 (16th Jan)
	case simdata.DRSimTimeLocalTimeSec:
		return hours*3600 + minutes*60 + seconds //39600.0 + float64(iter) // 11:00:00 am local time
	case simdata.DRSimTimeZuluTimeSec:
		return hours*3600 + minutes*60 + seconds //39600.0 + float64(iter) // 12:00:00 Zulu

	// --- Weather ---
	case simdata.DRSimWeatherAircraftBarometer:
		// Typical altimeter setting in Pascals
		return 101325.0 + (float64(iter) * 0.01)
	case simdata.DRSimWeatherRegionSeaLevelPressure:
		// Sea level pressure in Pascals (1013.25 hPa == 101325 Pa)
		return 101325.0 + (float64(iter) * 1.0)
	case simdata.DRSimFlightmodelPositionMagVariation:
		return 1.1
	case simdata.DRSimWeatherRegionTurbulence:
		return []float64{0.2 + float64(iter/10)}
	case simdata.DRSimWeatherRegionShearSpeed:
		return []float64{1.0 + float64(iter/2)}
	case simdata.DRSimWeatherRegionWindSpeed:
		return []float64{5.0 + float64(iter)}
	case simdata.DRSimWeatherRegionWindDirection:
		// Keep direction fixed to avoid runway flow churn while using mock data.
		return []float64{90.0}

	// --- AI Aircraft Data (Moving around EGLL) ---
	case simdata.DRTrafficEngineAIPositionLat:
		return []float64{
			51.4695,                           // AC1: Near Terminal 5
			51.4710 + (float64(iter) * 0.001), // AC2: Taxiing toward 27R
			51.4770 + (float64(iter) * 0.005), // AC3: On Final Approach
		}

	case simdata.DRTrafficEngineAIPositionLong:
		return []float64{
			-0.4870,
			-0.4600 + (float64(iter) * 0.001),
			-0.3500 + (float64(iter) * 0.005),
		}

	case simdata.DRTrafficEngineAIPositionHeading:
		return []float64{90.0, 270.0, 270.0}

	case simdata.DRTrafficEngineAIPositionElev:
		return []float64{
			25.0,  // Ground
			25.0,  // Ground
			300.5, // Descending on Final
		}

	case simdata.DRTrafficEngineAIAircraftCode:
		// B378, A320, A359
		s := "B788\x00A320\x00A359\x00"
		return base64.StdEncoding.EncodeToString([]byte(s))

	case simdata.DRTrafficEngineAIClass:
		return []int{5, 2, 4}

	case simdata.DRTrafficEngineAIAirlineCode:
		s := "BAW\x00EZY\x00VIR\x00" // British Airways, EasyJet, Virgin Atlantic
		return base64.StdEncoding.EncodeToString([]byte(s))

	case simdata.DRTrafficEngineAIFlightPhase:
		// Provide deterministic transitions per-iteration for the three sample aircraft:
		// G-AOWK Speedbird 138 Heavy (index 0): Parked -> Startup -> TaxiOut
		// G-BCOL Easy 599			  (index 1): TaxiOut -> Depart -> Climbout
		// G-ARBD Virgin 342 Heavy    (index 2): Approach -> Final -> Braking
		mod := iter % 3
		switch mod {
		case 0:
			return []int{trafficglobal.FP_Parked, trafficglobal.FP_TaxiOut, trafficglobal.FP_Approach}
		case 1:
			return []int{trafficglobal.FP_Startup, trafficglobal.FP_Depart, trafficglobal.FP_Final}
		default:
			return []int{trafficglobal.FP_TaxiOut, trafficglobal.FP_Climbout, trafficglobal.FP_Braking}
		}

	case simdata.DRTrafficEngineAIRunway:
		return []float64{4994866, 5388082, 5388082, 5388082}

	case simdata.DRTrafficEngineAITailNumber:
		// G-AOWK,138,EGLL,KLAX,4,10,25,4,21,45,154 <-- departure
		// G-BCOL,599,EGLL,LOWW,4,9,0,4,11,30,309   <-- departure
		// G-ARBD,342,LFMN,EGLL,4,9,45,4,12,0,289   <-- arrival

		s := "G-AOWK\x00G-BCOL\x00G-ARBD\x00"
		return base64.StdEncoding.EncodeToString([]byte(s))

	case simdata.DRTrafficEngineAIFlightNum:
		return []int{138, 599, 342}

	case simdata.DRTrafficEngineAIParking:
		s := "22\x00RAMP 19\x00215L\x00"
		return base64.StdEncoding.EncodeToString([]byte(s))
	}

	// Fallback based on declared value type
	switch vt {
	case "float[]":
		return []float64{1.1 + float64(iter), 2.2 + float64(iter)}
	case "int[]":
		return []int{1 + iter, 2 + iter, 3 + iter}
	default:
		s := fmt.Sprintf("VAL%02d\x00VAL%02d\x00", iter, iter)
		return base64.StdEncoding.EncodeToString([]byte(s))
	}
}

func mockVATAircraftData(iter int) string {
	states := []string{"Static", "Taxiing", "Taking Off", "Cruising", "Landing", "Taxiing", "Finished"}
	planes := []mockVATPlane{
		{
			PlaneID: 21, FlightNumber: "UAL2391", OperatorName: "UAL",
			AircraftICAO: "B738", SpawnedAircraftICAO: "B738",
			OriginICAO: "EGLL", DestinationICAO: "EHAM",
			CruiseAltitudeFt: 34000, HeadingDeg: 90,
		},
		{
			PlaneID: 22, FlightNumber: "SWA1420", OperatorName: "SWA",
			AircraftICAO: "B737", SpawnedAircraftICAO: "B737",
			OriginICAO: "EGLL", DestinationICAO: "EDDF",
			CruiseAltitudeFt: 36000, HeadingDeg: 110,
		},
		{
			PlaneID: 23, FlightNumber: "SKW5281", OperatorName: "SKW",
			AircraftICAO: "E175", SpawnedAircraftICAO: "E175",
			OriginICAO: "EGLL", DestinationICAO: "LFPG",
			CruiseAltitudeFt: 28000, HeadingDeg: 80,
		},
	}
	for i := range planes {
		stateIndex := (iter + i*2) % len(states)
		planes[i].State = states[stateIndex]
		// Keep VAT aircraft in the same area as the default mock user position (EGLL)
		// so they are visible on the radar scope without additional panning/zooming.
		planes[i].Latitude = 51.470 + float64(i)*0.01
		planes[i].Longitude = -0.49 + float64(i)*0.012
		planes[i].AltitudeFt = 90
		switch stateIndex {
		case 1, 5:
			planes[i].SpeedKt = 12
		case 2:
			planes[i].AltitudeFt = 5600
			planes[i].SpeedKt = 150
		case 3:
			planes[i].AltitudeFt = 30000
			planes[i].SpeedKt = 420
		case 4:
			planes[i].AltitudeFt = 9000
			planes[i].SpeedKt = 180
		}
	}

	snapshot := mockVATSnapshot{
		SchemaVersion: 1,
		PlaneCount:    len(planes),
		Planes:        planes,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		logger.Log.Errorf("mockserver: could not encode VAT aircraft sample: %v", err)
		return ""
	}
	return base64.StdEncoding.EncodeToString(raw)
}
