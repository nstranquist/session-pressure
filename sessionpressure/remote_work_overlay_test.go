package sessionpressure

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestExtractRemoteOverlay(t *testing.T) {
	cases := []struct {
		name      string
		argv      []string
		goflags   string
		wantPath  string
		wantArgv  []string
		wantFlags string
	}{
		{
			name:      "inline cli flag",
			argv:      []string{"go", "test", "-count=1", "-overlay=/tmp/o.json", "./pkg"},
			wantPath:  "/tmp/o.json",
			wantArgv:  []string{"go", "test", "-count=1", "./pkg"},
			wantFlags: "",
		},
		{
			name:      "split cli flag overrides GOFLAGS",
			argv:      []string{"go", "test", "--overlay", "cli.json", "-run", "TestX", "./..."},
			goflags:   "-mod=readonly -overlay=env.json",
			wantPath:  "cli.json",
			wantArgv:  []string{"go", "test", "-run", "TestX", "./..."},
			wantFlags: "-mod=readonly",
		},
		{
			name:      "GOFLAGS only",
			argv:      []string{"go", "vet", "./..."},
			goflags:   "-overlay=/tmp/env.json -tags=foo",
			wantPath:  "/tmp/env.json",
			wantArgv:  []string{"go", "vet", "./..."},
			wantFlags: "-tags=foo",
		},
		{
			name:      "stops at -args",
			argv:      []string{"go", "test", "./...", "-args", "-overlay=binary-arg"},
			wantPath:  "",
			wantArgv:  []string{"go", "test", "./...", "-args", "-overlay=binary-arg"},
			wantFlags: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPath, gotArgv, gotFlags := extractRemoteOverlay(tc.argv, tc.goflags)
			if gotPath != tc.wantPath {
				t.Fatalf("overlay path = %q, want %q", gotPath, tc.wantPath)
			}
			if !slices.Equal(gotArgv, tc.wantArgv) {
				t.Fatalf("clean argv = %v, want %v", gotArgv, tc.wantArgv)
			}
			if gotFlags != tc.wantFlags {
				t.Fatalf("clean goflags = %q, want %q", gotFlags, tc.wantFlags)
			}
		})
	}
}

func TestRemoteOverlayAppliesToTarAndDelta(t *testing.T) {
	root := t.TempDir()
	mod := filepath.Join(root, "mod")
	scratch := filepath.Join(root, "scratch")
	for _, d := range []string{mod, scratch} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(mod, "go.mod"), "module example.test/ov\n\ngo 1.22\n")
	write(filepath.Join(mod, "keep.go"), "package ov\nconst Keep = 1\n")
	write(filepath.Join(mod, "orig.go"), "package ov\nconst Val = 1\n")
	write(filepath.Join(mod, "drop.go"), "package ov\nconst Drop = 1\n")

	repl := filepath.Join(scratch, "orig_mut.go")
	added := filepath.Join(scratch, "added.go")
	write(repl, "package ov\nconst Val = 2\n")
	write(added, "package ov\nconst Added = 3\n")

	overlayFile := filepath.Join(scratch, "overlay.json")
	payload, err := json.Marshal(map[string]any{
		"Replace": map[string]string{
			filepath.Join(mod, "orig.go"):  repl,
			filepath.Join(mod, "drop.go"):  "",
			filepath.Join(mod, "added.go"): added,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	write(overlayFile, string(payload))

	modules := []string{mod}
	overlay, err := loadRemoteGoOverlay(overlayFile, mod, modules, mod)
	if err != nil {
		t.Fatalf("loadRemoteGoOverlay: %v", err)
	}

	// Verify tar stream substitution.
	scope := remoteInputScopeFor("test")
	var buf bytes.Buffer
	if err := writeRemoteSourcesOverlay(&buf, modules, mod, scope, overlay); err != nil {
		t.Fatalf("writeRemoteSourcesOverlay: %v", err)
	}
	zr, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		got[h.Name] = string(data)
	}
	if _, dropped := got["drop.go"]; dropped {
		t.Fatalf("drop.go should be omitted by overlay, got %v", got)
	}
	if !strings.Contains(got["orig.go"], "const Val = 2") {
		t.Fatalf("orig.go = %q, want replaced content", got["orig.go"])
	}
	if !strings.Contains(got["added.go"], "const Added = 3") {
		t.Fatalf("added.go = %q, want added virtual file", got["added.go"])
	}
	if !strings.Contains(got["keep.go"], "const Keep = 1") {
		t.Fatalf("keep.go = %q, want untouched file", got["keep.go"])
	}

	// Verify delta collector sees identical overlaid layout and replacement paths.
	entries, _, err := collectRemoteSourcesOverlay(modules, mod, scope, overlay)
	if err != nil {
		t.Fatalf("collectRemoteSourcesOverlay: %v", err)
	}
	byRel := map[string]remoteSourceEntry{}
	for _, e := range entries {
		byRel[e.rel] = e
	}
	if _, dropped := byRel["drop.go"]; dropped {
		t.Fatal("delta entries should omit drop.go")
	}
	if byRel["orig.go"].path != repl {
		t.Fatalf("delta orig.go path = %q, want %q", byRel["orig.go"].path, repl)
	}
	if byRel["added.go"].path != added {
		t.Fatalf("delta added.go path = %q, want %q", byRel["added.go"].path, added)
	}
}

func TestLoadRemoteGoOverlayRefusesOutsideClosure(t *testing.T) {
	root := t.TempDir()
	mod := filepath.Join(root, "mod")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{mod, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repl := filepath.Join(outside, "repl.go")
	if err := os.WriteFile(repl, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	overlayFile := filepath.Join(root, "overlay.json")
	payload, _ := json.Marshal(map[string]any{
		"Replace": map[string]string{
			filepath.Join(outside, "target.go"): repl,
		},
	})
	if err := os.WriteFile(overlayFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRemoteGoOverlay(overlayFile, mod, []string{mod}, mod); err == nil || !strings.Contains(err.Error(), "outside the uploaded module closure") {
		t.Fatalf("expected outside-closure refusal, got %v", err)
	}
}
