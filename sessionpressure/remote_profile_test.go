package sessionpressure

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRemoteProfileProtectsLocalInputsAndBuildABI(t *testing.T) {
	for _, tc := range []struct {
		name    string
		argv    []string
		env     map[string]string
		blocked bool
	}{
		{"plain test", []string{"go", "test", "./..."}, nil, false},
		{"producer modfile", []string{"go", "build", "-o", "app", "."}, map[string]string{"GOFLAGS": "-modfile=/var/folders/producer.mod"}, true},
		{"argument overlay", []string{"go", "test", "-overlay=patch.json", "./..."}, nil, false},
		{"double-dash overlay", []string{"go", "build", "--overlay", "patch.json", "./..."}, nil, false},
		{"double-dash inline modfile", []string{"go", "build", "--modfile=alt.mod", "./..."}, nil, true},
		{"a flag with a longer name", []string{"go", "build", "-pgofile", "./..."}, nil, false},
		{"default cgo build", []string{"go", "build", "-o", "app", "."}, nil, false},
		{"explicit cgo build", []string{"go", "build", "-o", "app", "."}, map[string]string{"CGO_ENABLED": "1"}, false},
		{"malformed cgo setting", []string{"go", "build", "-o", "app", "."}, map[string]string{"CGO_ENABLED": "yes"}, true},
		{"local compiler", []string{"go", "build", "-o", "app", "."}, map[string]string{"CC": "/opt/homebrew/bin/clang"}, true},
		{"explicit portable build", []string{"go", "build", "-o", "app", "."}, map[string]string{"CGO_ENABLED": "0"}, false},
		{"test target", []string{"go", "test", "./..."}, map[string]string{"GOOS": "darwin"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := remoteProfileReason(tc.argv, func(k string) string { return tc.env[k] }) != ""
			if got != tc.blocked {
				t.Fatalf("blocked=%v want %v", got, tc.blocked)
			}
		})
	}
}

func TestRemoteClassificationDoesNotHideProfileDeclines(t *testing.T) {
	t.Setenv("GOFLAGS", "-modfile=/local/producer.mod")
	if !RemoteGoCommand([]string{"go", "build", "-o", "out", "."}) {
		t.Fatal("direct Go operations must reach the eligibility check and decline telemetry")
	}
	if remoteProfileReason([]string{"go", "build", "-o", "out", "."}, func(key string) string {
		if key == "GOFLAGS" {
			return "-modfile=/local/producer.mod"
		}
		return ""
	}) == "" {
		t.Fatal("local-only profile must be rejected")
	}
}

func TestRemoteRejectionCannotFallBackToLocalWork(t *testing.T) {
	handled, code, err := rejectRemoteWork(t.TempDir(), "build", "GOFLAGS needs an explicit runner profile")
	if !handled || code != workExitPolicyDenied || !IsWorkRefusal(err) || !strings.Contains(err.Error(), "kind=remote_profile") || !strings.Contains(err.Error(), "local fallback is disabled") {
		t.Fatalf("rejection must stop local execution: handled=%v code=%d err=%v", handled, code, err)
	}
}

func writeTestGoEnvFile(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func defaultTestGoEnvPath(home string) string {
	switch runtime.GOOS {
	case "darwin", "ios":
		return filepath.Join(home, "Library", "Application Support", "go", "env")
	default:
		return filepath.Join(home, ".config", "go", "env")
	}
}

func TestRemoteProfileReadsGoEnvFileGOFLAGS(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skip("go env user config path is unix/darwin only")
	}
	argv := []string{"go", "build", "-o", "app", "."}
	envReason := remoteProfileReason(argv, func(k string) string {
		if k == "GOFLAGS" {
			return "-tags=special"
		}
		return ""
	})
	if envReason == "" {
		t.Fatal("expected GOFLAGS environment variable to be refused")
	}

	homeWithFlags := t.TempDir()
	writeTestGoEnvFile(t, defaultTestGoEnvPath(homeWithFlags), "GOCACHEPROG=keep\nGOFLAGS=-tags=special\n")

	homeEmptyFlags := t.TempDir()
	writeTestGoEnvFile(t, defaultTestGoEnvPath(homeEmptyFlags), "GOFLAGS=\n")

	homeWhitespaceFlags := t.TempDir()
	writeTestGoEnvFile(t, defaultTestGoEnvPath(homeWhitespaceFlags), "GOFLAGS=   \n")

	homeClearedFlags := t.TempDir()
	writeTestGoEnvFile(t, defaultTestGoEnvPath(homeClearedFlags), "GOFLAGS=-tags=special\nGOFLAGS=\n")

	homeNoFlags := t.TempDir()
	writeTestGoEnvFile(t, defaultTestGoEnvPath(homeNoFlags), "GOCACHEPROG=keep\n")

	customWithFlags := writeTestGoEnvFile(t, filepath.Join(t.TempDir(), "custom.env"), "GOFLAGS=-modfile=/tmp/alt.mod\n")
	customEmpty := writeTestGoEnvFile(t, filepath.Join(t.TempDir(), "empty.env"), "GOFLAGS=\n")

	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default go env file sets GOFLAGS", map[string]string{"HOME": homeWithFlags}, envReason},
		{"empty env GOFLAGS falls back to go env file", map[string]string{"HOME": homeWithFlags, "GOFLAGS": ""}, envReason},
		{"GOENV=off ignores default go env file", map[string]string{"HOME": homeWithFlags, "GOENV": "off"}, ""},
		{"custom GOENV sets GOFLAGS", map[string]string{"HOME": homeNoFlags, "GOENV": customWithFlags}, envReason},
		{"custom GOENV overrides default go env file with empty GOFLAGS", map[string]string{"HOME": homeWithFlags, "GOENV": customEmpty}, ""},
		{"missing custom GOENV does not refuse", map[string]string{"HOME": homeWithFlags, "GOENV": filepath.Join(t.TempDir(), "missing.env")}, ""},
		{"empty GOFLAGS value in go env file", map[string]string{"HOME": homeEmptyFlags}, ""},
		{"whitespace GOFLAGS value in go env file", map[string]string{"HOME": homeWhitespaceFlags}, ""},
		{"later empty GOFLAGS line clears earlier value", map[string]string{"HOME": homeClearedFlags}, ""},
		{"go env file without GOFLAGS", map[string]string{"HOME": homeNoFlags}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := remoteProfileReason(argv, func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("remoteProfileReason() = %q, want %q", got, tc.want)
			}
		})
	}
}
