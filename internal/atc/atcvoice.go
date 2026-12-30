package atc

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"

	"golang.org/x/text/runes"

	"github.com/curbz/decimal-niner/internal/constants"
	"github.com/curbz/decimal-niner/internal/flightclass"
	"github.com/curbz/decimal-niner/internal/flightphase"
	"github.com/curbz/decimal-niner/internal/logger"
	"github.com/curbz/decimal-niner/internal/pcl"

	"github.com/curbz/decimal-niner/pkg/geometry"
	"github.com/curbz/decimal-niner/pkg/util"
)

type VoicesConfig struct {
	PhrasesFile              string `yaml:"phrases_file"`
	UnicomPhrasesFile        string `yaml:"unicom_phrases_file"`
	Piper                    Piper  `yaml:"piper"`
	Sox                      Sox    `yaml:"sox"`
	HandoffValedictionFactor int    `yaml:"handoff_valediction_factor"`
	SayAgainFactor           int    `yaml:"say_again_factor"`
}

// +----------------------------------------------------------+
// | ATCMessage represents a single ATC communication message |
// +----------------------------------------------------------+
type ATCMessage struct {
	ControllerICAO string
	AircraftSnap   *Aircraft
	Role           string
	Text           string
	CountryCode    string
	ControllerName string
}

type Exchange struct {
	ID        string   `json:"id"`
	Initiator string   `json:"initiator"` // "pilot" or "atc"
	Pilot     string   `json:"pilot"`
	ATC       string   `json:"atc"`
	Weighting *float64 `json:"weighting,omitempty"`
}

type Piper struct {
	Application    string    `yaml:"application"`
	VoiceDirectory string    `yaml:"voice_directory"`
	Speakers       []Speaker `yaml:"speakers"`
}

type Speaker struct {
	FileName string `yaml:"voice_file"`
	IDs      []int  `yaml:"ids"`
}

type Sox struct {
	Application string `yaml:"application"`
}

// PreparedAudio holds a ready-to-play piper command and its metadata
type PreparedAudio struct {
	PiperCmd   *exec.Cmd
	PiperOut   io.ReadCloser
	SampleRate int
	NoiseType  string
	Msg        ATCMessage
	Voice      string      // This should be the filename (baseName)
	VoiceLock  *sync.Mutex // The lock associated with that filename
}

var radioQueue chan *ATCMessage
var radioPlayer chan *PreparedAudio

// PiperConfig represents the structure of the Piper ONNX model JSON config
type PiperConfig struct {
	Audio struct {
		SampleRate int `json:"sample_rate"`
	} `json:"audio"`
}

// RadioController replaces CurrentPlayback
var RadioController = struct {
	sync.Mutex
	ActiveCmd *exec.Cmd
	IsMuted   bool
}{}

// main function to recieve aircraft updates for phrase generation
func (s *Service) startComms() {

	// main loop to read from channel and process instructions
	util.GoSafe(func() {
		for ac := range s.Broadcast {
			// process instructions here based on aircraft phase or other criteria
			// this process may generate a new exchange between aircraft and ATC

			// log message with remaining capacity of channel buffer
			util.LogWithLabel(ac.Registration, "transmission required (channel buffer remaining capacity: %d)", cap(s.Broadcast)-len(s.Broadcast))

			// first validate we have a controller assigned as we shoud not be receiving updates for flights without controllers, but this is a safeguard against potential nil pointer panics
			if ac.Flight.Comms.Controller == nil {
				util.LogErrWithLabel(ac.Registration, "error: no controller assigned")
				continue
			}

			var phaseFacility PhaseFacility
			var fp flightphase.FlightPhase
			if ac.Flight.Phase.End {
				fp = flightphase.FlightPhase(ac.Flight.Phase.Previous)
			} else {
				fp = flightphase.FlightPhase(ac.Flight.Phase.Current)
			}
			phaseFacility, exists := atcFacilityByPhaseMap[fp]
			if !exists {
				util.LogErrWithLabel(ac.Registration, "error: phase facility not found for flight phase %v", fp)
				continue
			}

			var phraseSource map[string][]Exchange
			if ac.Flight.Comms.Controller.RoleID == 0 {
				phraseSource = s.VoiceManager.PhraseClasses.phrasesUnicom
			} else {
				phraseSource = s.VoiceManager.PhraseClasses.phrases
			}

			phraseKey := phaseFacility.atcPhase

			// --------------- sub-phase detection ----------------

			// subphases
			// - "cruise_sector_exit": when Flight.Comms.CruiseHandoff is HandoffExitSector, indicating the aircraft is exiting the current cruise sector
			// - "cruise_sector_entry": when Flight.Comms.CruiseHandoff is HandoffEnterSector, indicating the aircraft is entering a new cruise sector
			// - "cruise_tod": 	when Flight.ClearedTOD is true in cruise phase, indicating the aircraft has passed its top of descent point
			// - "intercept_final": when Flight.FinalIntercepted is true in approach phase, indicating the aircraft has been cleared to intercept the final approach course
			// - "traffic_alert": when ac.Flight.ActiveManeuver is not nil, indicating the aircraft is performing a collision avoidance maneuver
			// - "traffic_alert_resolution": when ac.Flight.ActiveManeuver is not nil and ac.Flight.ActiveManeuver.Resolved is true, indicating the aircraft has completed a collision avoidance maneuver
			// - "holding_level_change": when ac.Flight.Holding is not nil and ac.Flight.Holding.ArrivedAtHoldFix is true and ac.Flight.TargetAltitude is not equal to ac.Flight.Holding.TargetHoldAlt, indicating the aircraft has arrived at the hold fix and is changing altitude to the assigned holding altitude

			phraseKey = cruisePhraseKey(phraseKey, fp, ac)

			// "intercept_final" detection
			if fp == flightphase.Approach && ac.Flight.FinalInterceptTickCount == 2 {
				phraseKey = "intercept_final"
			}

			// "traffic_alert" detection
			if ac.Flight.ActiveManeuver != nil {
				if ac.Flight.ActiveManeuver.Resolved {
					phraseKey = "traffic_alert_resolved"
				} else {
					phraseKey = "traffic_alert"
				}
			}

			// hold level change detection
			if fp == flightphase.Holding && ac.Flight.Holding != nil &&
				ac.Flight.Holding.ArrivedAtHoldFix && ac.Flight.TargetAltitude != ac.Flight.Holding.TargetHoldAlt {
				phraseKey = "holding_level_change"
			}
			// ----------- end of sub-phase detection --------------

			if ac.Flight.Phase.End {
				phraseKey = phaseFacility.atcPhase + "_end"
			}
			exchanges, exists := phraseSource[phraseKey]
			if !exists || len(exchanges) == 0 {
				util.LogWarnWithLabel(ac.Registration, "no phrases found for phrase key %s", phraseKey)
				continue
			}

			// select exchange using optional weighting (defaults to equal weighting)
			exchange := selectWeightedExchange(exchanges)

			// didSayAgain bool ensures 'say again' cannot be repeated for the same pilot/controller exchange
			didSayAgain := false
			if exchange.Initiator == "pilot" {
				// pilot's initial phrase
				s.preparePhrase(exchange.Pilot, "PILOT", ac)
				// if not unicom then ATC responds
				if ac.Flight.Comms.Controller.RoleID != 0 {
					// randomised 'say again'
					if IsAirborne(fp.Index(), true) && rand.Intn(s.Config.ATC.Voices.SayAgainFactor) == 0 && !didSayAgain {
						// atc asks pilot to repeat request
						s.preparePhrase("{$CALLSIGN} say again", roleNameMap[phaseFacility.roleId], ac)
						// pilot repeats phrase
						s.preparePhrase(exchange.Pilot, "PILOT", ac)
					}
					// atc responds
					s.preparePhrase(exchange.ATC, roleNameMap[phaseFacility.roleId], ac)
					// pilot reads back atc instructions, but not for shutdown to avoid unecessary repetition
					// also check if read back is explicitly precluded
					if fp != flightphase.Shutdown && !strings.Contains(exchange.ATC, "{NOREADBACK}") {
						s.preparePhrase(autoReadback(exchange.ATC), "PILOT", ac)
					}
				}
			}

			if exchange.Initiator == "atc" {
				// atc initiates call to pilot
				s.preparePhrase(exchange.ATC, roleNameMap[phaseFacility.roleId], ac)
				// randomised 'say again'
				if rand.Intn(s.Config.ATC.Voices.SayAgainFactor) == 0 && !didSayAgain {
					// pilot asks atc to repeat request
					s.preparePhrase("{$FACILITY} say again", "PILOT", ac)
					// atc repeats instructions
					s.preparePhrase(exchange.ATC, roleNameMap[phaseFacility.roleId], ac)
				}
				if exchange.Pilot == "" {
					// if the selected exchange does not specify a pilot response and the ATC exchange phrase does not
					// explicitly preclude readback, the pilot will read back atc instructions
					if !strings.Contains(exchange.ATC, "{NOREADBACK}") {
						s.preparePhrase(autoReadback(exchange.ATC), "PILOT", ac)
					}
				} else {
					// else the pilot responds with the specified exchange phrase
					s.preparePhrase(exchange.Pilot, "PILOT", ac)
				}
			}
		}
	})
}

func (s *Service) SetRadioMute(mute bool) {

	// return without action if trying to mute but already muted or trying to unmute but already unmuted
	if (mute && RadioController.IsMuted) || (!mute && !RadioController.IsMuted) {
		return
	}

	RadioController.Lock()
	defer RadioController.Unlock()

	RadioController.IsMuted = mute
	logger.Log.Infof("RadioController.IsMuted changed to %v", mute)

	// If we are muting, kill any CURRENT playback immediately
	if mute && RadioController.ActiveCmd != nil && RadioController.ActiveCmd.Process != nil {
		logger.Log.Info("com radio activity detected: killing active playback and muting queue")
		_ = RadioController.ActiveCmd.Process.Kill()
		RadioController.ActiveCmd = nil
	}
}

func exchangeWeight(ex Exchange) float64 {
	if ex.Weighting == nil {
		return 1.0
	}
	return *ex.Weighting
}

func selectWeightedExchange(exchanges []Exchange) Exchange {
	return selectWeightedExchangeFrom(exchanges, rand.Float64())
}

func selectWeightedExchangeFrom(exchanges []Exchange, r float64) Exchange {
	if len(exchanges) == 1 {
		return exchanges[0]
	}

	totalWeight := 0.0
	for _, ex := range exchanges {
		w := exchangeWeight(ex)
		if w > 0 {
			totalWeight += w
		}
	}
	if totalWeight <= 0 {
		idx := int(r * float64(len(exchanges)))
		if idx < 0 {
			idx = 0
		} else if idx >= len(exchanges) {
			idx = len(exchanges) - 1
		}
		return exchanges[idx]
	}

	target := r * totalWeight
	cumulative := 0.0
	lastPositive := -1
	for i, ex := range exchanges {
		w := exchangeWeight(ex)
		if w <= 0 {
			continue
		}
		lastPositive = i
		cumulative += w
		if target < cumulative {
			return ex
		}
	}
	return exchanges[lastPositive]
}

// autoReadback will generate the pilot's readback phrase from the original
// this entails moving {CALLSIGN} from the beginning to the end and
// removng any text enclosed in square brackets
func autoReadback(phrase string) string {
	phrase = strings.TrimPrefix(phrase, "{$CALLSIGN}")
	phrase = strings.TrimPrefix(phrase, "$CALLSIGN")
	phrase = strings.TrimPrefix(phrase, ",")
	phrase = strings.TrimSuffix(phrase, ".")
	phrase = phrase + " {$CALLSIGN}"
	phrase = removeSquareBracketedPhrases(phrase)
	return phrase
}

func removeSquareBracketedPhrases(input string) string {
	re := regexp.MustCompile((`\[[^\]]*\]`))
	result := re.ReplaceAllString(input, "")
	return result
}

// preparePhrase prepares the phrase and creates an ATC message
// role is either "PILOT" or the facility type e.g "Tower"
func (s *Service) preparePhrase(phrase, role string, ac *Aircraft) {

	// call PCL interpreter
	phrase, err := pcl.ProcessPhrase(phrase, s.newPCLContext(ac, role))
	if err != nil {
		logger.Log.Errorf("Unexpected PCL error: %v", err)
	}

	// --- remove PCL statements ---
	if strings.Contains(phrase, "{NOREADBACK}") {
		phrase = strings.ReplaceAll(phrase, "{NOREADBACK}", "")
	}

	phrase = translateNumerics(phrase)
	phrase = cleanPhrase(phrase)

	msg := &ATCMessage{ac.Flight.Comms.Controller.ICAO, ac, role,
		phrase, ac.Flight.Comms.CountryCode, ac.Flight.Comms.Controller.Name,
	}

	util.LogWithLabel(msg.AircraftSnap.Registration, "sending phrase to radio queue for speech generation: %s", msg.Text)

	// send message to radio queue
	select {
	case radioQueue <- msg:
		//success - message sent to buffer
	default:
		util.LogWarnWithLabel(msg.AircraftSnap.Registration, "radio queue is full. speech generation skipped")
	}
}

func (s *Service) newPCLContext(ac *Aircraft, role string) pcl.PCLContext {

	var rwy *Runway
	if ac.Flight.AssignedRunway == nil {
		phaseICAO := getAirportICAObyPhaseClass(ac)
		rwy = s.GetAirportRunwayByICAO(phaseICAO, ac.Flight.AssignedRunwayName)
	} else {
		rwy = ac.Flight.AssignedRunway
	}

	return pcl.PCLContext{
		// --- RAW DATA ($) ---
		"$VECTORING": func(args ...string) interface{} { return ac.Flight.Vectoring },
		"$DELAY":     func(args ...string) interface{} { return ac.Flight.DepartureDelay },
		"$ALTITUDE":  func(args ...string) interface{} { return int(math.Round(ac.Flight.Position.Altitude)) },
		"$CALLSIGN":  func(args ...string) interface{} { return strings.ToLower(ac.Flight.Comms.Callsign) },
		"$FACILITY": func(args ...string) interface{} {
			if ac.Flight.Comms.Controller != nil {
				return ac.Flight.Comms.Controller.Name
			} else {
				util.LogWarnWithLabel(ac.Registration, "no controller assigned for facility resolution")
				return ""
			}
		},
		"$SQUAWK": func(args ...string) interface{} { return ac.Flight.Squawk },
		"$HEADING": func(args ...string) interface{} {
			return fmt.Sprintf("%03d", int(math.Round(geometry.NormalizeHeading(ac.Flight.Position.Heading))))
		},
		"$ATC_HEADING": func(args ...string) interface{} {
			return fmt.Sprintf("%03d", int(math.Round(geometry.NormalizeHeading(ac.Flight.TargetHeading))))
		},
		"$RUNWAY":        func(args ...string) interface{} { return ac.Flight.AssignedRunwayName },
		"$DESTINATION":   func(args ...string) interface{} { return ac.Flight.Destination },
		"$BARO_SEALEVEL": func(args ...string) interface{} { return int(math.Round(s.Weather.Baro.Sealevel)) },
		"$BARO_AIRCRAFT": func(args ...string) interface{} { return int(math.Round(s.Weather.Baro.Flight)) },
		"$WIND_SPEED":    func(args ...string) interface{} { return s.Weather.Wind.Speed },
		"$WIND_SHEAR":    func(args ...string) interface{} { return s.Weather.Wind.Shear },
		"$TURBULENCE":    func(args ...string) interface{} { return s.Weather.Turbulence },
		"$PARKING":       func(args ...string) interface{} { return ac.Flight.AssignedParkingName },
		"$APPROACH_TYPE": func(args ...string) interface{} {
			if rwy != nil {
				util.LogDebugWithLabel(ac.Registration, "controller says highest precision approach is %s", rwy.HighestPrecisionApproach)
				return rwy.HighestPrecisionApproach
			} else {
				return ""
			}
		},
		"$HOLD_FIX_NAME": func(args ...string) interface{} {
			holding := ac.Flight.Holding
			if holding == nil {
				return ""
			}
			holdfix := s.GetHoldByIdent(holding.AssignedHoldIdent)
			if holdfix == nil {
				return ""
			} else {
				util.LogDebugWithLabel(ac.Registration, "controller says nearest hold is %s", holdfix.FullName)
				return holdfix.FullName
			}
		},
		"$HOLD_FIX_IDENT": func(args ...string) interface{} {
			holding := ac.Flight.Holding
			if holding == nil {
				return ""
			}
			holdfix := s.GetHoldByIdent(holding.AssignedHoldIdent)
			if holdfix == nil {
				return ""
			} else {
				util.LogDebugWithLabel(ac.Registration, "controller says nearest hold identifier is %s", holdfix.Ident)
				return holdfix.Ident
			}
		},
		"$MA_HEADING": func(args ...string) interface{} {
			if rwy != nil {
				util.LogDebugWithLabel(ac.Registration, "controller says missed approach heading is %d", rwy.MAHeading)
				return rwy.MAHeading
			} else {
				return 0
			}
		},
		"$MA_ALTITUDE": func(args ...string) interface{} {
			if rwy != nil {
				util.LogDebugWithLabel(ac.Registration, "controller says missed approach altitude is %d", rwy.MAalt)
				return rwy.MAalt
			} else {
				return 0
			}
		},
		"$MA_FIX": func(args ...string) interface{} {
			if rwy != nil {
				util.LogDebugWithLabel(ac.Registration, "controller says missed approach fix is %s", rwy.MAFix)
				return rwy.MAFix
			} else {
				return ""
			}
		},
		"$FA_ALTITUDE": func(args ...string) interface{} {
			if rwy != nil {
				util.LogDebugWithLabel(ac.Registration, "controller says final fix approach altitude is %d", rwy.FAFalt)
				return rwy.FAFalt
			} else {
				return 0
			}
		},

		// --- FORMATTED MACROS (@) ---
		// --- RUNWAY & TAXI ---
		"@RUNWAY": func(args ...string) interface{} {
			return translateRunway(ac.Flight.AssignedRunwayName)
		},
		"@RUNWAY_HOLD": func(args ...string) interface{} {
			return formatRunwayHold(ac)
		},
		"@RUNWAY_EXIT": func(args ...string) interface{} {
			return formatRunwayExit(ac)
		},
		"@TAXIPATH": func(args ...string) interface{} {
			return collateTaxipath(ac)
		},
		"@PARKING": func(args ...string) interface{} {
			var icao string
			if ac.Flight.Comms.Controller == nil {
				icao = s.GetClosestAirport(ac.Flight.Position.Lat, ac.Flight.Position.Long, 10000)
			} else {
				icao = ac.Flight.Comms.Controller.ICAO
			}
			return formatParking(ac.Flight.AssignedParkingName, isNorthAmerica(icao))
		},

		// --- DEPARTURE & ARRIVAL ---
		"@SID": func(args ...string) interface{} {
			includeClimbAltitude := true //default
			transLevel := 0
			if len(args) > 0 {
				includeClimbAltitude, _ = strconv.ParseBool(args[0])
				transLevel = getTransitionLevel(s.getTransistionAltitude(ac), s.Weather.Baro.Sealevel)
			}
			// transition Level is not strictly required for SID formatting but is required if we are including altitude
			return formatSID(ac, includeClimbAltitude, transLevel)
		},
		"@STAR": func(args ...string) interface{} {
			includeDescentAltitude := true //default
			transLevel := 0
			if len(args) > 0 {
				includeDescentAltitude, _ = strconv.ParseBool(args[0])
				transLevel = getTransitionLevel(s.getTransistionAltitude(ac), s.Weather.Baro.Sealevel)
			}
			// transition Level is not strictly required for STAR formatting but is required if we are including altitude
			return formatSTAR(ac, includeDescentAltitude, transLevel)
		},
		"@APPROACH_TYPE": func(args ...string) interface{} {
			res := ""
			if rwy != nil {
				util.LogDebugWithLabel(ac.Registration, "controller says highest precision approach is %s", rwy.HighestPrecisionApproach)
				res = rwy.HighestPrecisionApproach
			}
			return strings.TrimSpace(res + " approach")
		},
		"@DESTINATION": func(args ...string) interface{} {
			if ac.Flight.Destination == "" {
				return "as filed"
			}
			return formatAirportName(ac.Flight.Destination, s.Airports)
		},
		"@ATC_HEADING": func(args ...string) interface{} {
			// calculate whether the heading is a left or right turn from the current heading to the target heading
			// 1. calculate the shortest signed difference (-180 to +180)
			turnDiff := geometry.NormalizeDiffDegrees(ac.Flight.TargetHeading, ac.Flight.Position.Heading)
			// 2. determine turn direction
			turnDirection := "right"
			if turnDiff < 0 {
				turnDirection = "left"
			}
			return fmt.Sprintf("turn %s heading %03d", turnDirection, int(math.Round(geometry.NormalizeHeading(ac.Flight.TargetHeading))))
		},
		"@CONFLICT_CLOCK_POS": func(args ...string) interface{} {
			if ac == nil || ac.Flight.ActiveManeuver == nil {
				return "twelve o'clock"
			}
			return conflictClockPosition(ac.Flight.ActiveManeuver.ThreatRelativeBearing)
		},
		// --- MISSED APPROACH LOGIC ---
		"@MA_HEADING": func(args ...string) interface{} {
			if rwy != nil && rwy.MAHeading > 0 {
				r := fmt.Sprintf("heading %d", rwy.MAHeading)
				util.LogDebugWithLabel(ac.Registration, "controller says missed approach heading is %s", r)
				return r
			}
			return "runway heading"
		},
		"@MA_ALTITUDE": func(args ...string) interface{} {
			if rwy != nil && rwy.MAalt > 0 {
				transAlt := s.getTransistionAltitude(ac)
				transLevel := getTransitionLevel(transAlt, s.Weather.Baro.Sealevel)
				r := formatAltitude(float64(rwy.MAalt), transLevel, ac.Flight.Phase)
				util.LogDebugWithLabel(ac.Registration, "controller says missed approach altitude is %s", r)
				return r
			}
			return "missed approach altitude"
		},
		"@MA_FIX": func(args ...string) interface{} {
			var r string
			if rwy != nil && rwy.MAFix != "" {
				r = rwy.MAFix
				util.LogDebugWithLabel(ac.Registration, "controller says missed approach fix/hold is %s", r)
			} else {
				r = "published hold"
			}
			return r
		},

		// --- ALTITUDE & BARO ---
		"@ALTITUDE": func(args ...string) interface{} {
			transitionAlt := s.getTransistionAltitude(ac)
			transitionLevel := getTransitionLevel(transitionAlt, s.Weather.Baro.Sealevel)
			return formatAltitude(ac.Flight.Position.Altitude, transitionLevel, ac.Flight.Phase)
		},
		"@ALT_CLEARANCE": func(args ...string) interface{} {
			transAlt := s.getTransistionAltitude(ac)
			transLevel := getTransitionLevel(transAlt, s.Weather.Baro.Sealevel)
			clearance := s.determineAltClearance(ac, s.GetAirportByICAO(getAirportICAObyPhaseClass(ac)), rwy)
			return generateAltClearance(ac.Flight.Position.Altitude, transLevel, clearance, ac.Flight.Phase)
		},
		"@BARO": func(args ...string) interface{} {
			var icao string
			pascals := s.Weather.Baro.Sealevel
			if ac.Flight.Comms.Controller == nil {
				pascals = 101325 // standard pressure as default if no controller assigned to avoid errors in baro formatting
				icao = s.GetClosestAirport(ac.Flight.Position.Lat, ac.Flight.Position.Long, 10000)
			} else {
				icao = ac.Flight.Comms.Controller.ICAO
			}
			r := formatBaro(pascals, isNorthAmerica(icao))
			util.LogDebugWithLabel(ac.Registration, "controller says barometric pressure is %s", r)
			return r
		},

		// --- WEATHER & CONTROLLER ---
		"@WIND":       func(args ...string) interface{} { return s.formatWind() },
		"@SHEAR":      func(args ...string) interface{} { return s.formatWindShear() },
		"@TURBULENCE": func(args ...string) interface{} { return s.formatTurbulence(role) },
		"@HANDOFF":    func(args ...string) interface{} { return s.generateHandoffPhrase(ac) },
		"@VALEDICTION": func(args ...string) interface{} {
			return s.generateValediction(1)
		},
		"@DELAY": func(args ...string) interface{} {
			if ac.Flight.DepartureDelay == 0 {
				return ""
			}
			return fmt.Sprintf("expect a delay of around %d minutes", ac.Flight.DepartureDelay)
		},
		"@HOLD_FIX": func(args ...string) interface{} {
			var r string
			if ac.Flight.Comms.Controller == nil {
				r = "published hold"
			} else {
				holding := ac.Flight.Holding
				if holding == nil {
					r = "published hold"
				} else {
					holdfix := s.GetHoldByIdent(holding.AssignedHoldIdent)
					if holdfix != nil {
						if holdfix.FullName != "" {
							r = holdfix.FullName
						} else {
							r = holdfix.Ident
						}
						util.LogDebugWithLabel(ac.Registration, "controller says hold fix is %s", r)
					} else {
						r = "published hold"
					}
				}
			}
			return r
		},
	}
}

func cleanPhrase(phrase string) string {

	// 1. Decompose accents (é becomes e + ´)
	t := transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	phrase, _, _ = transform.String(t, phrase)

	phrase = strings.ReplaceAll(phrase, "  ", " ")
	phrase = strings.ReplaceAll(phrase, " .", ".")

	re := regexp.MustCompile(`\.[\s\.]*$`)
	phrase = re.ReplaceAllString(phrase, ".")

	var reSanitize = regexp.MustCompile(`[^a-zA-Z0-9\s\.,\-\']`)
	phrase = reSanitize.ReplaceAllString(phrase, "")

	phrase = strings.TrimSuffix(phrase, ",")
	phrase = strings.TrimSpace(phrase)

	return phrase
}

// PrepSpeech picks up text and starts the Piper process immediately
func PrepSpeech(piperPath string, vm *VoiceManager) {

	// channel queue processing loop
	for msg := range radioQueue {

		util.LogWithLabel(msg.AircraftSnap.Registration, "radio queue received phrase (channel buffer remaining capacity: %d)", cap(radioQueue)-len(radioQueue))

		voice, onnx, rate, noise, speakerID := vm.resolveVoice(msg)

		// PROTECT: If voice name is empty, we can't speak
		if voice == "" {
			util.LogErrWithLabel(msg.AircraftSnap.Registration, "error: voice key is empty, skipping speech generation")
			continue
		}

		// Lock remains based on 'voice' (the .onnx filename) to prevent concurrent
		// access to the same model file/memory by different Piper instances.
		vLock := vm.getVoiceLock(voice)
		if vLock == nil {
			util.LogErrWithLabel(msg.AircraftSnap.Registration, "error: Could not retrieve lock for voice: %s", voice)
			continue
		}
		vLock.Lock()

		// final phrase manipulation - translate words in dictionaries to phonetic spelling
		baseLang := strings.ToUpper(voice[0:2])
		localeCode := strings.ToUpper(voice[0:5])

		// global/base language replacements
		if baseEngine, ok := vm.dictionaries[baseLang]; ok {
			msg.Text = baseEngine.Apply(msg.Text)
		}

		// country replacements
		// will only run if the locale is specific and exists
		if localeCode != baseLang {
			if localeEngine, ok := vm.dictionaries[localeCode]; ok {
				msg.Text = localeEngine.Apply(msg.Text)
			}
		}

		cmd := exec.Command(piperPath,
			"--model", onnx,
			"--speaker", speakerID,
			"--output-raw",
			"--length_scale", "0.8",
		)

		stdin, err := cmd.StdinPipe()
		if err != nil {
			util.LogErrWithLabel(msg.AircraftSnap.Registration, "error obtaining piper stdin pipe: %v", err)
			vLock.Unlock() // CRITICAL: Unlock if we fail before passing to radioPlayer
			continue
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			util.LogErrWithLabel(msg.AircraftSnap.Registration, "error obtaining piper stdout pipe: %v", err)
			vLock.Unlock()
			continue
		}

		if err := cmd.Start(); err != nil {
			util.LogErrWithLabel(msg.AircraftSnap.Registration, "error starting piper: %v", err)
			vLock.Unlock()
			continue
		}

		// Feed text immediately
		stdinCopy := stdin
		textCopy := msg.Text
		util.GoSafe(func() {
			defer stdinCopy.Close()
			_, err := io.WriteString(stdinCopy, textCopy)
			if err != nil {
				util.LogErrWithLabel(msg.AircraftSnap.Registration, "error writing to piper stdin: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		})

		util.LogDebugWithLabel(msg.AircraftSnap.Registration, "sending message to radio player")

		// Send the running process to the player queue
		radioPlayer <- &PreparedAudio{
			PiperCmd:   cmd,
			PiperOut:   stdout,
			SampleRate: rate,
			NoiseType:  noise,
			Msg:        *msg,
			Voice:      voice,
			VoiceLock:  vLock, // Player will unlock this after audio finishes
		}
	}
}

// RadioPlayer takes prepared Piper processes and pipes them to SoX sequentially
func RadioPlayer(soxPath string) {

	// channel queue processing loop
	for audio := range radioPlayer {

		util.LogWithLabel(audio.Msg.AircraftSnap.Registration, "radio player received audio (channel buffer remaining capacity: %d)", cap(radioPlayer)-len(radioPlayer))

		// --- 1. PRE-CHECK MUTE ---
		RadioController.Lock()
		if RadioController.IsMuted {
			RadioController.Unlock()
			util.LogWithLabel(audio.Msg.AircraftSnap.Registration, "Muted: Skipping queued audio due to COM activity")
			// Cleanup Piper immediately since we aren't using it
			if audio.PiperOut != nil {
				audio.PiperOut.Close()
			}
			if audio.PiperCmd != nil && audio.PiperCmd.Process != nil {
				audio.PiperCmd.Process.Kill()
			}
			if audio.VoiceLock != nil {
				audio.VoiceLock.Unlock()
			}
			continue
		}
		RadioController.Unlock()

		// PROTECT: If voice name is empty, we can't speak
		if audio.Voice == "" {
			util.LogErrWithLabel(audio.Msg.AircraftSnap.Registration, "error: voice name is empty, skipping speech audio playback to prevent Piper error")
			// If there's a lock even without a name (unlikely), release it
			if audio.VoiceLock != nil {
				audio.VoiceLock.Unlock()
			}
			continue
		}

		// Wrap the logic in a closure so defer works per-iteration
		func(a *PreparedAudio) {

			// must unlock voice at end of function regardless of outcome
			if a.VoiceLock != nil {
				defer a.VoiceLock.Unlock()
			}

			util.LogDebugWithLabel(audio.Msg.AircraftSnap.Registration, "radio player received message, processing")

			args := []string{
				"-t", "raw", "-r", strconv.Itoa(audio.SampleRate), "-e", "signed-integer", "-b", "16", "-c", "1", "-",
			}
			if runtime.GOOS == "windows" {
				args = append(args, "-d")
			}
			args = append(args,
				// SoX effects chain
				"bandpass", "1200", "1500", "overdrive", "20",
				"pad", "0.3", "0.4", "synth", audio.NoiseType, "mix", "pad", "0.3", "0.4",
			)

			playCmd := exec.Command(soxPath, args...)
			playCmd.Stdin = audio.PiperOut

			util.LogWithLabel(fmt.Sprintf("%s_%s_%s", audio.Msg.AircraftSnap.Registration, strings.ToUpper(audio.Msg.Role),
				strings.ReplaceAll(audio.Msg.ControllerName, " ", "")),
				"%s (%s)", audio.Msg.Text, audio.Voice)

			// Wait for Piper to actually have data ready ---
			// We use a small buffer to "catch" the first byte.
			firstByte := make([]byte, 1)
			n, _ := a.PiperOut.Read(firstByte)
			if n > 0 {
				// We have data! Combine that first byte with the rest of the stream
				playCmd.Stdin = io.MultiReader(bytes.NewReader(firstByte), a.PiperOut)
			} else {
				playCmd.Stdin = a.PiperOut
			}

			if err := playCmd.Start(); err != nil {
				util.LogErrWithLabel(audio.Msg.AircraftSnap.Registration, "error starting sox: %v", err)
				audio.PiperCmd.Process.Kill()
				return
			}

			// REGISTER FOR INTERRUPT
			RadioController.Lock()
			RadioController.ActiveCmd = playCmd
			RadioController.Unlock()

			// 1. Wait for SoX first.
			// When SoX finishes, it closes Stdin (audio.PiperOut).
			_ = playCmd.Wait()

			// UNREGISTER ---
			RadioController.Lock()
			if RadioController.ActiveCmd == playCmd {
				RadioController.ActiveCmd = nil
			}
			RadioController.Unlock()

			// 2. // Explicitly drop the handle to the pipe
			audio.PiperOut.Close()

			// 3. NOW wait for Piper.
			// Piper will have seen a 'broken pipe' or EOF and will be ready to exit cleanly.
			err := audio.PiperCmd.Wait()
			if err != nil {
				// Log if it's not a standard exit, but 0xc0000409 should be gone
				//if !strings.Contains(err.Error(), "exit status 1") {
				util.LogErrWithLabel(audio.Msg.AircraftSnap.Registration, "error on Piper exit for %s: %v", audio.Voice, err)
				//}
			}

			util.LogDebugWithLabel(audio.Msg.AircraftSnap.Registration, "radio player finished")
		}(audio)
	}
}

func noiseType(role string, flightPhase int) string {
	if role == "PILOT" {
		if IsAirborne(flightPhase, true) {
			return "pinknoise"
		}
	}
	return "brownnoise"
}

// translateNumerics converts numeric digits in a string to their word equivalents
func translateNumerics(msg string) string {
	var result strings.Builder
	for _, ch := range msg {
		if word, exists := numericMap[ch]; exists {
			result.WriteString(" ")
			result.WriteString(word)
			result.WriteString(" ")
		} else {
			result.WriteRune(ch)
		}
	}
	return strings.ReplaceAll(result.String(), "  ", " ")
}

func translateRunway(runway string) string {
	runway = strings.Replace(runway, "L", "left", 1)
	runway = strings.Replace(runway, "R", "right", 1)
	return runway
}

func formatRunwayHold(ac *Aircraft) string {
	if ac.Flight.DepartureAccess != nil {
		return fmt.Sprintf("hold at %s", phoneticiseAll(ac.Flight.DepartureAccess.Name))
	}
	return "hold short"
}

func formatRunwayExit(ac *Aircraft) string {
	if ac.Flight.ArrivalAccess != nil {
		highSpeed := ""
		if ac.Flight.ArrivalAccess.IsHighSpeed {
			highSpeed = "high speed exit"
		}
		// randonly choose one of prefix "exit at" or "vacate runway at"
		prefix := "exit at"
		if rand.Intn(2) == 0 {
			prefix = "vacate runway at"
		}
		return fmt.Sprintf("%s %s %s", prefix, highSpeed, phoneticiseAll(ac.Flight.ArrivalAccess.Name))
	}
	return "exit when able"
}

func formatSID(ac *Aircraft, includeClimbAltitude bool, transLevel int) string {
	if ac.Flight.AssignedSID != nil {
		climbAlt := ""
		if includeClimbAltitude && ac.Flight.AssignedSID.Entry.ConstraintAlt > 0 {
			climbAlt = fmt.Sprintf(" and climb to %s",
				formatAltitude(float64(ac.Flight.AssignedSID.Entry.ConstraintAlt), transLevel, ac.Flight.Phase))
		}
		return fmt.Sprintf("%s departure %s", phoneticiseAlphaLast(ac.Flight.AssignedSID.Name), climbAlt)
	}
	return "assigned departure"
}

func formatSTAR(ac *Aircraft, includeDescentAltitude bool, transLevel int) string {
	if ac.Flight.AssignedSTAR != nil {
		descendAlt := ""
		if includeDescentAltitude && ac.Flight.AssignedSTAR.Entry.ConstraintAlt > 0 {
			descendAlt = fmt.Sprintf(" and descend to %s",
				formatAltitude(float64(ac.Flight.AssignedSTAR.Entry.ConstraintAlt), transLevel, ac.Flight.Phase))
		}
		return fmt.Sprintf("%s arrival %s", phoneticiseAlphaLast(ac.Flight.AssignedSTAR.Name), descendAlt)
	}
	return "assigned arrival"
}

func collateTaxipath(ac *Aircraft) string {
	path := ""
	if ac.Flight.Phase.Class == flightclass.Arriving {
		if ac.Flight.ArrivalAccess != nil {
			path = phoneticiseAlphaFirst(ac.Flight.ArrivalAccess.TaxiwayName, false)
		}
		if ac.Flight.AssignedParkingSpot != nil {
			path2 := phoneticiseAlphaFirst(ac.Flight.AssignedParkingSpot.TaxiwayName, false)
			if path == path2 {
				path = ""
			}
			if path != "" {
				path = path + ","
			}
			path = path + path2
		}
	} else {
		if ac.Flight.AssignedParkingSpot != nil {
			path = phoneticiseAlphaFirst(ac.Flight.AssignedParkingSpot.TaxiwayName, false)
		}
		if ac.Flight.DepartureAccess != nil {
			path2 := phoneticiseAlphaFirst(ac.Flight.DepartureAccess.TaxiwayName, false)
			if path == path2 {
				path = ""
			}
			if path != "" {
				path = path + ","
			}
			path = path + path2
		}
	}
	if path == "" {
		return "taxiway"
	}
	return strings.TrimSpace(path)
}

func formatBaro(pascals float64, isNorthAmerica bool) string {

	digits := ""

	// Determine the regional "Keyword"
	prefix := "QNH"
	if isNorthAmerica {
		prefix = "altimeter"
		inHg := pascals * 0.0002953                                     // Convert Pascals to inches of mercury
		digits = strings.ReplaceAll(fmt.Sprintf("%.2f", inHg), ".", "") // "2992"
	} else {
		hpa := int(pascals / 100)       // Convert pascals to hPa
		digits = fmt.Sprintf("%d", hpa) // "1013"
	}

	// Return the full verbal string to replace {BARO}
	return fmt.Sprintf("%s %s", prefix, digits)
}

func formatAltitude(rawAlt float64, transitionLevel int, phase flightphase.Phase) string {

	scaledAlt, flightLevelScale := scaleAltitude(rawAlt, transitionLevel, phase)

	if flightLevelScale {
		// Returns "flight level 330"
		return fmt.Sprintf("flight level %d", scaledAlt)
	}

	// Feet Logic (Below Transition Level)
	// If it's a clean thousand (e.g., 5000)
	if scaledAlt%1000 == 0 {
		return fmt.Sprintf("%d thousand", scaledAlt/1000)
	}

	// Handle split altitudes like 2400 (common in approach/missed approach)
	thousands := scaledAlt / 1000
	hundreds := (scaledAlt % 1000) / 100

	// Returns "2 thousand 4 hundred"
	return fmt.Sprintf("%d thousand %d hundred", thousands, hundreds)
}

func (s *Service) determineAltClearance(ac *Aircraft, ap *Airport, rwy *Runway) int {

	var clearance int

	if ac.Flight.Phase.Current >= flightphase.Braking.Index() {
		clearance = int(ac.Flight.TargetAltitude)
	} else {
		switch ac.Flight.Phase.Current {
		case flightphase.Parked.Index(), flightphase.Startup.Index(), flightphase.TaxiOut.Index(),
			flightphase.Takeoff.Index(), flightphase.Climbout.Index():
			if ac.Flight.AssignedSID != nil {
				clearance = ac.Flight.AssignedSID.Entry.ConstraintAlt
			} else {
				clearance = int(GetMinSafeAltitude(float64(constants.DefaultDepartureExitCruiseEntryAltFt), ap))
			}
		case flightphase.Departure.Index():
			if ac.Flight.AssignedSID != nil {
				clearance = ac.Flight.AssignedSID.Exit.ConstraintAlt
			} else {
				clearance = ac.Flight.CruiseAlt
			}
		case flightphase.Cruise.Index():
			clearance = ac.Flight.CruiseAlt
			// if past TOD, set to assigned STAR entry ALT or 10,000
			if ac.Flight.ClearedTOD {
				clearance = 0
				if ac.Flight.AssignedSTAR != nil {
					clearance = ac.Flight.AssignedSTAR.Entry.ConstraintAlt
				}
				// a STAR fix may have no constraint - use the traffic engine's descent target if it has one
				if clearance == 0 {
					clearance = int(ac.Flight.TargetAltitude)
				}
				if clearance == 0 {
					clearance = int(GetMinSafeAltitude(float64(constants.DefaultDepartureExitCruiseEntryAltFt), ap))
				}
			}
		case flightphase.Arrival.Index():
			if ac.Flight.AssignedSTAR != nil {
				clearance = ac.Flight.AssignedSTAR.Exit.ConstraintAlt
			}
			if clearance == 0 {
				clearance = int(GetElevationAdjustedAltitude(constants.DefaultArrivalExitApproachEntryAltFt, ap, rwy, 500))
			}
		case flightphase.Holding.Index():
			holding := ac.Flight.Holding
			if holding != nil {
				holdfix := s.GetHoldByIdent(holding.AssignedHoldIdent)
				if holdfix != nil {
					clearance = holdfix.MinAlt
					if clearance == 0 {
						clearance = holdfix.MaxAlt
					}
				}
			}
			if clearance == 0 {
				clearance = int(GetElevationAdjustedAltitude(constants.DefaultHoldingAltFt, ap, rwy, 100))
			}

		case flightphase.GoAround.Index():
			if rwy.MAalt > 0 {
				clearance = rwy.MAalt
			} else {
				clearance = int(GetElevationAdjustedAltitude(constants.DefaultMissedApproachAltFt, ap, rwy, 100))
			}

		case flightphase.Approach.Index():
			if rwy.FAFalt > 0 {
				clearance = rwy.FAFalt
			} else {
				clearance = int(GetElevationAdjustedAltitude(constants.DefaultApproachExitFinalEntryAltFt, ap, rwy, 100))
			}
		case flightphase.Final.Index(), flightphase.Braking.Index(), flightphase.TaxiIn.Index(), flightphase.Shutdown.Index():
			clearance = int(GetElevationAdjustedAltitude(0, ap, rwy, 100))
		}
	}

	// fallback
	if clearance == 0 {
		if ac.Flight.Phase.Class == flightclass.Departing {
			clearance = ac.Flight.CruiseAlt
		} else {
			clearance = int(GetElevationAdjustedAltitude(0, ap, rwy, 100))
		}
	}

	util.LogDebugWithLabel(ac.Registration, "controller says altitude clearance is %d", clearance)

	return clearance
}

// generateAltClearance builds an altitude clearance phrase
// one of "descend to", "maintain", "climb to" or ""
func generateAltClearance(rawAlt float64, transitionLevel, clearance int, phase flightphase.Phase) string {

	instruction := ""
	term := ""

	if clearance == 0 {
		return term
	}

	scaledClearedAlt, clearedScaleIsFlightLevel := scaleAltitude(float64(clearance), transitionLevel, phase)
	scaledAlt, scaleIsFlightLevel := scaleAltitude(rawAlt, transitionLevel, phase)

	if scaleIsFlightLevel != clearedScaleIsFlightLevel {
		// scales are different
		if scaleIsFlightLevel {
			// current altitude is a flight level and cleared to an altitude, so we must descend
			instruction = "descend to"
		} else {
			instruction = "climb to"
		}
	} else {
		// scales are the same so we can directly compare values
		if scaledAlt >= scaledClearedAlt {
			if scaledAlt == scaledClearedAlt {
				instruction = "maintain"
			} else {
				instruction = "descend to"
			}
		} else {
			instruction = "climb to"
		}
	}

	term = fmt.Sprintf("%s %s", instruction, formatAltitude(float64(clearance), transitionLevel, phase))

	return term
}

// scaleAltitude rounds the altitude and scales to either feet or flight level. The returned bool value
// is true when the scale is flight levels and false when the returned value is an altitude in feet
func scaleAltitude(rawAlt float64, transitionLevel int, phase flightphase.Phase) (int, bool) {

	var roundedAlt int
	alt := int(rawAlt)

	// Contextual Rounding Logic
	switch phase.Current {
	case flightphase.Final.Index(), flightphase.Approach.Index():
		// Nearest 100ft for precision during landing (e.g., 2,412 -> 2,400)
		roundedAlt = ((alt + 50) / 100) * 100
	default:
		// Standard IFR rounding to nearest 1,000ft (e.g., 33,240 -> 33,000)
		roundedAlt = ((alt + 500) / 1000) * 1000
	}

	// Flight Level Logic (At or above Transition Altitude)
	if roundedAlt >= (transitionLevel*100) || roundedAlt >= 18000 {
		fl := roundedAlt / 100

		// Ensure cruise flight levels are multiples of 10 (e.g., 330)
		if phase.Current == flightphase.Cruise.Index() {
			fl = (fl / 10) * 10
		}

		// Returns "flight level 330"
		return fl, true
	}

	return roundedAlt, false
}

// formatParking applies logic to convert parking designations into more natural speech phrases
func formatParking(parking string, isNorthAmerica bool) string {
	parking = strings.ToUpper(strings.TrimSpace(parking))
	if parking == "" {
		return "parking"
	}

	// 1. Detect Area-based parking (Ramp/Apron)
	if strings.Contains(parking, "RAMP") || strings.Contains(parking, "APRON") {
		// If X-Plane gives "NORTH RAMP 1", we want to ensure the words stay
		// but the digits are ready for translation to words
		return phoneticiseSingleAlphas(parking)
	}

	// 2. Default to Gate/Stand logic
	prefix := "stand"
	if isNorthAmerica {
		prefix = "gate"
	}

	// 1. Check if it starts with a number (e.g., "201R")
	if unicode.IsDigit(rune(parking[0])) {
		// Separate digits and the alpha suffix
		digits := ""
		suffix := ""

		for i, char := range parking {
			if unicode.IsDigit(char) {
				digits += string(char)
			} else {
				// Once we hit a non-digit, the rest is the suffix
				suffix = parking[i:]
				break
			}
		}

		// 2. Handle the Suffix (Single Alpha)
		if len(suffix) == 1 {
			if phonetic, exists := phoneticMap[suffix]; exists {
				return fmt.Sprintf("%s %s %s", prefix, digits, phonetic)
			} else {
				return fmt.Sprintf("%s %s %s", prefix, digits, suffix)
			}
		}

		return fmt.Sprintf("%s %s", prefix, digits)
	}

	// 3. Handle Alpha-First followed by digits(e.g., "B12" -> "Gate Bravo 12")
	// Most common in US/Europe terminals
	// Use regex to verify the pattern is indeed an alpha followed by digits
	parking = phoneticiseAlphaFirst(parking, true)

	return parking
}

// phoneticiseAlphaFirst will phoneticise the first character if the string starts with a single alpha.
// Set followedByDigits to true if the string must be followed by digits (e.g., "B12" -> "Bravo 12")
func phoneticiseAlphaFirst(input string, followedByDigits bool) string {
	var match bool
	if followedByDigits {
		match, _ = regexp.MatchString(`^[A-Za-z]\d+`, input)
	} else {
		match, _ = regexp.MatchString(`^[A-Za-z]`, input)
	}
	if match {
		firstChar := string(input[0])
		if phonetic, exists := phoneticMap[firstChar]; exists {
			remaining := input[1:]
			return strings.TrimSpace(fmt.Sprintf("%s %s", phonetic, remaining))
		}
	}
	return input
}

// phoneticiseAlphaLast will phoneticise the last character if the string ends with a single alpha.
func phoneticiseAlphaLast(input string) string {
	if len(input) > 1 {
		lastChar := string(input[len(input)-1])
		if phonetic, exists := phoneticMap[lastChar]; exists {
			remaining := input[:len(input)-1]
			return strings.TrimSpace(fmt.Sprintf("%s %s", remaining, phonetic))
		}
	}
	return input
}

func phoneticiseAll(input string) string {
	phontercisedPhrase := ""
	for _, char := range input {
		if phonetic, exists := phoneticMap[string(char)]; exists {
			phontercisedPhrase += phonetic + " "
		}
	}
	return strings.TrimSpace(phontercisedPhrase)
}

// phoneticiseSingleAlphas will replace single alphas in a phrase to their phonetic equivalents
func phoneticiseSingleAlphas(input string) string {
	words := strings.Fields(input)
	for i, word := range words {
		// Check if the word is a single letter to phoneticise it (e.g., "Ramp A")
		if len(word) == 1 && unicode.IsLetter(rune(word[0])) {
			words[i] = phoneticMap[word]
		}
	}
	return strings.ToLower(strings.Join(words, " "))
}

func formatAirportName(icao string, airportNameLookup map[string]*Airport) string {

	apc, exists := airportNameLookup[icao]
	if !exists {
		return toPhonetics(icao)
	}

	replacer := strings.NewReplacer(
		" Intl", "",
		" Arpt", "",
		" Airport", "",
		" Regional", "",
		" Municipal", "",
	)
	return strings.TrimSpace(replacer.Replace(apc.Name))

}

func toPhonetics(s string) string {
	var result strings.Builder
	for _, ch := range s {
		if unicode.IsLetter(ch) {
			result.WriteString(phoneticMap[string(ch)])
			result.WriteString(" ")
		}
	}
	return strings.TrimSpace(result.String())
}

// A persistent TOD clearance must not mask a distinct sector handoff event.
func cruisePhraseKey(phraseKey string, phase flightphase.FlightPhase, ac *Aircraft) string {
	if phase == flightphase.Cruise && ac.Flight.ClearedTOD {
		phraseKey = "cruise_tod"
	}
	switch ac.Flight.Comms.CruiseHandoff {
	case HandoffEnterSector:
		return "cruise_sector_entry"
	case HandoffExitSector:
		return "cruise_sector_exit"
	default:
		return phraseKey
	}
}

// generateHandoffPhrase creates a controller handoff phrase and automatically includes valediction (based on configured factor)
func (s *Service) generateHandoffPhrase(ac *Aircraft) string {

	fp := ac.Flight.Phase.Current
	if ac.Flight.Phase.End {
		fp = ac.Flight.Phase.Previous
	}

	var nextRole int
	nextController := ac.Flight.Comms.NextController

	if nextController == nil {
		// Identify the 'Next Role' based on the phase
		var exists bool
		nextRole, exists = handoffMap[flightphase.FlightPhase(fp)]
		if !exists {
			return ""
		}

		// Locate the "Next" controller
		searchICAO := getAirportICAObyPhaseClass(ac)
		pos := ac.Flight.Position
		label := fmt.Sprintf("%s_HANDOFF", ac.Registration)
		nextController = s.locateController(label,
			0, nextRole, pos.Lat, pos.Long, pos.Altitude, searchICAO)

		if nextController == nil {
			util.LogWithLabel(label, "no controller found for handoff: role=%s (%d), searchICAO=%s",
				roleNameMap[nextRole], nextRole, searchICAO)
			return ""
		} else {
			util.LogWithLabel(label, "controller found: %s %s Role ID: %s (%d)",
				nextController.Name, nextController.ICAO, roleNameMap[nextController.RoleID], nextController.RoleID)
		}
	} else {
		nextRole = nextController.RoleID
	}

	// select controller's first listed frequency
	if len(nextController.Freqs) == 0 {
		util.LogWarnWithLabel(ac.Registration, "no frequencies for next controller %s (%s)", nextController.Name, nextController.ICAO)
		return ""
	}
	freqStr := formatFrequency(nextController.Freqs[0])

	// if next role is approach or cruise, include the facility name
	facilityName := ""
	if fp == flightphase.Approach.Index() || fp == flightphase.Cruise.Index() {
		facilityName = nextController.Name
	}

	return fmt.Sprintf(" [contact] %s %s on %s %s", facilityName, roleNameMap[nextRole], freqStr, s.generateValediction(s.Config.ATC.Voices.HandoffValedictionFactor))

}

func formatFrequency(freq int) string {
	freqStr := fmt.Sprintf("%v", float64(freq)/1000.0)
	if !strings.Contains(freqStr, ".") {
		freqStr = fmt.Sprintf("%s.0", freqStr)
	}
	freqStr = strings.ReplaceAll(freqStr, ".", " decimal ")
	return freqStr
}

func conflictClockPosition(threatRelativeBearing float64) string {
	clockNames := []string{"twelve", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten", "eleven"}
	angle := math.Mod(threatRelativeBearing+15.0, 360.0)
	if angle < 0 {
		angle += 360.0
	}
	index := int(math.Floor(angle / 30.0))
	if index >= len(clockNames) {
		index = 0
	}
	return fmt.Sprintf("%s o'clock", clockNames[index])
}

func (s *Service) generateValediction(factor int) string {

	valediction := ""
	if rand.Intn(factor) == 0 {
		currTime, err := s.DataProvider.GetSimTime()
		if err != nil {
			logger.Log.Errorf("could not get local time: %s", err.Error())
		} else {
			localTime := currTime.LocalTimeSecs
			currHour := localTime / 3600
			if currHour < 18 {
				valediction = "good day"
			} else {
				if currHour < 23 {
					valediction = "good evening"
				} else {
					valediction = "good night"
				}
			}
		}
	}

	return fmt.Sprintf("[%s]", valediction)
}

func (s *Service) formatWind() string {

	const mpsToKnots = 1.94384
	speedKt := s.Weather.Wind.Speed * mpsToKnots

	// 2. Convert to Magnetic and Round to nearest 10
	magDir := s.Weather.Wind.Direction - float64(s.Weather.MagVar)
	if magDir <= 0 {
		magDir += 360
	}
	if magDir > 360 {
		magDir -= 360
	}

	roundedDir := int((magDir+5)/10) * 10
	if roundedDir == 0 {
		roundedDir = 360
	}

	// 3. Base Wind Phrasing
	var windPhrase string
	if speedKt < 4 {
		windPhrase = "calm"
	} else {
		windPhrase = fmt.Sprintf("%03d at %d knots", roundedDir, int(speedKt))
		gustKt := 0.0
		if s.Weather.Turbulence > 0.2 {
			// Simple heuristic: Turbulence adds a gust factor
			// A turb of 0.5 adds roughly 10-15 knots of gust
			gustKt = speedKt + (s.Weather.Turbulence * 25.0)
		}
		if gustKt > speedKt+9 {
			windPhrase += fmt.Sprintf(" gusting %d", int(gustKt))
		}
	}

	return windPhrase
}

func (s *Service) formatWindShear() string {

	var phrase string
	const mpsToKnots = 1.94384

	// Wind Shear (Converted from m/s to knots)
	shearKt := s.Weather.Wind.Shear * mpsToKnots

	if shearKt >= 15 {
		// Round to nearest 5
		shearRound := int((shearKt+2)/5) * 5
		phrase = fmt.Sprintf("[caution] wind shear [alert, loss or gain of] %d knots", shearRound)
	}

	return phrase
}

func (s *Service) formatTurbulence(role string) string {

	phrase := ""
	turbClass := ""

	// Turbulence Magnitude
	if s.Weather.Turbulence >= 0.7 {
		turbClass = "severe"
	} else if s.Weather.Turbulence >= 0.4 {
		turbClass = "moderate"
	}

	if turbClass != "" {
		if role == "PILOT" {
			phrase = fmt.Sprintf("experiencing %s turbulence", turbClass)
		} else {
			phrase = fmt.Sprintf("%s turbulence [reported]", turbClass)
		}
	}

	return phrase
}
