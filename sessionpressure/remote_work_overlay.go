package sessionpressure

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// remoteGoOverlay holds the effective Go -overlay replacements mapped to paths
// relative to the uploaded remote module closure common root. An empty target
// omits the file from the uploaded tree, matching go build/test -overlay
// deletion semantics.
type remoteGoOverlay struct {
	replace map[string]string // slash-normalized rel under common -> local abs file or ""
}

// extractRemoteOverlay returns the effective -overlay path (CLI takes
// precedence over GOFLAGS, matching cmd/go), plus argv and goflags with all
// -overlay flags removed so the remote runner compiles the already-overlaid
// source tree directly.
func extractRemoteOverlay(argv []string, goflags string) (overlayPath string, cleanArgv []string, cleanGoflags string) {
	if len(argv) < 2 {
		return "", argv, goflags
	}
	cliOverlay, cleanRest := stripOverlayArgs(argv[2:], true)
	cleanArgv = make([]string, 0, 2+len(cleanRest))
	cleanArgv = append(cleanArgv, argv[:2]...)
	cleanArgv = append(cleanArgv, cleanRest...)

	goflagFields := strings.Fields(goflags)
	envOverlay, cleanEnvFields := stripOverlayArgs(goflagFields, false)
	cleanGoflags = strings.Join(cleanEnvFields, " ")

	if cliOverlay != "" {
		return cliOverlay, cleanArgv, cleanGoflags
	}
	return envOverlay, cleanArgv, cleanGoflags
}

// stripOverlayArgs scans Go flags for -overlay, returning the last value found
// and the remaining arguments with -overlay removed. On the command line, flag
// scanning stops at "--" or "-args" (test binary arguments).
func stripOverlayArgs(args []string, commandLine bool) (string, []string) {
	value := ""
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		name, inline, hasInline := goFlagName(arg)
		switch {
		case commandLine && name == "-args":
			out = append(out, args[i:]...)
			return value, out
		case name == "-overlay" && hasInline:
			value = inline
		case name == "-overlay" && commandLine && i+1 < len(args):
			value = args[i+1]
			i++
		case commandLine && goFlagsWithValue[name] && !hasInline && i+1 < len(args):
			out = append(out, arg, args[i+1])
			i++
		default:
			out = append(out, arg)
		}
	}
	return value, out
}

// loadRemoteGoOverlay reads a Go -overlay JSON file and resolves every replaced
// source path into the remote module closure. Any replacement targeting a path
// outside the uploaded module closure fails closed so remote execution never
// diverges silently from local behavior.
func loadRemoteGoOverlay(overlayPath, workdir string, modules []string, common string) (*remoteGoOverlay, error) {
	resolvedPath := expressAbsolutePath(overlayPath, workdir)
	raw, err := os.ReadFile(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("read -overlay %s: %w", filepath.Base(resolvedPath), err)
	}
	var parsed struct {
		Replace map[string]string
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse -overlay %s: %w", filepath.Base(resolvedPath), err)
	}
	if len(parsed.Replace) > workBatchMaximumEntries {
		return nil, fmt.Errorf("-overlay replaces more than %d files", workBatchMaximumEntries)
	}
	commonClean := canonicalOverlayPath(common)
	canonicalModules := make([]string, 0, len(modules))
	for _, m := range modules {
		canonicalModules = append(canonicalModules, canonicalOverlayPath(m))
	}
	out := &remoteGoOverlay{replace: make(map[string]string, len(parsed.Replace))}
	for from, to := range parsed.Replace {
		if from == "" {
			return nil, errors.New("-overlay contains an empty source path")
		}
		fromAbs := canonicalOverlayPath(expressAbsolutePath(from, workdir))
		if !withinRemoteModule(canonicalModules, fromAbs) {
			return nil, fmt.Errorf("-overlay replaces %s outside the uploaded module closure", filepath.Base(fromAbs))
		}
		rel, err := filepath.Rel(commonClean, fromAbs)
		if err != nil {
			return nil, fmt.Errorf("-overlay path %s: %w", filepath.Base(fromAbs), err)
		}
		slashRel := filepath.ToSlash(rel)
		if !safeRemoteSourceRel(slashRel) {
			return nil, fmt.Errorf("-overlay target %q is not a safe relative closure path", slashRel)
		}
		if _, dup := out.replace[slashRel]; dup {
			return nil, fmt.Errorf("-overlay replaces %s twice", slashRel)
		}
		if to == "" {
			out.replace[slashRel] = ""
			continue
		}
		toAbs := expressAbsolutePath(to, workdir)
		info, err := os.Stat(toAbs)
		if err != nil {
			return nil, fmt.Errorf("-overlay replacement for %s: %w", slashRel, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("-overlay replacement for %s is not a regular file", slashRel)
		}
		if info.Size() > 20<<20 {
			return nil, fmt.Errorf("-overlay replacement for %s exceeds 20MiB", slashRel)
		}
		out.replace[slashRel] = toAbs
	}
	return out, nil
}

// canonicalOverlayPath resolves symlinks on path or its deepest existing
// ancestor, so /var vs /private/var on macOS never hides a valid module match.
func canonicalOverlayPath(path string) string {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
	}
}

func (o *remoteGoOverlay) sortedKeys() []string {
	if o == nil || len(o.replace) == 0 {
		return nil
	}
	keys := make([]string, 0, len(o.replace))
	for k := range o.replace {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
