package sessionpressurecmd

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nstranquist/session-pressure/sessionpressure"
)

func TestParseHumanDuration(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    time.Duration
		wantErr bool
	}{
		{name: "zero bare", input: "0", want: 0},
		{name: "zero seconds", input: "0s", want: 0},
		{name: "zero days", input: "0d", want: 0},
		{name: "nanoseconds", input: "1ns", want: time.Nanosecond},
		{name: "microseconds ascii", input: "250us", want: 250 * time.Microsecond},
		{name: "microseconds micro sign", input: "250µs", want: 250 * time.Microsecond},
		{name: "microseconds greek mu", input: "250μs", want: 250 * time.Microsecond},
		{name: "milliseconds", input: "500ms", want: 500 * time.Millisecond},
		{name: "seconds", input: "45s", want: 45 * time.Second},
		{name: "minutes", input: "10m", want: 10 * time.Minute},
		{name: "24h", input: "24h", want: 24 * time.Hour},
		{name: "1d", input: "1d", want: 24 * time.Hour},
		{name: "7d", input: "7d", want: 7 * 24 * time.Hour},
		{name: "30d", input: "30d", want: 30 * 24 * time.Hour},
		{name: "1w", input: "1w", want: 7 * 24 * time.Hour},
		{name: "2w", input: "2w", want: 14 * 24 * time.Hour},
		{name: "compound week day hour", input: "1w2d12h", want: (9*24 + 12) * time.Hour},
		{name: "compound day minute second", input: "1d30m15s", want: 24*time.Hour + 30*time.Minute + 15*time.Second},
		{name: "fractional day", input: "1.5d", want: 36 * time.Hour},
		{name: "fractional week", input: "0.5w", want: 84 * time.Hour},
		{name: "leading dot fraction", input: ".5d", want: 12 * time.Hour},
		{name: "trailing dot integer", input: "2.d", want: 48 * time.Hour},
		{name: "explicit plus", input: "+7d", want: 7 * 24 * time.Hour},
		{name: "negative hour", input: "-1h", want: -time.Hour},
		{name: "negative day", input: "-7d", want: -7 * 24 * time.Hour},
		{name: "exact max bound", input: "36500d", want: maxHumanDuration},

		// Invalid inputs and bounds
		{name: "empty", input: "", wantErr: true},
		{name: "whitespace only", input: "   ", wantErr: true},
		{name: "leading whitespace", input: " 7d", wantErr: true},
		{name: "trailing whitespace", input: "7d ", wantErr: true},
		{name: "internal whitespace", input: "7 d", wantErr: true},
		{name: "plus only", input: "+", wantErr: true},
		{name: "minus only", input: "-", wantErr: true},
		{name: "bare unit d", input: "d", wantErr: true},
		{name: "bare unit w", input: "w", wantErr: true},
		{name: "bare dot", input: ".", wantErr: true},
		{name: "dot with unit", input: ".d", wantErr: true},
		{name: "missing unit", input: "7", wantErr: true},
		{name: "trailing missing unit", input: "1w2", wantErr: true},
		{name: "unknown unit x", input: "7x", wantErr: true},
		{name: "unknown unit y", input: "1y", wantErr: true},
		{name: "unknown unit mo", input: "1mo", wantErr: true},
		{name: "uppercase D", input: "7D", wantErr: true},
		{name: "uppercase W", input: "1W", wantErr: true},
		{name: "double unit", input: "7dd", wantErr: true},
		{name: "double sign", input: "--7d", wantErr: true},
		{name: "scientific notation", input: "1e2d", wantErr: true},
		{name: "nan", input: "NaN", wantErr: true},
		{name: "inf", input: "Inf", wantErr: true},
		{name: "exceeds max days", input: "36501d", wantErr: true},
		{name: "exceeds max weeks", input: "6000w", wantErr: true},
		{name: "negative exceeds max", input: "-36501d", wantErr: true},
		{name: "huge overflow days", input: "99999999999999999999d", wantErr: true},
		{name: "compound exceeds max", input: "36500d1ns", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseHumanDuration(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseHumanDuration(%q) = %v, want error", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseHumanDuration(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("parseHumanDuration(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestHumanDurationAcrossCLICommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(sessionpressure.DataDirEnv, dir)
	policy := sessionpressure.DefaultPolicy(16 * 1024)
	if err := sessionpressure.SavePolicy(sessionpressure.PolicyPath(dir), policy); err != nil {
		t.Fatal(err)
	}

	t.Run("work stats accepts 7d and 1w", func(t *testing.T) {
		for _, since := range []string{"7d", "30d", "1w", "24h"} {
			rc, stdout, stderr := captureMainOutput(t, func() int {
				return Main(true, []string{"work", "stats", "--since", since})
			})
			if rc != 0 || stderr != "" {
				t.Fatalf("work stats --since %s: rc=%d stderr=%q stdout=%s", since, rc, stderr, stdout)
			}
		}
	})

	t.Run("work history accepts 7d", func(t *testing.T) {
		rc, stdout, stderr := captureMainOutput(t, func() int {
			return Main(true, []string{"work", "history", "--since", "7d"})
		})
		if rc != 0 || stderr != "" {
			t.Fatalf("work history --since 7d: rc=%d stderr=%q stdout=%s", rc, stderr, stdout)
		}
	})

	t.Run("telemetry accepts 7d and 1w", func(t *testing.T) {
		for _, since := range []string{"7d", "1w"} {
			rc, stdout, stderr := captureMainOutput(t, func() int {
				return Main(true, []string{"telemetry", "--since", since, "--limit", "5"})
			})
			if rc != 0 || stderr != "" {
				t.Fatalf("telemetry --since %s: rc=%d stderr=%q stdout=%s", since, rc, stderr, stdout)
			}
		}
	})

	t.Run("storage history accepts 30d and 1w", func(t *testing.T) {
		for _, since := range []string{"30d", "1w"} {
			rc, stdout, stderr := captureMainOutput(t, func() int {
				return Main(true, []string{"storage", "history", "--since", since, "--limit", "5"})
			})
			if rc != 0 || stderr != "" {
				t.Fatalf("storage history --since %s: rc=%d stderr=%q stdout=%s", since, rc, stderr, stdout)
			}
		}
	})

	t.Run("io history enforces 30d cap", func(t *testing.T) {
		rc, stdout, stderr := captureMainOutput(t, func() int {
			return Main(true, []string{"io", "history", "--since", "30d", "--limit", "1"})
		})
		if rc != 0 || stderr != "" {
			t.Fatalf("io history --since 30d: rc=%d stderr=%q stdout=%s", rc, stderr, stdout)
		}
		rc, _, stderr = captureMainOutput(t, func() int {
			return Main(true, []string{"io", "history", "--since", "31d", "--limit", "1"})
		})
		if rc != 2 || !strings.Contains(stderr, "io history --since") {
			t.Fatalf("io history --since 31d: rc=%d stderr=%q", rc, stderr)
		}
	})

	t.Run("work placement enforces 7d cap", func(t *testing.T) {
		rc, _, stderr := captureMainOutput(t, func() int {
			return Main(true, []string{"work", "placement", "--window", "8d", "--no-runners"})
		})
		if rc != 2 || !strings.Contains(stderr, "work placement --window") {
			t.Fatalf("work placement --window 8d: rc=%d stderr=%q", rc, stderr)
		}
	})

	t.Run("self-test option parser accepts d and w", func(t *testing.T) {
		opts, err := parsePressureSelfTestArgs([]string{"--wait", "1d"})
		if err != nil || opts.wait != 24*time.Hour {
			t.Fatalf("parsePressureSelfTestArgs(--wait 1d) = %+v, %v", opts, err)
		}
	})

	t.Run("work stats rejects invalid units and bounds", func(t *testing.T) {
		for _, bad := range []string{"7x", "0d", "-7d", "999999d"} {
			rc, _, stderr := captureMainOutput(t, func() int {
				return Main(true, []string{"work", "stats", "--since", bad})
			})
			if rc != 2 || stderr == "" {
				t.Fatalf("work stats --since %s: rc=%d stderr=%q", bad, rc, stderr)
			}
		}
	})
}

func TestVersionSubcommandAndFlagParity(t *testing.T) {
	t.Setenv(sessionpressure.DataDirEnv, t.TempDir())

	for _, argv := range [][]string{{"version"}, {"--version"}, {"-V"}} {
		t.Run("text/"+argv[0], func(t *testing.T) {
			rc, stdout, stderr := captureMainOutput(t, func() int {
				return Main(false, argv)
			})
			if rc != 0 || stderr != "" {
				t.Fatalf("argv=%v rc=%d stderr=%q stdout=%q", argv, rc, stderr, stdout)
			}
			wantPrefix := "session-pressure " + sessionpressure.Version
			if !strings.HasPrefix(stdout, wantPrefix) || !strings.HasSuffix(stdout, "\n") {
				t.Fatalf("argv=%v stdout=%q want prefix %q", argv, stdout, wantPrefix)
			}
			if rev := sessionpressure.SourceRevision(); rev != "" {
				wantShort := "(" + sessionpressure.ShortRevision(rev) + ")"
				if !strings.Contains(stdout, wantShort) {
					t.Fatalf("argv=%v stdout=%q missing revision %q", argv, stdout, wantShort)
				}
			}
		})

		t.Run("json/"+argv[0], func(t *testing.T) {
			rc, stdout, stderr := captureMainOutput(t, func() int {
				return Main(true, argv)
			})
			if rc != 0 || stderr != "" {
				t.Fatalf("argv=%v rc=%d stderr=%q stdout=%q", argv, rc, stderr, stdout)
			}
			var decoded struct {
				OK             bool   `json:"ok"`
				Action         string `json:"action"`
				Version        string `json:"version"`
				SourceRevision string `json:"source_revision"`
				ShortRevision  string `json:"short_revision"`
			}
			if err := json.Unmarshal([]byte(stdout), &decoded); err != nil {
				t.Fatalf("argv=%v json decode: %v\n%s", argv, err, stdout)
			}
			if !decoded.OK || decoded.Action != "version" || decoded.Version != sessionpressure.Version {
				t.Fatalf("argv=%v decoded=%+v", argv, decoded)
			}
			if rev := sessionpressure.SourceRevision(); rev != "" {
				if decoded.SourceRevision != rev || decoded.ShortRevision != sessionpressure.ShortRevision(rev) {
					t.Fatalf("argv=%v decoded revision=%+v want %q", argv, decoded, rev)
				}
			}
		})
	}

	t.Run("rejects extra args", func(t *testing.T) {
		for _, argv := range [][]string{{"version", "extra"}, {"--version", "extra"}} {
			rc, _, stderr := captureMainOutput(t, func() int {
				return Main(true, argv)
			})
			if rc != 2 || !strings.Contains(stderr, "version takes no arguments") {
				t.Fatalf("argv=%v rc=%d stderr=%q", argv, rc, stderr)
			}
		}
	})

	t.Run("desktop session pressure prefix parity", func(t *testing.T) {
		jsonOut, rest := ParseArgs([]string{"--json", "session", "pressure", "--version"})
		rc, stdout, stderr := captureMainOutput(t, func() int {
			return Main(jsonOut, rest)
		})
		if rc != 0 || stderr != "" || !strings.Contains(stdout, `"action": "version"`) {
			t.Fatalf("desktop prefix --version: rc=%d stderr=%q stdout=%s", rc, stderr, stdout)
		}
	})
}
