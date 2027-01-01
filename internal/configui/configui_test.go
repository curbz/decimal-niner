package configui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestConfigAPIReadAndPreserveUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := []byte("d9:\n  traffic_engine: vat\n  future_setting: true # keep me\nxplane_api:\n  web_api_http_url: http://127.0.0.1:8086/api/v2\n")
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(path, dir)
	get := httptest.NewRecorder()
	s.Handler().ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if get.Code != http.StatusOK {
		t.Fatalf("GET status = %d: %s", get.Code, get.Body.String())
	}

	payload := map[string]any{"config": map[string]any{
		"d9":         map[string]any{"traffic_engine": "d9traffic", "future_setting": true},
		"xplane_api": map[string]any{"web_api_http_url": "http://127.0.0.1:8086/api/v2"},
	}}
	body, _ := json.Marshal(payload)
	put := httptest.NewRecorder()
	s.Handler().ServeHTTP(put, httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewReader(body)))
	if put.Code != http.StatusOK {
		t.Fatalf("PUT status = %d: %s", put.Code, put.Body.String())
	}

	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "future_setting: true") || !strings.Contains(string(saved), "traffic_engine: d9traffic") {
		t.Fatalf("saved config lost values:\n%s", saved)
	}
}

func TestConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		config  map[string]any
		wantErr bool
	}{
		{name: "valid engine", config: map[string]any{"d9": map[string]any{"traffic_engine": "vat"}}},
		{name: "invalid engine", config: map[string]any{"d9": map[string]any{"traffic_engine": "unknown"}}, wantErr: true},
		{name: "invalid refresh", config: map[string]any{"vat": map[string]any{"refresh_interval_seconds": float64(-1)}}, wantErr: true},
		{name: "valid com transmit", config: map[string]any{"com_transmit_datarefs": map[string]any{
			"com1": map[string]any{"dataref": "plugin/vendor/com1_tx", "transmitting_value": float64(2)},
			"com2": map[string]any{"dataref": "", "transmitting_value": float64(1)},
		}}},
		{name: "com transmit fractional value", config: map[string]any{"com_transmit_datarefs": map[string]any{
			"com1": map[string]any{"transmitting_value": 1.5},
		}}, wantErr: true},
		{name: "com transmit string value", config: map[string]any{"com_transmit_datarefs": map[string]any{
			"com2": map[string]any{"transmitting_value": "1"},
		}}, wantErr: true},
		{name: "com transmit dataref with whitespace", config: map[string]any{"com_transmit_datarefs": map[string]any{
			"com1": map[string]any{"dataref": "bad name"},
		}}, wantErr: true},
		{name: "com transmit dataref not a string", config: map[string]any{"com_transmit_datarefs": map[string]any{
			"com1": map[string]any{"dataref": float64(5)},
		}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateConfig(tt.config)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateConfig() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestApplyXPlaneInstallPath(t *testing.T) {
	var root yaml.Node
	input := []byte("d9:\n  xplane_install_path: E:\\X-Plane 12\natc:\n  atc_data_file: E:\\X-Plane 12\\Resources\\default scenery\\1200 atc data\\Earth nav data\\atc.dat\n  atc_fixes_file: C:\\manual\\earth_fix.dat\n")
	if err := yaml.Unmarshal(input, &root); err != nil {
		t.Fatal(err)
	}
	submitted := map[string]any{
		"d9": map[string]any{"xplane_install_path": `F:\X-Plane 12`},
		"atc": map[string]any{
			"atc_data_file":  `E:\X-Plane 12\Resources\default scenery\1200 atc data\Earth nav data\atc.dat`,
			"atc_fixes_file": `C:\manual\earth_fix.dat`,
		},
	}
	applyXPlaneInstallPath(root.Content[0], submitted)

	atc := submitted["atc"].(map[string]any)
	if atc["atc_data_file"] != `F:\X-Plane 12\Resources\default scenery\1200 atc data\Earth nav data\atc.dat` {
		t.Fatalf("atc_data_file = %v", atc["atc_data_file"])
	}
	if atc["atc_fixes_file"] != `C:\manual\earth_fix.dat` {
		t.Fatalf("manual override changed: %v", atc["atc_fixes_file"])
	}
}

func TestConfigAPIUpdateMultipleSpeakers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := []byte("d9:\n  traffic_engine: vat\natc:\n  voices:\n    piper:\n      voice_directory: /voices\n      speakers: []\n")
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(path, dir)
	putSpeakers := func(speakers []map[string]any) string {
		t.Helper()
		payload := map[string]any{"config": map[string]any{
			"d9": map[string]any{"traffic_engine": "vat"},
			"atc": map[string]any{
				"voices": map[string]any{
					"piper": map[string]any{
						"voice_directory": "/voices",
						"speakers":        speakers,
					},
				},
			},
		}}
		body, _ := json.Marshal(payload)
		put := httptest.NewRecorder()
		s.Handler().ServeHTTP(put, httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewReader(body)))
		if put.Code != http.StatusOK {
			t.Fatalf("PUT status = %d: %s", put.Code, put.Body.String())
		}
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(saved)
	}

	// Add two speaker files
	saved := putSpeakers([]map[string]any{
		{"voice_file": "en_GB-vctk-medium.onnx", "ids": []int{3, 7}},
		{"voice_file": "en_US-libritts_r-medium.onnx", "ids": []int{0, 5}},
	})
	if !strings.Contains(saved, "en_GB-vctk-medium.onnx") || !strings.Contains(saved, "en_US-libritts_r-medium.onnx") {
		t.Fatalf("expected both speaker files to be saved:\n%s", saved)
	}

	// Remove the first speaker file
	saved = putSpeakers([]map[string]any{
		{"voice_file": "en_US-libritts_r-medium.onnx", "ids": []int{0, 5}},
	})
	if strings.Contains(saved, "en_GB-vctk-medium.onnx") || !strings.Contains(saved, "en_US-libritts_r-medium.onnx") {
		t.Fatalf("expected only second speaker file to remain:\n%s", saved)
	}

	// Remove all speaker files
	saved = putSpeakers([]map[string]any{})
	if !strings.Contains(saved, "speakers: []") {
		t.Fatalf("expected empty speakers sequence:\n%s", saved)
	}
}

func TestMaxMonitoredAircraftConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	s := New(path, t.TempDir())

	read := func() float64 {
		t.Helper()
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Config struct {
				D9Traffic struct {
					Maximum float64 `json:"max_monitored_aircraft"`
				} `json:"d9traffic"`
			} `json:"config"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Config.D9Traffic.Maximum
	}
	if got := read(); got != 80 {
		t.Fatalf("default = %v, want 80", got)
	}

	for _, tc := range []struct {
		value  any
		status int
	}{
		{42, http.StatusOK},
		{0, http.StatusBadRequest},
		{-1, http.StatusBadRequest},
		{1.5, http.StatusBadRequest},
		{"80", http.StatusBadRequest},
		{nil, http.StatusBadRequest},
	} {
		body, err := json.Marshal(map[string]any{
			"config": map[string]any{"d9traffic": map[string]any{"max_monitored_aircraft": tc.value}},
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewReader(body)))
		if rec.Code != tc.status {
			t.Fatalf("PUT %v: got %d, want %d", tc.value, rec.Code, tc.status)
		}
	}
	if got := read(); got != 42 {
		t.Fatalf("saved maximum = %v, want 42", got)
	}
}
