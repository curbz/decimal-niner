package pcl

import (
	"fmt"
	"testing"
)

func TestPCL(t *testing.T) {
	// Mock Application State
	altitude := 4000.0
	approach := "ILS"
	speed := 260.0

	// Dynamic Context with Providers using new $ and @ prefixes
	ctx := PCLContext{
		// Raw Data Providers ($)
		"$ALTITUDE":      func(args ...string) interface{} { return altitude },
		"$APPROACH_TYPE": func(args ...string) interface{} { return approach },
		"$SPEED":         func(args ...string) interface{} { return speed },
		"$CALLSIGN":      func(args ...string) interface{} { return "Speedbird 123" },

		// Formatting Macros (@)
		"@ALTITUDE": func(args ...string) interface{} {
			if altitude >= 18000 {
				return fmt.Sprintf("Flight Level %0.0f", altitude/100)
			}
			return fmt.Sprintf("%0.0f feet", altitude)
		},
		"@VALEDICTION": func(args ...string) interface{} {
			// Tests parameter extraction: {@VALEDICTION(5)}
			if len(args) > 0 && args[0] == "5" {
				return "Good day"
			}
			return "Goodbye"
		},
	}

	tests := []struct {
		name     string
		phrase   string
		expected string
	}{
		{
			"Simple Variable Replacement",
			"Contact tower, $CALLSIGN",
			"Contact tower, Speedbird 123",
		},
		{
			"Braced Variable Replacement",
			"You are at {$ALTITUDE} units",
			"You are at 4000 units",
		},
		{
			"Formatted Macro",
			"Climb and maintain @ALTITUDE",
			"Climb and maintain 4000 feet",
		},
		{
			"Parameterized Macro",
			"Contact center on 133.7, {@VALEDICTION(5)}",
			"Contact center on 133.7, Good day",
		},
		{
			"SAY Shortcut with Backticks",
			"The computer says {SAY `don't descend yet`}",
			"The computer says don't descend yet",
		},
		{
			"Complex WHEN with Contractions",
			"{WHEN $SPEED GT 250 SAY `don't exceed 250 knots` OTHERWISE SAY `it's pilot's discretion`}",
			"don't exceed 250 knots",
		},
		{
			"Boolean AND Logic",
			"{WHEN $ALTITUDE LT 10000 AND $SPEED GT 250 SAY `reduce speed`} $CALLSIGN",
			"reduce speed Speedbird 123",
		},
		{
			"Nested Logic",
			"maintain course, {WHEN $ALTITUDE GT 5000 SAY `descend to` OTHERWISE {WHEN $ALTITUDE GT 3000 SAY `maintain` OTHERWISE SAY `climb to` text}} $ALTITUDE",
			"maintain course, maintain 4000",
		},
		{
			"Nested Logic and variable inside SAY",
			"maintain course, {WHEN $ALTITUDE GT 5000 SAY `descend to` OTHERWISE {WHEN $ALTITUDE EQ 35000 SAY `maintain current altitude` OTHERWISE SAY `climb to $ALTITUDE`}}",
			"maintain course, climb to 4000",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Reset vars for specific tests
			if tc.name == "Nested Logic" {
				altitude = 4000.0
			}

			res, err := ProcessPhrase(tc.phrase, ctx)
			if err != nil {
				t.Errorf("Unexpected error: %v", err)
			}

			if res != tc.expected {
				t.Errorf("Result mismatch.\nGot:  %q\nWant: %q", res, tc.expected)
			}
		})
	}
}

func TestPCL_Comparators(t *testing.T) {
	tests := []struct {
		name     string
		left     interface{}
		op       string
		right    interface{}
		expected bool
	}{
		// --- EQUAL (EQ) ---
		{"EQ Numeric True", 250.0, "EQ", "250", true},
		{"EQ Numeric False", 250.0, "EQ", 240.0, false},
		{"EQ String True", "EGLL", "EQ", "EGLL", true},
		{"EQ String False", "EGLL", "EQ", "EGKK", false},

		// --- NOT EQUAL (NE) ---
		{"NE Numeric True", 5000, "NE", 3000, true},
		{"NE Numeric False", 120.5, "NE", "120.5", false},
		{"NE String True", "VOR", "NE", "ILS", true},
		{"NE String False", "GND", "NE", "GND", false},

		// --- LESS THAN (LT) ---
		{"LT Numeric True", 4000, "LT", 5000, true},
		{"LT Numeric Boundary", 4000, "LT", 4000, false},
		{"LT Numeric False", 6000, "LT", 5000, false},
		{"LT String Fallback", "B", "LT", "A", false}, // Lexicographical string comparison fallback

		// --- LESS THAN OR EQUAL (LE) ---
		{"LE Numeric True", 3000, "LE", 4000, true},
		{"LE Numeric Boundary", 4000, "LE", 4000, true},
		{"LE Numeric False", 5000, "LE", 4000, false},

		// --- GREATER THAN (GT) ---
		{"GT Numeric True", 260, "GT", 250, true},
		{"GT Numeric Boundary", 250, "GT", 250, false},
		{"GT Numeric False", 240, "GT", 250, false},

		// --- GREATER THAN OR EQUAL (GE) ---
		{"GE Numeric True", 12000, "GE", 10000, true},
		{"GE Numeric Boundary", 10000, "GE", 10000, true},
		{"GE Numeric False", 9000, "GE", 10000, false},

		// --- MIXED TYPE / STRING FALLBACK EDGE CASES ---
		{"Mixed Numeric and Word EQ", 250, "EQ", "heading", false},
		{"Mixed Numeric and Word NE", 250, "NE", "heading", true},
		{"Boolean True String Match", true, "EQ", "true", true},
		{"Boolean False String Match", false, "EQ", "false", true},
		{"Invalid Operator Fallback to String Match", "hello", "UNKNOWN_OP", "hello", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := evaluateComparison(tt.left, tt.op, tt.right)
			if result != tt.expected {
				t.Errorf("evaluateComparison(%v, %q, %v) = %v; want %v",
					tt.left, tt.op, tt.right, result, tt.expected)
			}
		})
	}
}

func TestParseFactor(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    float64
		wantErr bool
	}{
		{"empty defaults to 1.0", "", 1.0, false},
		{"zero int", "0", 0.0, false},
		{"zero float", "0.0", 0.0, false},
		{"half", "0.5", 0.5, false},
		{"ninety percent", "0.9", 0.9, false},
		{"one int", "1", 1.0, false},
		{"one float", "1.0", 1.0, false},
		{"above one", "1.5", 0, true},
		{"negative", "-0.1", 0, true},
		{"non numeric", "abc", 0, true},
		{"nan", "NaN", 0, true},
		{"inf", "Inf", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseFactor(tt.raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseFactor(%q) error = %v, wantErr %v", tt.raw, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Fatalf("ParseFactor(%q) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestPCL_FactorSuffix(t *testing.T) {
	origRand := randFloat64
	t.Cleanup(func() { randFloat64 = origRand })

	providerCalls := 0
	ctx := PCLContext{
		"$CALLSIGN": func(args ...string) interface{} { return "speedbird123" },
		"$ALTITUDE": func(args ...string) interface{} { return 5000 },
		"@ALTITUDE": func(args ...string) interface{} {
			providerCalls++
			return "5 thousand"
		},
		"@SID": func(args ...string) interface{} {
			providerCalls++
			if len(args) > 0 && args[0] == "false" {
				return "BNN1A"
			}
			return "BNN1A climb to 6 thousand"
		},
		"@VALEDICTION": func(args ...string) interface{} {
			providerCalls++
			return "[good day]"
		},
	}

	tests := []struct {
		name      string
		phrase    string
		roll      float64
		want      string
		wantCalls int
	}{
		{
			name:      "omitted suffix defaults to 1.0",
			phrase:    "passing {@ALTITUDE}",
			roll:      0.9999,
			want:      "passing 5 thousand",
			wantCalls: 1,
		},
		{
			name:      "explicit 1.0 always emits",
			phrase:    "passing {@ALTITUDE:1.0}",
			roll:      0.9999,
			want:      "passing 5 thousand",
			wantCalls: 1,
		},
		{
			name:      "explicit 0.0 never emits or invokes provider",
			phrase:    "Roger. {@VALEDICTION:0.0}",
			roll:      0.0,
			want:      "Roger.",
			wantCalls: 0,
		},
		{
			name:      "0.9 emits when roll below threshold",
			phrase:    "Roger. {@VALEDICTION:0.9}",
			roll:      0.89,
			want:      "Roger. [good day]",
			wantCalls: 1,
		},
		{
			name:      "0.9 suppresses when roll at threshold",
			phrase:    "Roger. {@VALEDICTION:0.9}",
			roll:      0.9,
			want:      "Roger.",
			wantCalls: 0,
		},
		{
			name:      "unbraced macro with factor emits",
			phrase:    "passing @ALTITUDE:0.5 now",
			roll:      0.2,
			want:      "passing 5 thousand now",
			wantCalls: 1,
		},
		{
			name:      "unbraced macro with factor suppresses",
			phrase:    "passing @ALTITUDE:0.5 now",
			roll:      0.5,
			want:      "passing now",
			wantCalls: 0,
		},
		{
			name:      "parameterized macro with factor emits",
			phrase:    "via {@SID(false):0.5}",
			roll:      0.49,
			want:      "via BNN1A",
			wantCalls: 1,
		},
		{
			name:      "parameterized macro with factor suppresses",
			phrase:    "via {@SID(false):0.5}",
			roll:      0.5,
			want:      "via",
			wantCalls: 0,
		},
		{
			name:      "WHEN condition evaluates macro factor",
			phrase:    "{WHEN @VALEDICTION:0.5 EQ `` SAY `quiet` OTHERWISE SAY `spoken`}",
			roll:      0.75,
			want:      "quiet",
			wantCalls: 0,
		},
		{
			name:      "WHEN nested macro with factor in OTHERWISE SAY",
			phrase:    "{WHEN $ALTITUDE GT 10000 SAY `high` OTHERWISE SAY `via {@SID(true):0.5}`}",
			roll:      0.2,
			want:      "via BNN1A climb to 6 thousand",
			wantCalls: 1,
		},
		{
			name:      "dollar variable does not consume colon suffix",
			phrase:    "callsign $CALLSIGN:0.5",
			roll:      0.99,
			want:      "callsign speedbird123:0.5",
			wantCalls: 0,
		},
		{
			name:      "out of range factor at runtime defaults to 1.0",
			phrase:    "Roger. {@VALEDICTION:1.5}",
			roll:      0.99,
			want:      "Roger. [good day]",
			wantCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			providerCalls = 0
			randFloat64 = func() float64 { return tt.roll }

			got, err := ProcessPhrase(tt.phrase, ctx)
			if err != nil {
				t.Fatalf("ProcessPhrase(%q) unexpected error: %v", tt.phrase, err)
			}
			if got != tt.want {
				t.Errorf("ProcessPhrase(%q) = %q, want %q", tt.phrase, got, tt.want)
			}
			if providerCalls != tt.wantCalls {
				t.Errorf("provider calls = %d, want %d", providerCalls, tt.wantCalls)
			}
		})
	}
}
